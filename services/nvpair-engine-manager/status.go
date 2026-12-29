// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

const presenceRefusalWindow = 500 * time.Millisecond

// A shared passive probe has its own bound, so one caller's cancellation does
// not stop other readers. It is canceled early when its last reader leaves.
const passiveProbeTimeout = 4 * time.Second

type statusProbeKey struct {
	revision uint64
	port     int
}

type statusProbeRun struct {
	done    chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	waiters int
	err     error
	stale   bool
}

// presenceResult distinguishes a positively identified engine from an
// occupied/indeterminate target. Callers that might spawn or install must fail
// closed when Occupied is true: a listener that did not pass the identity probe
// is not permission to overwrite it.
type presenceResult struct {
	Identified bool
	Occupied   bool
}

// Detect updates and returns whether the engine is installed, based on
// the manifest's detect paths (env-expanded existence checks).
func (e *Executor) Detect(engine string) (bool, error) {
	st, err := e.state(engine)
	if err != nil {
		return false, err
	}
	installed, binPath := detectPath(st)
	st.mu.Lock()
	changed := st.installed != installed || (binPath != "" && st.binPath != binPath)
	st.installed = installed
	if binPath != "" {
		st.binPath = binPath
	}
	if changed {
		st.revision++
	}
	st.mu.Unlock()
	return installed, nil
}

// detectPath observes the filesystem without publishing a partial state. A
// passive status check applies this result together with its port observation.
// A declared component pointer is tried last, so an install the person made
// themselves is always the one PAIR runs.
func detectPath(st *engineState) (bool, string) {
	installed := false
	binPath := ""
	for _, p := range st.plat.Detect {
		r, err := resolvePlaceholders(p, st.pathVars())
		if err != nil {
			continue // detect path references something other than a known directory
		}
		if ep := expandPath(r); fileExists(ep) {
			installed = true
			binPath = ep
			break
		}
	}
	if !installed {
		if cli := resolveCLIComponent(st.plat.Runtime.CLIComponent, st.pathVars()); cli != "" {
			return true, cli
		}
	}
	return installed, binPath
}

// Status refreshes installation and fixed-port presence when no lifecycle
// operation is active. During an operation it returns the current snapshot.
func (e *Executor) Status(engine string) (EngineStatus, error) {
	return e.StatusAtPort(engine, 0)
}

// StatusAtPort is Status with an optional one-shot probe port. A positive port
// lets upgrade orchestration identify a legacy listener before changing the
// persisted backend port; successful identification updates the live state.
func (e *Executor) StatusAtPort(engine string, probePort int) (EngineStatus, error) {
	return e.statusWithContext(context.Background(), engine, probePort, probePort > 0)
}

// statusWithContext lets deadline-bound callers leave a shared presence probe
// while other status readers continue to use its result.
func (e *Executor) statusWithContext(ctx context.Context, engine string, probePort int, waitForOperation bool) (EngineStatus, error) {
	st, err := e.state(engine)
	if err != nil {
		return EngineStatus{}, err
	}
	for {
		enabled, _, _ := e.desired.get(engine)
		st.mu.Lock()
		port := st.port
		if probePort > 0 {
			port = probePort
		}
		// Normal status reads can return the current transition state. A
		// one-shot port probe or model sweep must wait for an authoritative
		// post-operation observation, within its caller's deadline.
		if st.opDone != nil {
			if waitForOperation {
				done := st.opDone
				st.mu.Unlock()
				select {
				case <-done:
					continue
				case <-ctx.Done():
					return EngineStatus{}, ctx.Err()
				}
			}
			result := statusLocked(engine, st, enabled)
			st.mu.Unlock()
			return result, nil
		}
		key := statusProbeKey{revision: st.revision, port: port}
		if st.statusRuns == nil {
			st.statusRuns = make(map[statusProbeKey]*statusProbeRun)
		}
		run := st.statusRuns[key]
		if run == nil {
			probeCtx, cancel := context.WithTimeout(context.Background(), passiveProbeTimeout)
			run = &statusProbeRun{done: make(chan struct{}), ctx: probeCtx, cancel: cancel}
			st.statusRuns[key] = run
			go e.refreshPassiveStatus(engine, st, key, run)
		}
		run.waiters++
		st.mu.Unlock()
		var waitErr error
		select {
		case <-run.done:
		case <-ctx.Done():
			waitErr = ctx.Err()
		}
		cancelRun := false
		st.mu.Lock()
		run.waiters--
		if run.waiters == 0 && st.statusRuns[key] == run {
			delete(st.statusRuns, key)
			cancelRun = true
		}
		st.mu.Unlock()
		if cancelRun {
			run.cancel()
		}
		if waitErr != nil {
			return EngineStatus{}, waitErr
		}
		if waitForOperation {
			if run.err != nil {
				return EngineStatus{}, run.err
			}
			if run.stale {
				continue
			}
			st.mu.Lock()
			if st.opDone != nil {
				st.mu.Unlock()
				continue
			}
			result := statusLocked(engine, st, enabled)
			st.mu.Unlock()
			return result, nil
		}
		return e.snapshot(engine, st), nil
	}
}

