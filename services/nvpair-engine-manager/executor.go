// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	settings "nvpair-shared/enginesettings"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var (
	winEnvRe = regexp.MustCompile(`%([^%]+)%`)
	// Match named variables only so shell parameters such as $1 and $@ reach
	// manifest commands unchanged.
	unixEnvRe = regexp.MustCompile(`\$(?:\{[A-Za-z_][A-Za-z0-9_]*\}|[A-Za-z_][A-Za-z0-9_]*)`)
)

const (
	engineResponseHeaderTimeout     = 30 * time.Second
	ollamaLoadResponseHeaderTimeout = 10 * time.Minute
)

// EngineStatus is the snapshot returned by engine:status and
// engine:get-installed.
type EngineStatus struct {
	Engine      string `json:"engine"`
	DisplayName string `json:"display_name"`
	Installed   bool   `json:"installed"`
	// Enabled records ON intent independently of process residency.
	Enabled bool `json:"enabled"`
	Running bool `json:"running"`
	// Starting is true while a start is launching the engine and waiting for
	// it to become ready. Running is false until it is.
	Starting bool `json:"starting,omitempty"`
	// AwaitingModel is enabled user intent without a running serving process.
	AwaitingModel bool `json:"awaiting_model,omitempty"`
	Healthy       bool `json:"healthy"`
	Port          int  `json:"port,omitempty"`
	// Update is the newer release the update watcher last found for an
	// installed engine. Clients render it; they never schedule the check.
	Update                *EngineUpdateInfo         `json:"update,omitempty"`
	UpdateNoticeDismissed bool                      `json:"updateNoticeDismissed"`
	UpdateCheckFailure    *EngineUpdateCheckFailure `json:"updateCheckFailure,omitempty"`
}

// engineState is the per-engine runtime state.
type engineState struct {
	manifest   *Manifest
	plat       *Platform
	logs       *logBuffer
	installDir string
	// bundledInstall is the unmodified vendor recipe, available only when
	// this engine's active install directory matches the bundled location.
	bundledInstall *Install
	// An orphan was still listening during recovery. Start or Stop retries
	// the interrupted swap while holding opMu after initialization.
	retryUpdateRecovery bool
	// update is the last offer from the update watcher or an explicit check.
	// updateDue is when the watcher next asks the vendor; zero means unscheduled.
	update                 *EngineUpdateInfo
	dismissedUpdateVersion string
	updateDue              time.Time
	updateCheckFailure     *EngineUpdateCheckFailure
	lastUpdateSuccess      int64
	// A newer check or replacement installation supersedes in-flight results.
	updateCheckGen uint64
	// installGen invalidates checks in flight when the installation changes
	// or LM Studio switches the host its update offer describes.
	installGen uint64
	// modelsDir is the resolved {models_dir}: the engine's model store, which no
	// removal this service performs may delete. Empty when the manifest declares
	// none, in which case uninstall has nothing to preserve.
	modelsDir string

	// opMu serializes lifecycle operations and settings reads for this engine.
	// Only operations that can change state use lockOperation to invalidate
	// pending status checks. Passive status checks never take opMu.
	// Lock order is opMu → mu; the background health loop only takes mu.
	opMu sync.Mutex

	mu sync.Mutex
	// revision changes at both ends of an operation and whenever a passive
	// observation changes state. A probe may commit only against the revision
	// it captured, so a Start/Stop/SetPort cannot be undone by old I/O.
	revision   uint64
	opDone     chan struct{} // non-nil while an operation is active
	statusRuns map[statusProbeKey]*statusProbeRun
	installed  bool
	running    bool
	healthy    bool
	stopping   bool
	// starting is true while a start launches the engine and waits for readiness.
	awaitingModel bool
	starting      bool
	adopted       bool // started externally; we can't stop it
	// adoptedFromFile records that the adopted port came from the manifest's
	// adopt_port_files, not its fixed adopt_ports: the record that named the
	// port also names the instance's process, which is what lets the desktop
	// app's gateway be tied to it (see appgateway.go).
	adoptedFromFile bool
	gen             int64 // bumped each start; gates stale health loops
	port            int
	// appGW caches the desktop app's gateway port for a GUI-launched adopted
	// instance (see appgateway.go): while appGW.port is set the published
	// snapshot routes through it, but every probe and action still uses port.
	appGW          appGatewayCache
	binPath        string
	proc           *managedProc
	healthStop     context.CancelFunc
	enabling       bool
	modelSwitching bool
	// startCancel lets StopAll, Stop and Eject unblock doStart before waiting
	// on opMu.
	startCancel context.CancelFunc
	// stopsWaiting counts Stop and Eject calls waiting for opMu. While it is
	// above zero no start begins, and a model switch that a stop cancelled
	// puts its previous launch back without starting it.
	stopsWaiting int
}

