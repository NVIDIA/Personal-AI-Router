// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"

	"nvpair-shared/applog"
	"nvpair-shared/clustertrust"
	"nvpair-shared/engines"
	enginesettings "nvpair-shared/enginesettings"
	"nvpair-shared/noderec"
	"nvpair-shared/reach"
)

// Version is stamped at build time via -ldflags "-X main.Version=...".
// See versions.json at the repo root for the source of truth.
var Version = "dev"

// ReadyParams is the payload of the one-shot "engine:ready" notification.
type ReadyParams struct {
	Version string `json:"version"`
}

type engineParam struct {
	Engine string `json:"engine"`
	Port   int    `json:"port,omitempty"`
}

// opParam is the lifecycle-op input. Port (start) and Start (install) are
// optional, per-call overrides; no manifest mutation, no persistence.
type opParam struct {
	Engine string `json:"engine"`
	Port   int    `json:"port,omitempty"`
	Bind   string `json:"bind,omitempty"`
	Start  bool   `json:"start,omitempty"`
}

type actionParam struct {
	Engine string          `json:"engine"`
	Action string          `json:"action"`
	Params json.RawMessage `json:"params,omitempty"`
	// OpID is the client's name for a pull_model request, which the frames of
	// the download it runs as carry; see validOpID. It sits beside params, not
	// in them, because params go to the engine verbatim. Other actions ignore
	// it.
	OpID string `json:"opId,omitempty"`
}

// pullClaimFrom reports the engine, model and opId of an engine:action that
// starts a download, for Executor.claimPull, and nothing for any other action.
// Malformed params are left to the handler, which owns the error response, and
// so is an opId runAction refuses: a request about to be refused claims
// nothing, so no cancel can count it among the requests it stopped.
func pullClaimFrom(params json.RawMessage) (engine, model, opID string) {
	var p actionParam
	if err := json.Unmarshal(params, &p); err != nil || p.Action != pullModelAction {
		return "", "", ""
	}
	if p.OpID != "" && !validOpID(p.OpID) {
		return "", "", ""
	}
	return p.Engine, modelFromParams(p.Params), p.OpID
}

// setPortParam is the engine:set-port input: the engine whose server port to
// change and the new port. The chosen port is persisted as a manifest
// override and applied (the engine is bounced onto it if running).
type setPortParam struct {
	Engine string `json:"engine"`
	Port   int    `json:"port"`
}

// Manager is the engine-manager's JSON-RPC front end. It dispatches the
// engine:* surface to the Executor. Long-running operations (install,
// start, stop, restart, action) run in their own goroutine so the read
// loop never blocks; the codec serializes the concurrent responses.
type Manager struct {
	preparations  modelPreparations
	settingsRelay settingsRelay
	codec         *Codec
	exec          *Executor
	peers         *peerDirectory
	addrs         *reach.Chooser
	mesh          *clustertrust.Mesh // cluster identity + pins for dialing peers' ec surfaces
	// remoteHTTP / readyHTTP are long-lived per-peer mTLS pools. A throwaway
	// Transport per engine:remote-* call leaked the idle socket. readyHTTP
	// carries the longer header budget, for the calls waitsForEngineReadiness
	// selects.
	remoteHTTP *clustertrust.PeerClientPool
	readyHTTP  *clustertrust.PeerClientPool
	// remotePulls orders an engine:remote-cancel-pull behind the remote pulls
	// it targets, the way claimPull orders a local one.
	remotePulls remotePullGate
	// catalog answers engine:catalog: the models an engine can download, as
	// opposed to the ones it already holds.
	catalog *catalogService
	cancel  context.CancelFunc
}