// GetInstalled lists every engine this host can run with its current status.
func (e *Executor) GetInstalled() []EngineStatus {
	var out []EngineStatus
	for _, name := range e.reg.Names() {
		status, err := e.Status(name)
		if err != nil {
			// No block for this host, such as vLLM on Windows: the engine
			// cannot be installed or run here, so it is not offered at all.
			// Silent from the client's side, so say once why: a missing
			// platform entry looks identical to a broken install from here.
			slog.Debug("engine is not offered on this host",
				"engine", name, "host", runtime.GOOS+"/"+runtime.GOARCH, "reason", err)
			continue
		}
		out = append(out, status)
	}
	return out
}

// Logs returns the engine's captured-output ring.
func (e *Executor) Logs(engine string) ([]LogLine, error) {
	st, err := e.state(engine)
	if err != nil {
		return nil, err
	}
	return st.logs.snapshot(), nil
}

// Errors returns the recent structured-error ring.
func (e *Executor) Errors() []serviceError {
	return e.reporter.snapshot()
}

func (e *Executor) snapshot(engine string, st *engineState) EngineStatus {
	enabled, _, _ := e.desired.get(engine)
	st.mu.Lock()
	defer st.mu.Unlock()
	return statusLocked(engine, st, enabled)
}

func statusLocked(engine string, st *engineState, enabled bool) EngineStatus {
	// Enabled model-selecting engines remain available for another Load or
	// request after their serving process exits unexpectedly.
	awaitingModel := st.awaitingModel || (enabled && st.plat != nil && st.plat.Runtime.WaitForModel)
	status := EngineStatus{
		Engine:        engine,
		DisplayName:   st.manifest.DisplayName,
		Installed:     st.installed,
		Enabled:       enabled || st.enabling || st.modelSwitching || st.awaitingModel,
		Running:       st.running,
		Starting:      (st.starting || st.modelSwitching) && !st.running,
		AwaitingModel: st.installed && awaitingModel && !st.running && !st.starting && !st.modelSwitching,
		Healthy:       st.healthy,
		// The published port is where PAIR routes to this engine: its own
		// port normally, the desktop app's gateway while one is validated
		// for an adopted GUI instance (see appgateway.go).
		Port: st.routingPort(),
	}
	if st.installed {
		status.Update = st.update
		status.UpdateNoticeDismissed = st.update != nil && st.dismissedUpdateVersion == st.update.LatestVersion
		status.UpdateCheckFailure = st.updateCheckFailure
	}
	return status
}