// lockOperation marks the entire serialized operation, including its external
// I/O, as a state transition before any lifecycle fields can change.
func (st *engineState) lockOperation() {
	st.opMu.Lock()
	st.mu.Lock()
	st.opDone = make(chan struct{})
	st.revision++
	st.mu.Unlock()
}

func (st *engineState) unlockOperation() {
	st.mu.Lock()
	st.revision++
	close(st.opDone)
	st.opDone = nil
	st.mu.Unlock()
	st.opMu.Unlock()
}

// Executor owns engine lifecycle for every engine known on this host.
// Methods are synchronous and safe for concurrent use; the JSON-RPC
// layer runs the long ones (install, start) in goroutines so the read
// loop stays responsive.
type Executor struct {
	pullMu sync.Mutex
	pulls  map[pullKey]*activePull
	// downloads counts the downloads registered so far, so each has an ID of
	// its own; see activePull.id.
	downloads uint64
	// stopsUnconfirmed holds, per engine+model, the failure of the last
	// download whose engine could not confirm it stopped, until the next
	// download of that model registers. See stopUnconfirmed.
	stopsUnconfirmed map[pullKey]error
	// shutdown closes when shutdown begins, so that stopping a download's tool
	// then shortens its waits, and partial cleanup stops sampling. Made on
	// first use; see shutdownSignal.
	shutdown chan struct{}
	// pullClaims holds the accepted pull requests per engine+model that have
	// not finished, so a cancel can stop one that has not registered its
	// download yet. Claimed where the request is accepted; see claimPull.
	pullClaims       map[pullKey][]*pullClaim
	settingsHub      settings.Hub
	settingsParent   func(context.Context, string, settings.Request, string) (json.RawMessage, error)
	reg              *Registry
	reporter         *Reporter
	emit             func(method string, params any)
	client           *http.Client
	ollamaLoadClient *http.Client
	// progress fans install/pull progress to transient subscribers (the ec
	// streaming handlers) in addition to the local engine:install-progress
	// notification path. See progress.go.
	progress *progressHub
	baseDir  string // default user-scoped install base
	// desired persists explicit per-engine ON/OFF intent. Runtime state remains
	// in-memory; shutdown cleanup must not rewrite this store.
	desired *desiredStateStore
	// overrideDir is the per-user manifest-override directory (the same
	// engines/ dir buildRegistry overlays). engine:set-port persists the
	// chosen port here as a manifest override. Empty disables persistence.
	overrideDir string
	// detectTimeout bounds the post-install/uninstall detect poll
	// (installers finish their file work asynchronously). Overridable.
	detectTimeout time.Duration
	// actionTimeout bounds ordinary engine actions and CLI-driven model pulls so
	// a hung engine can't park the goroutine or starve the caller forever.
	actionTimeout time.Duration
	// pullProgressTimeout bounds how long a streaming HTTP model pull may go
	// without advancing a layer/file byte count. Advancing progress refreshes
	// the deadline, allowing large active downloads to exceed actionTimeout.
	pullProgressTimeout time.Duration
	// pullStartTimeout lets an asynchronous pull finish its start handshake even
	// after caller cancellation, so an accepted download can still be stopped.
	pullStartTimeout time.Duration
	// pullCleanupTimeout bounds the inventory check and download stop together.
	pullCleanupTimeout time.Duration
	// loadedPollInterval is the cadence of the loaded-model watcher
	// (loadedwatch.go), which polls each running engine's resident set and emits
	// engine:models-changed on change. 0 disables it. Overridable via
	// --loaded-poll-interval.
	loadedPollInterval time.Duration
	// loadedPoke lets an explicit action (load/unload/pull/…) request an
	// immediate out-of-cycle loaded-set check instead of waiting for the next
	// tick. Buffered depth 1: a coalesced signal is enough.
	loadedPoke chan struct{}

	reservedPort atomic.Int32
	// StopAll is terminal for an Executor; the gate closes its start/snapshot race.
	shuttingDown atomic.Bool
	// stopAllOnce collapses the shutdown entry points into a single sweep.
	// See StopAll.
	stopAllOnce sync.Once
	// failedStops holds the engines whose stop failed through a process handle
	// or a stop command, which later StopAll callers retry. The sweep writes it
	// without retryMu, since stopAllOnce returns to no caller before the sweep
	// finishes; retryMu serializes the retries that follow.
	retryMu              sync.Mutex
	failedStops          []string
	mu                   sync.Mutex
	updateNoticesChanged chan struct{}
	githubReleases       map[string]*cachedGitHubRelease
	githubLimit          githubRateLimit
	// modelCache shares concurrent model-inventory sweeps and reuses
	// read-only CLI list results, so cluster fan-in never re-asks the same
	// question with a fresh subprocess (see modelscache.go).
	modelCache    *modelCache
	engines       map[string]*engineState
	modelScope    *http.Server
	modelScopeURL string
}