func NewManager(codec *Codec, exec *Executor, mesh *clustertrust.Mesh) *Manager {
	// cancel defaults to a no-op so the "shutdown" handler is safe even if
	// handleMessage is reached before Run() installs the real CancelFunc
	// (e.g. a unit test calling it directly); Run overwrites it.
	m := &Manager{
		codec: codec,
		exec:  exec,
		peers: newPeerDirectory(),
		addrs: reach.NewChooser(),
		mesh:  mesh,
		remoteHTTP: clustertrust.NewPeerClientPoolOpts(mesh, clustertrust.PeerClientOptions{
			ResponseHeaderTimeout: remoteResponseHeaderTimeout,
		}),
		readyHTTP: clustertrust.NewPeerClientPoolOpts(mesh, clustertrust.PeerClientOptions{
			ResponseHeaderTimeout: remoteReadyResponseHeaderTimeout,
		}),
		catalog: newCatalogService(),
		cancel:  func() {},
	}
	m.settingsRelay.send = codec.Notify
	m.catalog.llamaSource = func() (string, error) {
		state, err := exec.state("llamacpp")
		if err != nil {
			return "", err
		}
		state.mu.Lock()
		defer state.mu.Unlock()
		return modelSource(state.plat.Runtime), nil
	}
	exec.settingsParent = m.settingsRelay.call
	return m
}

func (m *Manager) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	defer cancel()

	if err := m.codec.Notify("engine:ready", ReadyParams{Version: Version}); err != nil {
		return fmt.Errorf("failed to send ready notification: %w", err)
	}

	// Subscribe to the broker's discovery relay for ec peers (nodes exposing the
	// remote-control surface). They arrive as discovery:nodes snapshots handled
	// in handleMessage. Non-fatal: the directory just stays empty if the parent
	// isn't a relay-aware broker, and remote calls then resolve to no target.
	if err := m.codec.Notify(noderec.MethodSubscribe, noderec.SubscribeParams{Services: []noderec.ServiceKey{noderec.ServiceEngineControl}}); err != nil {
		slog.Warn("failed to subscribe to discovery relay for ec peers", "err", err)
	}

	// Watch each engine's model lists and emit engine:models-changed on change
	// (load/unload, JIT auto-load, TTL eviction, pull, delete). Bound to ctx: stops
	// when the read loop exits below.
	go m.exec.watchLoaded(ctx)
	go m.exec.watchUpdates(ctx)
	go m.watchPeerSettings(ctx)

	// The read blocks on stdin until the parent sends something or closes it, so
	// a SIGTERM that cancels ctx would otherwise never reach the shutdown below:
	// the process would sit there, with its engines running, until stdin closed.
	readDone := make(chan error, 1)
	go func() { readDone <- m.readLoop(ctx) }()
	var err error
	select {
	case err = <-readDone:
	case <-ctx.Done():
	}
	// Cancel first so any in-flight start aborts at its readiness wait,
	// then stop engines so the parent's exit doesn't orphan them.
	cancel()
	m.exec.StopAll()
	m.remoteHTTP.CloseIdle()
	m.readyHTTP.CloseIdle()
	return err
}

func (m *Manager) readLoop(ctx context.Context) error {
	for {
		msg, err := m.codec.Read()
		if err != nil {
			if err == io.EOF || ctx.Err() != nil {
				return nil
			}
			var de *DecodeError
			if errors.As(err, &de) {
				log.Printf("JSON-RPC decode error (skipping frame): %v", err)
				continue
			}
			// Terminal transport/scanner error — stop instead of spinning.
			log.Printf("JSON-RPC read error (terminal): %v", err)
			return err
		}
		m.handleMessage(ctx, msg)
		if ctx.Err() != nil {
			return nil
		}
	}
}