// refreshPassiveStatus stages filesystem and network observations without an
// engine operation lock. Its short commit discards the result if any lifecycle
// operation or another state update ran in the meantime. Concurrent readers of
// the same port and revision wait on one probe.
func (e *Executor) refreshPassiveStatus(engine string, st *engineState, key statusProbeKey, run *statusProbeRun) {
	defer func() {
		st.mu.Lock()
		if st.statusRuns[key] == run {
			delete(st.statusRuns, key)
		}
		close(run.done)
		st.mu.Unlock()
	}()
	defer run.cancel()
	ctx := run.ctx

	st.mu.Lock()
	if st.opDone != nil || st.revision != key.revision {
		run.stale = true
		st.mu.Unlock()
		return
	}
	running, adopted, proc := st.running, st.adopted, st.proc
	starting := st.starting
	ready := st.plat.Runtime.Ready
	mode := st.plat.Runtime.modeOrDefault()
	st.mu.Unlock()

	pathInstalled, binPath := detectPath(st)
	checkPresence := pathInstalled || mode == "process"
	checkPresence = checkPresence && key.port != 0 && ready != nil && proc == nil && (!running || adopted)
	var listener listenerProbeResult
	var identified, refusedConfirmed bool
	if checkPresence {
		probeCtx, stopProbe := context.WithTimeout(ctx, presenceRefusalWindow)
		listener = probeListener(probeCtx, ready, key.port)
		stopProbe()
		switch listener {
		case listenerProbeRefused:
			if running && adopted {
				refusedConfirmed = e.waitUnavailableContext(ctx, ready, key.port, presenceRefusalWindow)
			}
		case listenerProbeReachable:
			identified = e.probe(ctx, ready, key.port)
		}
	}
	adoptPort, adoptFromFiles := 0, false
	if checkPresence && listener == listenerProbeRefused && !starting && !(running && adopted) {
		adoptPort, adoptFromFiles = e.discoverAdoptPort(ctx, st, key.port)
	}
	if ctx.Err() != nil {
		run.err = ctx.Err()
		return
	}

	enabled, _, _ := e.desired.get(engine)
	st.mu.Lock()
	if st.opDone != nil || st.revision != key.revision {
		run.stale = true
		st.mu.Unlock()
		return
	}
	before := statusLocked(engine, st, enabled)
	oldBinPath, oldAdopted := st.binPath, st.adopted
	// The engine instance's own port before this commit. Comparisons below
	// must use it rather than before.Port: once a gateway override is
	// published, the snapshot's port is the gateway's, and comparing it to
	// the engine port would read every steady poll as a change.
	oldPort := st.port
	emit := false
	st.installed = pathInstalled
	if pathInstalled {
		st.binPath = binPath
	}
	if checkPresence {
		switch {
		case listener == listenerProbeRefused && refusedConfirmed:
			emit = before.Running || before.Healthy || oldAdopted || before.Installed != pathInstalled
			if st.healthStop != nil {
				st.healthStop()
				st.healthStop = nil
			}
			st.running = false
			st.healthy = false
			st.adopted = false
			st.adoptedFromFile = false
			if !pathInstalled {
				st.binPath = ""
			}
		case adoptPort > 0 && !st.stopping:
			// A listener on a stock port positively identified as this
			// engine: it is running, started outside PAIR, on that port.
			emit = !before.Running || !before.Healthy || !oldAdopted || oldPort != adoptPort
			st.installed = true
			st.running = true
			st.healthy = true
			st.adopted = true
			st.adoptedFromFile = adoptFromFiles
			st.port = adoptPort
			if !pathInstalled {
				st.binPath = ""
			}
		case listener == listenerProbeRefused || listener == listenerProbeIndeterminate:
			// A single refusal or an uncertain transport result cannot prove
			// an adopted service stopped.
			if running && adopted {
				st.installed = true
				if !pathInstalled {
					st.binPath = ""
				}
			}
		case identified && !st.stopping:
			emit = !before.Running || !before.Healthy || !oldAdopted || oldPort != key.port
			st.installed = true
			st.running = true
			st.healthy = true
			st.adopted = true
			if !oldAdopted || oldPort != key.port {
				// Newly adopted (or moved) on the runtime port itself: not
				// state-file-sourced. A continuing adoption keeps its source,
				// which is how an instance first found through a ready record
				// still counts as one on every later poll.
				st.adoptedFromFile = false
			}
			st.port = key.port
			if !pathInstalled {
				st.binPath = ""
			}
		case !identified && listener == listenerProbeReachable && running && adopted:
			emit = before.Healthy
			// A live listener that no longer identifies as this engine is
			// unhealthy, but its port must not be treated as free.
			st.installed = true
			st.healthy = false
			if !pathInstalled {
				st.binPath = ""
			}
		}
	}
	// While an instance adopted from this engine's own state files runs, the
	// desktop app that launched it may offer a keyless gateway to publish in
	// the instance's place. The answer is recomputed unlocked — it probes —
	// and only written back if the instance it describes is still the one
	// adopted. Anything not adopted from state files gets any cached
	// override dropped here, so a stopped or replaced instance can never
	// inherit the previous one's route.
	var (
		gwAdoptFiles *AdoptPortFiles
		gwAppHost    *AppHost
		gwEnginePort int
		gwCached     appGatewayCache
	)
	gwRefresh := st.running && st.adopted && !st.stopping && st.adoptedFromFile
	if gwRefresh {
		gwAdoptFiles = st.plat.Runtime.AdoptPortFiles
		gwAppHost = st.plat.Runtime.AppHost
		gwEnginePort = st.port
		gwCached = st.appGW
	} else {
		// Anything this is not — stopped, no longer adopted, moved to another
		// instance — drops the cached answer outright, cached refusals
		// included, so the next adoption starts from a fresh scan rather than
		// inheriting the previous instance's verdict.
		st.appGW = appGatewayCache{}
	}
	after := statusLocked(engine, st, enabled)
	hostChanged := before.Running != after.Running || oldAdopted != st.adopted || oldBinPath != st.binPath
	if before != after || oldBinPath != st.binPath || oldAdopted != st.adopted {
		st.revision++
	}
	st.mu.Unlock()
	if gwRefresh {
		// An exhausted sweep is not evidence the gateway is gone: every probe
		// on a dead context fails, and committing that zero would revert a
		// valid route to the keyed port. Keep the last known-good answer and
		// let the next sweep revalidate.
		if next := e.refreshAppGateway(ctx, gwAdoptFiles, gwAppHost, engine, gwEnginePort, gwCached); next != gwCached && ctx.Err() == nil {
			st.mu.Lock()
			if st.running && st.adopted && !st.stopping && st.port == gwEnginePort {
				previousRoute := st.routingPort()
				st.appGW = next
				if st.routingPort() != previousRoute {
					emit = true
				}
			}
			st.mu.Unlock()
		}
	}
	if hostChanged && e.refreshLMStudioOffer(ctx, st) {
		emit = true
	}
	if emit {
		e.emitState(engine)
	}
}