func NewExecutor(reg *Registry, reporter *Reporter, emit func(string, any), baseDir string) *Executor {
	return &Executor{
		reg:                 reg,
		reporter:            reporter,
		emit:                emit,
		client:              newEngineHTTPClient(engineResponseHeaderTimeout),
		ollamaLoadClient:    newEngineHTTPClient(ollamaLoadResponseHeaderTimeout),
		progress:            newProgressHub(),
		baseDir:             baseDir,
		desired:             newDesiredStateStore(baseDir),
		detectTimeout:       30 * time.Second,
		actionTimeout:       30 * time.Minute,
		pullProgressTimeout: 30 * time.Minute,
		pullStartTimeout:    30 * time.Second,
		pullCleanupTimeout:  5 * time.Second,
		loadedPollInterval:  defaultLoadedPollSeconds * time.Second,
		loadedPoke:          make(chan struct{}, 1),
		githubReleases:      make(map[string]*cachedGitHubRelease),
		engines:             make(map[string]*engineState),
		modelCache:          newModelCache(),
	}
}

func (e *Executor) SetReservedPort(port int) error {
	if port < 0 || port > 65535 {
		return fmt.Errorf("reserved port must be between 0 and 65535")
	}
	e.reservedPort.Store(int32(port))
	return nil
}

func (e *Executor) reservedPortError(port int) error {
	if port > 0 && int(e.reservedPort.Load()) == port {
		return fmt.Errorf("port %d is reserved by the inherited OLLAMA_HOST proxy alias", port)
	}
	return nil
}

// newEngineHTTPClient builds a client used for downloads, loopback actions,
// and probes. The ordinary shared client keeps a 30s response-header bound;
// Ollama's cold-load action gets a separate 10m client. Both set NO total
// http.Client.Timeout: a multi-GB engine download can legitimately run
// for many minutes and every call site already bounds total time with a
// context deadline or inactivity watchdog (install download 30m, streaming
// pull pullProgressTimeout, action actionTimeout, probe 3s). What
// it adds over the zero-value client is (a) a bounded response-header
// wait so a peer that accepts the connection but never replies can't park
// a goroutine even inside a long context, and (b) a redirect policy that
// refuses an https->plaintext downgrade so a checksum-pinned download URL
// can't be silently bounced onto http before its bytes are verified.
func newEngineHTTPClient(responseHeaderTimeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	// DefaultTransport already bounds dial (30s), TLS handshake (10s), and
	// idle conns; it does NOT bound the response-header wait, so add that.
	tr.ResponseHeaderTimeout = responseHeaderTimeout
	return &http.Client{
		Transport:     tr,
		CheckRedirect: noDowngradeRedirect,
	}
}

// noDowngradeRedirect caps the redirect chain and forbids a redirect that
// drops from https to a non-https scheme. Loopback action/probe calls use
// http and never redirect, so they are unaffected; only an https download
// being bounced onto plaintext is rejected.
func noDowngradeRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after %d redirects", len(via))
	}
	if len(via) > 0 && via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect from https to %q (downgrade)", req.URL.Scheme)
	}
	return nil
}

func (e *Executor) notify(method string, params any) {
	if e.emit != nil {
		e.emit(method, params)
	}
}