func (m *Manager) handleMessage(ctx context.Context, msg *Message) {
	if m.handleModelPreparation(ctx, msg) {
		return
	}
	if m.handleSettingsMessage(ctx, msg) {
		return
	}
	if msg.Method == applog.SetLevelMethod {
		resolved, err := applog.HandleSetLevelParams(msg.Params)
		if msg.IsRequest() {
			if err != nil {
				m.codec.RespondError(msg.ID, -32602, err.Error())
				return
			}
			m.codec.Respond(msg.ID, map[string]string{"level": resolved})
		}
		if err != nil {
			slog.Warn("log/set-level rejected", "err", err)
		} else {
			slog.Info("log level changed", "level", resolved)
		}
		return
	}

	if msg.Method == noderec.NotifyNodes {
		m.applyDiscovery(msg)
		return
	}
	if msg.Method == "node/model-aliases" && msg.IsNotification() {
		// The broker's courier re-push of this node's configured cluster model
		// aliases. Only the announcement is stored here; the authoritative
		// list lives in the settings service, and every replacement arrives
		// complete (bring-up push and each change push).
		var p struct {
			Aliases *[]noderec.ModelAlias `json:"aliases"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			slog.Warn("ignoring malformed node/model-aliases notification", "err", err)
			return
		}
		// A delivered pointer is a document, empty included; a missing key is
		// not one, so the announcement goes quiet rather than claiming this
		// node configures nothing.
		if p.Aliases == nil {
			m.exec.SetModelAliases(nil)
			return
		}
		m.exec.SetModelAliases(*p.Aliases)
		return
	}
	if msg.Method == restoreEnabledMethod && msg.IsNotification() {
		go func() {
			if err := m.exec.RestoreEnabled(ctx); err != nil {
				slog.Warn("one or more enabled engines could not be restored", "err", err)
			}
		}()
		return
	}

	if !msg.IsRequest() {
		if msg.IsNotification() {
			log.Printf("ignoring incoming notification: %s", msg.Method)
		}
		return
	}

	switch msg.Method {
	case "shutdown":
		if err := m.codec.Respond(msg.ID, nil); err != nil {
			log.Printf("failed to respond to shutdown: %v", err)
		}
		log.Println("shutdown requested via JSON-RPC")
		m.cancel()

	case "engine:get-installed":
		go func() {
			m.codec.Respond(msg.ID, map[string]any{"engines": m.exec.GetInstalled()})
		}()

	case "engine:check-updates":
		var p engineParam
		if !m.parse(msg, &p) || !m.validUpdateEngine(msg, p.Engine) {
			return
		}
		go func() {
			update, err := m.exec.CheckEngineUpdate(ctx, p.Engine)
			m.respondOrErr(msg, engineUpdateResult{UpdateAvailable: update}, err)
		}()

	case "engine:dismiss-update-notice":
		var p engineUpdateRequest
		if !m.parse(msg, &p) || !m.validUpdateEngine(msg, p.Engine) {
			return
		}
		go func() {
			m.respondOrErr(msg, nil, m.exec.DismissUpdateNotice(p.Engine, p.LatestVersion))
		}()

	// Removes the engines PAIR installed. Long-running — each engine goes
	// through the full uninstall — so it runs off the read loop like the other
	// lifecycle operations.
	case "engine:uninstall-managed":
		go func() {
			m.codec.Respond(msg.ID, map[string]any{"engines": m.exec.UninstallManaged(ctx)})
		}()

	case prepareShutdownMethod:
		go func() {
			m.exec.StopAll()
			m.codec.Respond(msg.ID, nil)
		}()

	case "engine:describe":
		var p engineParam
		if !m.parse(msg, &p) {
			return
		}
		mf, ok := m.exec.reg.Get(p.Engine)
		if !ok {
			m.codec.RespondError(msg.ID, -32602, fmt.Sprintf("unknown engine %q", p.Engine))
			return
		}
		m.codec.Respond(msg.ID, mf)

	case "engine:status":
		var p engineParam
		if !m.parse(msg, &p) {
			return
		}
		go func() {
			st, err := m.exec.StatusAtPort(p.Engine, p.Port)
			m.respondOrErr(msg, st, err)
		}()

	case "engine:logs":
		var p engineParam
		if !m.parse(msg, &p) {
			return
		}
		lines, err := m.exec.Logs(p.Engine)
		m.respondOrErr(msg, map[string]any{"lines": lines}, err)

	case "engine:errors":
		m.codec.Respond(msg.ID, map[string]any{"errors": m.exec.Errors()})

	case "engine:models":
		go m.runModels(ctx, msg)

	case "engine:catalog":
		go m.runCatalog(ctx, msg)

	case "engine:install", "engine:uninstall", "engine:update", "engine:start", "engine:stop", "engine:restart":
		go m.runOp(ctx, msg)

	case "engine:set-port":
		go m.runSetPort(ctx, msg)

	case "internal:set-reserved-port":
		var p struct {
			Port int `json:"port"`
		}
		if !m.parse(msg, &p) {
			return
		}
		if err := m.exec.SetReservedPort(p.Port); err != nil {
			m.codec.RespondError(msg.ID, -32602, err.Error())
			return
		}
		m.codec.Respond(msg.ID, map[string]int{"port": p.Port})

	case "engine:action":
		// Claim a pull here rather than in the goroutine, as engine:cancel-pull
		// below latches its cancel here. Each dispatches its own goroutine, so
		// only the read loop sees the two in the order the client sent them.
		engine, model, opID := pullClaimFrom(msg.Params)
		actionCtx, release := m.exec.claimPull(ctx, engine, model, opID)
		go func() {
			defer release()
			m.runAction(actionCtx, msg)
		}()

	case "engine:cancel-pull":
		var p remoteParam
		if !m.parse(msg, &p) {
			return
		}
		if p.Engine == "" || p.Model == "" {
			m.codec.RespondError(msg.ID, -32602, "engine and model are required")
			return
		}
		// Latched here so the cancel stops the requests read before it and
		// leaves a retry read after it alone. Only the wait for the download
		// to stop and clean up runs off the read loop.
		wait := m.exec.latchPullCancel(p.Engine, p.Model)
		go func() { m.respondOrErr(msg, nil, wait(ctx)) }()

	case "engine:remote-get-installed", "engine:remote-install", "engine:remote-pull-model",
		"engine:remote-check-updates", "engine:remote-update", "engine:remote-dismiss-update-notice",
		"engine:remote-load-model", "engine:remote-unload-model", "engine:remote-delete-model", "engine:remote-cancel-pull",
		"engine:remote-start", "engine:remote-stop":
		// Place a remote pull, and a cancel chasing one, here for the same
		// reason engine:action claims a local pull: each dispatches its own
		// goroutine, so a cancel can otherwise reach the peer first, and only
		// here can it tell the pulls sent before it from a retry sent after.
		// See remotePullGate.
		order := m.remotePulls.place(msg.Method, msg.Params)
		go func() {
			defer order.end()
			m.runRemote(ctx, msg, order)
		}()

	default:
		m.codec.RespondError(msg.ID, -32601, fmt.Sprintf("method not found: %s", msg.Method))
	}
}

// lanBindAllowed reports the live value of the engine_allow_lan_bind node
// setting. Engine starts are not hot-path, so this reads through on every
// call: flipping the setting takes effect immediately, no restart needed.
// Any read failure denies (fail closed). The loopback-only default holds
// unless the setting is affirmatively on.
func (m *Manager) lanBindAllowed(ctx context.Context) bool {
	raw, err := m.settingsRelay.call(ctx, "settings/get-engine-allow-lan-bind", enginesettings.Request{}, "engine:start")
	if err != nil {
		slog.Warn("failed to read engine-allow-lan-bind setting; denying LAN bind", "err", err)
		return false
	}
	var r struct {
		Value bool `json:"value"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		slog.Warn("failed to decode engine-allow-lan-bind setting; denying LAN bind", "err", err)
		return false
	}
	return r.Value
}

// runOp executes a lifecycle op asynchronously and responds with the
// engine's resulting status (or an error).
func (m *Manager) runOp(ctx context.Context, msg *Message) {
	var p opParam
	if !m.parse(msg, &p) {
		return
	}
	if p.Engine == "" {
		m.codec.RespondError(msg.ID, -32602, "engine is required")
		return
	}
	if p.Port < 0 || p.Port > 65535 {
		m.codec.RespondError(msg.ID, -32602, "port must be between 0 and 65535")
		return
	}
	// allowLanBind carries the gate's decision into the launch path:
	// applyLiteralLaunch re-checks the bind and would fail a start
	// the gate just approved. The setting is read once, here, so the
	// gate and the launch agree on the same value.
	allowLanBind := false
	if p.Bind != "" {
		ip := net.ParseIP(p.Bind)
		if ip == nil {
			m.codec.RespondError(msg.ID, -32602, "bind must be a valid IP address")
			return
		}
		// Local starts stay on loopback unless the operator has
		// deliberately opted in: engine APIs are unauthenticated, and
		// remote starts hard-bind 127.0.0.1 (see controllifecycle.go).
		// A non-loopback override without the node setting would
		// silently put them on the LAN. The setting is read live, so
		// flipping it takes effect on the next start, no restart.
		if !ip.IsLoopback() {
			allowLanBind = m.lanBindAllowed(ctx)
			if !allowLanBind {
				m.codec.RespondError(msg.ID, -32602, "bind must be a loopback address")
				return
			}
		}
	}
	start := func() error {
		return m.exec.StartWith(ctx, p.Engine, startOpts{Port: p.Port, Bind: p.Bind, AllowLanBind: allowLanBind})
	}
	var err error
	switch msg.Method {
	case "engine:install":
		if err = m.exec.Install(ctx, p.Engine); err == nil && p.Start {
			err = start()
		}
	case "engine:uninstall":
		err = m.exec.Uninstall(ctx, p.Engine)
	case "engine:update":
		if !m.validUpdateEngine(msg, p.Engine) {
			return
		}
		err = m.exec.UpdateEngine(ctx, p.Engine)
	case "engine:start":
		err = start()
	case "engine:stop":
		err = m.exec.Stop(p.Engine)
	case "engine:restart":
		err = m.exec.Restart(ctx, p.Engine)
	}
	// A start, restart or install-and-start that the user's Stop cut short
	// answers with the status, stopped.
	if errors.Is(err, errStartStopped) {
		err = nil
	}
	if err != nil {
		if retryAt := githubUpdateRetryAt(err); msg.Method == "engine:update" && retryAt != 0 {
			m.codec.RespondErrorData(msg.ID, -32000, err.Error(), map[string]int64{"retryAt": retryAt})
			return
		}
		m.codec.RespondError(msg.ID, -32000, err.Error())
		return
	}
	st, err := m.exec.Status(p.Engine)
	m.respondOrErr(msg, st, err)
}

// runSetPort persists an engine's server port (as a manifest override) and
// applies it, responding with the engine's resulting status.
func (m *Manager) runSetPort(ctx context.Context, msg *Message) {
	var p setPortParam
	if !m.parse(msg, &p) {
		return
	}
	if p.Engine == "" {
		m.codec.RespondError(msg.ID, -32602, "engine is required")
		return
	}
	if p.Port < 1 || p.Port > 65535 {
		m.codec.RespondError(msg.ID, -32602, "port must be between 1 and 65535")
		return
	}
	st, err := m.exec.SetPort(ctx, p.Engine, p.Port)
	m.respondOrErr(msg, st, err)
}

// runModels answers engine:models with the union of running engines' model
// lists plus per-engine attribution (modelsByEngine). It runs async (like
// engine:action) because it makes one loopback HTTP call per running engine and
// must not block the read loop.
func (m *Manager) runModels(ctx context.Context, msg *Message) {
	m.codec.Respond(msg.ID, m.exec.ModelsResult(ctx))
}

// runCatalog answers engine:catalog. It is off the request goroutine because the
// LM Studio and llama.cpp sources are live fetches on a cold cache.
func (m *Manager) runCatalog(ctx context.Context, msg *Message) {
	var p catalogParams
	if !m.parse(msg, &p) {
		return
	}
	if p.Engine == "" {
		m.codec.RespondError(msg.ID, -32602, "engine is required")
		return
	}
	res, err := m.catalog.Catalog(ctx, p.Engine, p.Platform, p.Arch, p.Query, p.ModelSource)
	if err != nil {
		m.codec.RespondError(msg.ID, -32603, err.Error())
		return
	}
	// A target whose engine cannot load some weights is not offered them, as
	// filterForTarget does for MLX. The rule is the target's, not this host's.
	res.Models = withoutUnsupportedWeights(res.Models, m.exec.unsupportedWeightsFor(normalizeCatalogEngine(p.Engine), res.Platform, res.Arch))
	m.codec.Respond(msg.ID, res)
}

func (m *Manager) runAction(ctx context.Context, msg *Message) {
	var p actionParam
	if !m.parse(msg, &p) {
		return
	}
	if p.Engine == "" || p.Action == "" {
		m.codec.RespondError(msg.ID, -32602, "engine and action are required")
		return
	}
	// A model pull is routed through the streaming path so a local pull emits
	// live engine:pull-progress just like a remote pull relays
	// engine:remote-progress; the response is still the action's terminal result
	// rather than a buffered progress blob.
	var res json.RawMessage
	var err error
	if p.Action == pullModelAction {
		model := modelFromParams(p.Params)
		// The model keys the download: one naming none could not be cancelled,
		// and its frames could not be told apart from the engine's others.
		if model == "" {
			m.codec.RespondError(msg.ID, -32602, "model is required")
			return
		}
		// An opId names the request on its download's frames. An invalid one
		// is refused rather than dropped, since its client would look for it
		// on frames that never carry it.
		if p.OpID != "" && !validOpID(p.OpID) {
			m.codec.RespondError(msg.ID, -32602, invalidOpIDMessage)
			return
		}
		res, err = m.exec.PullModelStream(ctx, p.Engine, model, p.Params)
		if err != nil {
			userMsg := m.exec.reportPullFailed(p.Engine, model, err)
			m.codec.RespondError(msg.ID, -32000, userMsg)
			return
		}
	} else {
		res, err = m.exec.Action(ctx, p.Engine, p.Action, p.Params)
	}
	if err != nil {
		m.codec.RespondError(msg.ID, -32000, err.Error())
		return
	}
	// An action may have changed a model list (load/unload/pull/delete/run, or
	// a chat that JIT-loads); nudge the watcher so engine:models-changed fires
	// promptly instead of waiting for the next poll tick. Pure reads
	// (list_models/loaded_models/list_downloaded) can't change one, so skip the
	// nudge and its wasted sweep for them.
	if !residencyNeutralActions[p.Action] {
		m.exec.pokeLoaded()
	}
	m.codec.Respond(msg.ID, res)
}

// applyDiscovery folds a discovery:nodes snapshot (the broker relay's full
// filtered ec set) into the peer directory, replacing it wholesale.
func (m *Manager) applyDiscovery(msg *Message) {
	var res noderec.GetNodesResult
	if err := json.Unmarshal(msg.Params, &res); err != nil {
		slog.Debug("invalid discovery:nodes snapshot", "err", err)
		return
	}
	m.peers.set(res.Nodes)
}

func (m *Manager) parse(msg *Message, v any) bool {
	if err := json.Unmarshal(msg.Params, v); err != nil {
		m.codec.RespondError(msg.ID, -32602, "invalid params: "+err.Error())
		return false
	}
	return true
}

func (m *Manager) validUpdateEngine(msg *Message, engine string) bool {
	if _, ok := engines.ByName(engine); !ok {
		m.codec.RespondError(msg.ID, -32602, fmt.Sprintf("unknown engine %q", engine))
		return false
	}
	return true
}

func (m *Manager) respondOrErr(msg *Message, result any, err error) {
	if err != nil {
		m.codec.RespondError(msg.ID, -32000, err.Error())
		return
	}
	m.codec.Respond(msg.ID, result)
}