// reconcilePresence reconciles filesystem detection with a fixed-port engine
// service. A successful engine-specific readiness probe is authoritative even
// when the binary lives outside NVPAIR's managed paths. Conversely, readiness
// failure is not proof of shutdown: an HTTP 503 still has a live listener.
// An adopted service is only marked stopped after repeated explicit connection
// refusals, preventing a transient failed readiness response from clearing it.
//
// allowWhileStopping is true only for an explicit Start. Passive status checks
// must not undo a deliberate OFF by re-adopting a service behind st.stopping.
func (e *Executor) reconcilePresence(ctx context.Context, engine string, st *engineState, pathInstalled bool, port int, allowWhileStopping bool) presenceResult {
	st.mu.Lock()
	running := st.running
	adopted := st.adopted
	proc := st.proc
	starting := st.starting
	ready := st.plat.Runtime.Ready
	st.mu.Unlock()

	// A command-mode engine needs its control CLI. A compatible HTTP endpoint
	// alone (for example another OpenAI server on LM Studio's port) is not an
	// installation and must not suppress the installer.
	if !pathInstalled && st.plat.Runtime.modeOrDefault() != "process" {
		return presenceResult{}
	}

	if port == 0 || ready == nil || proc != nil || (running && !adopted) {
		return presenceResult{Identified: running, Occupied: running}
	}

	probeCtx, cancel := context.WithTimeout(ctx, presenceRefusalWindow)
	listener := probeListener(probeCtx, ready, port)
	cancel()
	// A closed runtime port is also the state of an engine the user started
	// themselves on a stock port. Before concluding absence, probe the
	// manifest's adopt_ports for a listener that identifies as this engine.
	adoptedFromFiles := false
	if listener == listenerProbeRefused && !starting && !(running && adopted) {
		if p, fromFiles := e.discoverAdoptPort(ctx, st, port); p > 0 {
			port = p
			listener = listenerProbeReachable
			adoptedFromFiles = fromFiles
		}
	}
	if listener == listenerProbeRefused {
		if !running || !adopted || !e.waitUnavailable(ready, port, presenceRefusalWindow) {
			return presenceResult{}
		}
		st.mu.Lock()
		changed := st.running || st.healthy || st.adopted || st.installed != pathInstalled
		if st.healthStop != nil {
			st.healthStop()
			st.healthStop = nil
		}
		st.installed = pathInstalled
		st.running = false
		st.healthy = false
		st.adopted = false
		st.adoptedFromFile = false
		st.proc = nil
		if !pathInstalled {
			// A service-only adoption has no managed image. Never leave a stale
			// path that orphan reclamation could terminate.
			st.binPath = ""
		}
		st.mu.Unlock()
		e.refreshLMStudioOffer(ctx, st)
		if changed {
			e.emitState(engine)
		}
		return presenceResult{}
	}
	if listener == listenerProbeIndeterminate {
		// DNS/routing/resource failures cannot prove the port is free. Preserve
		// existing state and prevent install/start from writing over it.
		if running && adopted {
			st.mu.Lock()
			st.installed = true
			if !pathInstalled {
				st.binPath = ""
			}
			st.mu.Unlock()
		}
		return presenceResult{Occupied: true}
	}

	identified := e.probe(ctx, ready, port)
	if !identified {
		if running && adopted {
			st.mu.Lock()
			changed := st.healthy
			st.installed = true // previously identified external service
			st.healthy = false
			if !pathInstalled {
				st.binPath = ""
			}
			st.mu.Unlock()
			if changed {
				e.emitState(engine)
			}
			return presenceResult{Occupied: true}
		}
		// A listener is present but did not identify as this engine. Do not
		// adopt it, spawn over it, or download a second copy for this port.
		return presenceResult{Occupied: true}
	}

	st.mu.Lock()
	if st.stopping && !allowWhileStopping {
		st.mu.Unlock()
		return presenceResult{Identified: true, Occupied: true}
	}
	// Detect resets installed=false on every path-miss. Do not treat that
	// internal refresh as a state transition for an already-adopted service,
	// or every status poll would emit a duplicate state-changed event.
	changed := !st.running || !st.healthy || !st.adopted || st.port != port
	continuedSameAdoption := st.adopted && st.port == port
	st.installed = true
	st.running = true
	st.awaitingModel = false
	st.healthy = true
	st.adopted = true
	if adoptedFromFiles {
		st.adoptedFromFile = true
	} else if !continuedSameAdoption {
		st.adoptedFromFile = false
	}
	st.port = port
	if allowWhileStopping {
		st.stopping = false
	}
	if !pathInstalled {
		// Detection missed, so this is explicitly an external service. Keep
		// binPath empty so stop/uninstall can never treat it as our orphan.
		st.binPath = ""
	}
	st.mu.Unlock()
	if !running || !adopted {
		e.refreshLMStudioOffer(ctx, st)
	}
	if changed {
		e.emitState(engine)
	}
	return presenceResult{Identified: true, Occupied: true}
}