// state returns (lazily creating) the per-engine state for a known
// engine that has a block for the host os/arch.
func (e *Executor) state(engine string) (*engineState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if st, ok := e.engines[engine]; ok {
		return st, nil
	}
	m, ok := e.reg.Get(engine)
	if !ok {
		return nil, fmt.Errorf("unknown engine %q", engine)
	}
	plat, ok := m.HostPlatform()
	if !ok {
		return nil, fmt.Errorf("%s is not supported on %s/%s", m.DisplayName, runtime.GOOS, runtime.GOARCH)
	}
	installDir, err := engineInstallDir(e.baseDir, engine, plat.InstallDir)
	if err != nil {
		return nil, fmt.Errorf("engine %q: %w", engine, err)
	}
	st := &engineState{
		manifest:   m,
		plat:       plat,
		logs:       newLogBuffer(),
		port:       plat.Runtime.Port,
		installDir: installDir,
	}
	if version, err := e.desired.dismissedUpdate(engine); err == nil {
		st.dismissedUpdateVersion = version
	} else {
		slog.Warn("could not read engine update notice dismissal", "engine", engine, "err", err)
	}
	if bundled, ok := e.reg.bundledPlatform(engine); ok && plat.InstallDir == bundled.InstallDir && filepath.IsAbs(installDir) {
		st.bundledInstall = bundled.Install
		switch engine {
		case "ollama", "llamacpp":
			err = recoverStagedEngineInstall(st)
		case "vllm":
			err = recoverVLLMUpdate(installDir)
		}
		if err != nil {
			return nil, fmt.Errorf("recover %s installation: %w", m.DisplayName, err)
		}
	}
	if plat.ModelsDir != "" {
		st.modelsDir = expandPath(plat.ModelsDir)
	}
	e.engines[engine] = st
	return st, nil
}

func engineInstallDir(defaultBase, engine, configured string) (string, error) {
	if configured == "" {
		return filepath.Join(defaultBase, engine), nil
	}
	dir := expandPath(configured)
	// Clean turns an empty expansion into ".", which is unsafe as an uninstall target.
	if strings.TrimSpace(dir) == "" {
		return "", fmt.Errorf("install_dir must not expand to an empty path")
	}
	return filepath.Clean(dir), nil
}

// pathVars are the directory placeholders every templated manifest string can
// use. Both are absolute by the time they get here, so a manifest never has to
// expand "~" itself — which it could not do, since only argv and a handful of
// named fields pass through expandPath.
func (st *engineState) pathVars() map[string]string {
	vars := map[string]string{"install_dir": st.installDir}
	// Omitted rather than empty when the manifest declares no store, so a
	// template that references it fails to resolve instead of quietly becoming
	// a path rooted at "/".
	if st.modelsDir != "" {
		vars["models_dir"] = st.modelsDir
	}
	return vars
}

// resolvedCLI returns the CLI that runs this engine's commands: the install
// Detect found, when one was found, and the manifest's own path otherwise.
// A command-mode engine must be driven through the copy that made it present,
// exactly as resolveProcessLaunch launches the detected binary in process mode;
// without this, a manifest that lists several install locations would keep
// driving its first entry even when the user's own install is the one present.
func (st *engineState) resolvedCLI(rt Runtime) string {
	st.mu.Lock()
	detected := st.binPath
	st.mu.Unlock()
	return cliToRun(rt, detected)
}

// cliToRun is resolvedCLI for a caller that already captured the detected path,
// so a settings response can assemble from one snapshot instead of re-reading
// the state between the executable and the CLI.
func cliToRun(rt Runtime, detected string) string {
	if detected != "" {
		return detected
	}
	if rt.CLI == "" {
		return ""
	}
	return expandPath(rt.CLI)
}

// emitInstallProgress reports one install-progress step to both consumers: the
// local engine:install-progress notification (this node's UI) and the progress
// hub (so an ec streaming handler can relay it to a remote initiator). A pct of
// 0 marks a step with no measurable progress and is omitted from the wire.
func (e *Executor) emitInstallProgress(engine, stage string, pct int) {
	e.emitInstallFrame(engine, stage, pct, "")
}

// emitInstallFrame is emitInstallProgress with an optional failure reason,
// carried as "error" on the notification and Message on the hub event.
func (e *Executor) emitInstallFrame(engine, stage string, pct int, errMsg string) {
	params := map[string]any{"engine": engine, "stage": stage}
	if wirePercentIncluded(pct) {
		params["percent"] = pct
	}
	if errMsg != "" {
		params["error"] = errMsg
	}
	e.notify("engine:install-progress", params)
	e.progress.publish(ProgressEvent{Engine: engine, Op: "install", Stage: stage, Percent: pct, Message: errMsg})
}