// discoverAdoptPort probes the manifest's adopt_ports, then the ports
// nominated by its adopt_port_files, for a listener that positively
// identifies as this engine. The Ready probe - status plus its json_match,
// which the manifest validation requires whenever either is declared - is
// the identity test, so a foreign service on a shared stock port stays
// foreign. Returns the first matching port and whether the state files
// nominated it (0, false for none). A file-nominated adoption is special:
// the record that named the port also names the process that owns the
// instance, which is what lets a desktop app's gateway be tied to it.
func (e *Executor) discoverAdoptPort(ctx context.Context, st *engineState, primary int) (int, bool) {
	st.mu.Lock()
	ready := st.plat.Runtime.Ready
	ports := st.plat.Runtime.AdoptPorts
	apf := st.plat.Runtime.AdoptPortFiles
	current := st.port
	st.mu.Unlock()
	if ready == nil {
		return 0, false
	}
	seen := map[int]bool{0: true, primary: true, current: true}
	try := func(p int) int {
		if p < 1 || p > 65535 || seen[p] {
			return 0
		}
		seen[p] = true
		probeCtx, cancel := context.WithTimeout(ctx, passiveProbeTimeout)
		ok := e.probe(probeCtx, ready, p)
		cancel()
		if ok {
			return p
		}
		return 0
	}
	for _, p := range ports {
		if got := try(p); got > 0 {
			return got, false
		}
		if ctx.Err() != nil {
			return 0, false
		}
	}
	if apf != nil {
		field := apf.PortField
		if field == "" {
			field = "port"
		}
		for _, p := range adoptPortsFromFiles(apf.Globs, field) {
			if got := try(p); got > 0 {
				return got, true
			}
			if ctx.Err() != nil {
				return 0, false
			}
		}
	}
	return 0, false
}

// adoptPortsFromFiles reads the engine-written JSON state files matched by
// the manifest's globs and returns the ports they nominate. Files are
// nominated only: a stale file costs one failed probe, and a port reused by
// another service fails the json_match identity test.
func adoptPortsFromFiles(globs []string, field string) []int {
	const limit = 16
	var out []int
	seen := map[string]bool{}
	for _, g := range globs {
		expanded, ok := expandProbeGlob(g)
		if !ok {
			continue
		}
		matches, err := filepath.Glob(expanded)
		if err != nil {
			slog.Warn("adopt_port_files glob is not usable", "glob", g, "err", err)
			continue
		}
		for _, path := range matches {
			if seen[path] {
				continue
			}
			seen[path] = true
			data, err := os.ReadFile(path)
			if err != nil {
				slog.Debug("adopt port file could not be read", "path", path, "err", err)
				continue
			}
			var doc map[string]any
			if err := json.Unmarshal(data, &doc); err != nil {
				slog.Debug("adopt port file is not readable JSON", "path", path, "err", err)
				continue
			}
			v, ok := doc[field].(float64)
			if !ok || v != math.Trunc(v) || v < 1 || v > 65535 {
				continue
			}
			out = append(out, int(v))
			if len(out) >= limit {
				return out
			}
		}
	}
	return out
}

func (e *Executor) emitState(engine string) {
	st, err := e.state(engine)
	if err != nil {
		return
	}
	e.notify("engine:state-changed", e.snapshot(engine, st))
}