// emitPullProgress reports one model-pull step to both consumers: the local
// engine:pull-progress notification (this node's UI) and the progress hub (so an
// ec streaming handler can relay it to a remote initiator). It mirrors
// emitInstallProgress; pull carries op/message so a local UI renders the same
// "Pulling · %" feed a remote pull already gets via engine:remote-progress.
//
// The notification names, in opIds, the requests the frame speaks for, so a
// client can tell a retry's frames from those of the download it replaced,
// which name the same engine and model.
func (e *Executor) emitPullProgress(ev ProgressEvent) {
	params := map[string]any{
		"engine": ev.Engine, "op": ev.Op, "stage": ev.Stage, "message": ev.Message,
	}
	if ev.Model != "" {
		params["model"] = ev.Model
		// A download publishes frames only while it is registered, and no
		// other download of its model registers until it has settled, so the
		// one registered is the one this frame is from.
		var opIDs []string
		ev.Download, opIDs = e.registeredDownloadRequests(ev.Engine, ev.Model)
		if len(opIDs) > 0 {
			params["opIds"] = opIDs
		}
	}
	if wirePercentIncluded(ev.Percent) {
		params["percent"] = ev.Percent
	}
	e.notify("engine:pull-progress", params)
	e.progress.publish(ev)
}

// expandPath resolves OS environment references in a path: Windows
// %VAR%, Unix $VAR/${VAR}, and a leading ~ for the home directory.
func expandPath(s string) string {
	return expandPathForOS(s, runtime.GOOS)
}

// expandProbeGlob expands a manifest glob over engine-written state files and
// reports whether it is worth globbing at all.
//
// Such a glob names wherever the engine might have written, and an engine often
// has more than one such place: Strata keeps its runtime markers under
// $XDG_STATE_HOME/strata when the user set that variable and under
// ~/.local/state/strata when they did not, so the manifest lists both. An unset
// variable expands to "", which turns "$XDG_STATE_HOME/strata/**/*.ready.json"
// into a pattern rooted at the filesystem root — a directory this engine never
// writes, read again on every probe, for a match that would be a coincidence.
// A glob whose variable is absent is therefore skipped rather than tried.
func expandProbeGlob(pattern string) (string, bool) {
	envRe, name := unixEnvRe, func(tok string) string {
		return strings.Trim(strings.TrimPrefix(tok, "$"), "{}")
	}
	if runtime.GOOS == "windows" {
		envRe, name = winEnvRe, func(tok string) string { return tok[1 : len(tok)-1] }
	}
	present := true
	envRe.ReplaceAllStringFunc(pattern, func(tok string) string {
		if os.Getenv(name(tok)) == "" {
			present = false
		}
		return ""
	})
	if !present {
		return "", false
	}
	return expandPath(pattern), true
}

func expandPathForOS(s, goos string) string {
	if goos == "windows" {
		s = winEnvRe.ReplaceAllStringFunc(s, func(tok string) string {
			return os.Getenv(tok[1 : len(tok)-1])
		})
	} else {
		s = unixEnvRe.ReplaceAllStringFunc(s, func(tok string) string {
			name := tok[1:]
			if name[0] == '{' {
				name = name[1 : len(name)-1]
			}
			return os.Getenv(name)
		})
	}
	switch {
	case s == "~":
		if h, err := os.UserHomeDir(); err == nil {
			return h
		}
	case strings.HasPrefix(s, "~/") || strings.HasPrefix(s, `~\`):
		if h, err := os.UserHomeDir(); err == nil {
			return filepath.Join(h, s[2:])
		}
	}
	return s
}

func installFailedID(engine string) string { return "engine-manager:install-failed:" + engine }

func uninstallFailedID(engine string) string { return "engine-manager:uninstall-failed:" + engine }

func pullFailedID(engine, model string) string {
	return "engine-manager:pull-failed:" + engine + ":" + model
}

func startFailedID(engine string) string { return "engine-manager:start-failed:" + engine }

func unhealthyID(engine string) string { return "engine-manager:unhealthy:" + engine }

func exitedID(engine string) string { return "engine-manager:exited:" + engine }
