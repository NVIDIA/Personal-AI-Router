// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"nvpair-shared/httpcon"
)

const (
	unavailableConfirmations  = 3
	engineIdentityProbeHeader = "X-NVPAIR-Engine-Identity-Probe"
	maxProbeJSONBytes         = 1 << 20
)

// probeReadTimeout is how long one read of an engine that may not be answering gets:
// the identity probe, over HTTP or over a socket; the read of where a running engine
// loaded its model from; and the residency join an eject guard asks for. They share a
// bound because they are the same kind of question — put to a process PAIR does not own,
// on the way to saying something true about it — and a caller that waited longer than
// this for one of them would be waiting, not asking. Var, not const, so a case can watch
// a caller give up on a read that never comes back without waiting out the real bound.
var probeReadTimeout = 3 * time.Second

type listenerProbeResult uint8

const (
	listenerProbeIndeterminate listenerProbeResult = iota
	listenerProbeReachable
	listenerProbeRefused
)

// waitDetect polls Detect until it reports `want` or the timeout
// elapses. Installers/uninstallers (notably Windows Inno setups) often
// finish their file work asynchronously, so a single immediate check
// races them.
func (e *Executor) waitDetect(engine string, want bool, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		if ok, _ := e.Detect(engine); ok == want {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// startOpts carries per-call start overrides. Zero values mean "use the
// manifest": Port 0 => the manifest port (which may itself be 0 =
// auto-assign a free loopback port); Bind "" => the manifest's
// runtime.bind (which itself defaults to loopback). AllowLanBind carries
// the engine_allow_lan_bind decision the engine:start gate already made:
// a non-loopback bind passes the gate only when the operator opted in,
// and the launch path must honor that same decision instead of
// re-imposing loopback-only. Callers that did not go through the gate
// leave it false, so a non-loopback bind still fails closed at launch.
type startOpts struct {
	RequireOwned bool
	Port         int
	Bind         string
	AllowLanBind bool
}

// effectiveBind picks the listen address substituted as {host}: a per-call
// override wins, else the manifest's runtime.bind, else loopback (the safe
// default for an engine that does not opt into LAN exposure).
func effectiveBind(manifestBind, override string) string {
	switch {
	case override != "":
		return override
	case manifestBind != "":
		return manifestBind
	default:
		return "127.0.0.1"
	}
}

// Start launches the engine and waits for its readiness probe, then
// begins the health loop. No-op if already running. It branches on the
// runtime mode: "process" (spawn + own the process) or "command" (run
// bring-up commands; liveness comes from the probe).
func (e *Executor) Start(ctx context.Context, engine string) error {
	return e.StartWith(ctx, engine, startOpts{})
}

// StartWith is Start with per-call overrides. The overrides are not
// persisted — a service restart reverts to the manifest.
func (e *Executor) StartWith(ctx context.Context, engine string, opts startOpts) error {
	st, err := e.state(engine)
	if err != nil {
		return err
	}
	st.lockOperation()
	defer st.unlockOperation()
	st.mu.Lock()
	st.enabling = true
	st.mu.Unlock()
	defer func() {
		st.mu.Lock()
		st.enabling = false
		st.mu.Unlock()
		e.emitState(engine)
	}()
	if err := e.doStart(ctx, st, engine, opts); err != nil {
		return e.startStopped(st, err)
	}
	return e.setDesiredEnabled(engine, true)
}

// errStartStopped marks a start that Stop or Eject cut short. An explicit Start
// replies with the stopped engine's status. Model preparation replies with HTTP
// 503 so the proxy can try another node.
var errStartStopped = errors.New("the start was stopped")

// startStopped wraps a failed start's error in errStartStopped when a Stop or
// Eject cut it short. Callers must still hold st.opMu: the Stop that cancelled
// the start waits for it, so it is still counted as waiting.
func (e *Executor) startStopped(st *engineState, err error) error {
	if e.stopWaiting(st) && !e.shuttingDown.Load() {
		return fmt.Errorf("%w: %w", errStartStopped, err)
	}
	return err
}

// doStart performs the start. Callers must hold st.opMu.
func (e *Executor) doStart(ctx context.Context, st *engineState, engine string, opts startOpts) error {
	ctx, cancel := context.WithCancel(ctx)
	st.mu.Lock()
	st.startCancel = cancel
	st.mu.Unlock()
	defer func() {
		cancel()
		st.mu.Lock()
		st.startCancel = nil
		st.mu.Unlock()
	}()
	if e.shuttingDown.Load() || e.stopWaiting(st) {
		return context.Canceled
	}
	if st.retryUpdateRecovery {
		if err := recoverStagedEngineInstall(st); err != nil {
			return err
		}
	}

	st.mu.Lock()
	running := st.running
	adopted := st.adopted
	if running && !adopted {
		st.mu.Unlock()
		return nil
	}
	st.mu.Unlock()

	// A start refused before bring-up is reported like one that fails during
	// it. A desktop Start is sent without waiting for the reply and learns the
	// outcome from engine:state-changed or a start-failed error, and a refusal
	// changes no state, so without the report the engine stays shown as
	// starting.
	refuse := func(err error) error {
		e.reportStartFailedUnlessShuttingDown(ctx, engine, err)
		return err
	}
	pathInstalled, _ := e.Detect(engine)
	rt := st.plat.Runtime
	port := st.port
	if opts.Port > 0 {
		port = opts.Port
	}
	if port == 0 {
		p, err := freePort()
		if err != nil {
			return refuse(fmt.Errorf("allocate port: %w", err))
		}
		port = p
	}
	if err := e.reservedPortError(port); err != nil {
		return refuse(err)
	}
	presence := e.reconcilePresence(ctx, engine, st, pathInstalled, port, true)
	if presence.Identified {
		if opts.RequireOwned {
			return refuse(fmt.Errorf("cannot apply launch settings: another process already owns the server port"))
		}
		// The engine answers on presence.Port, which is wherever it really is
		// rather than the port PAIR asked about, so the health loop follows it.
		slog.Info("adopting already-running external engine", "engine", engine, "port", presence.Port)
		st.mu.Lock()
		st.gen++
		gen := st.gen
		st.authBlocked = false
		st.mu.Unlock()
		e.reporter.clear(startFailedID(engine))
		e.reporter.clear(exitedID(engine))
		e.reporter.clear(unhealthyID(engine))
		e.reporter.clear(authBlockedID(engine))
		if rt.Health != nil {
			hctx, cancel := context.WithCancel(context.Background())
			st.mu.Lock()
			if st.healthStop != nil {
				st.healthStop()
			}
			st.healthStop = cancel
			st.mu.Unlock()
			go e.runHealth(hctx, st, engine, presence.Port, gen)
		}
		return nil
	}
	// Only what sits on the port a new copy would bind, or an engine that will
	// not answer PAIR for credentials, keeps it from starting. A stranger on a
	// port this engine merely searches is not in the way of a server bound
	// somewhere else, and PAIR hands MTPLX the port to bind.
	if presence.obs.spawnBlocked() && rt.modeOrDefault() == "process" {
		return refuse(errors.New(presence.obs.startRefusal(engine, st.manifest.DisplayName)))
	}
	// Not reported: a client offers Install, not Start, for an engine that is
	// not installed, and an engine removed outside PAIR would otherwise raise an
	// error on every launch that restores it.
	if !pathInstalled {
		return fmt.Errorf("engine %q is not installed", engine)
	}
	// An engine whose model is a launch argument cannot start without one. vLLM
	// would serve, and first download, a default model of its own instead.
	if flags := modelLaunchFlags(st.manifest); len(flags) > 0 {
		tokens, err := parseLaunchText(e.launchStateLocked(engine, st).LaunchText)
		if model := launchModelValue(tokens, flags); err == nil && model == "" {
			if rt.WaitForModel {
				st.mu.Lock()
				st.awaitingModel = true
				st.stopping = false
				st.port = port
				st.mu.Unlock()
				e.emitState(engine)
				return nil
			}
			return refuse(fmt.Errorf("%s has no model selected; load a model to start it", st.manifest.DisplayName))
		}
	}
	vars := st.pathVars()
	vars["host"] = effectiveBind(rt.Bind, opts.Bind)
	vars["port"] = strconv.Itoa(port)
	if cli := observedEngineCLI(st); cli != "" {
		vars["cli"] = cli
	}

	// Report the start while it runs, which for vLLM can be minutes of
	// downloading and loading, so every client shows the engine as starting
	// rather than off, whoever started it.
	st.mu.Lock()
	st.port = port
	st.stopping = false
	st.awaitingModel = false
	st.starting = true
	st.mu.Unlock()
	e.emitState(engine)

	err := e.bringUp(ctx, st, engine, rt, port, vars, opts.AllowLanBind)
	st.mu.Lock()
	st.starting = false
	st.mu.Unlock()
	if err != nil {
		e.emitState(engine)
		return err
	}

	st.mu.Lock()
	st.running = true
	st.healthy = true
	st.adopted = false
	st.authBlocked = false
	st.gen++
	gen := st.gen
	st.mu.Unlock()
	e.reporter.clear(startFailedID(engine))
	e.reporter.clear(exitedID(engine))
	e.reporter.clear(unhealthyID(engine))
	e.reporter.clear(authBlockedID(engine))
	e.emitState(engine)

	st.mu.Lock()
	proc := st.proc
	st.mu.Unlock()
	if proc != nil {
		e.watch(st, engine, proc)
	}

	if rt.Health != nil {
		hctx, cancel := context.WithCancel(context.Background())
		st.mu.Lock()
		st.healthStop = cancel
		st.mu.Unlock()
		go e.runHealth(hctx, st, engine, port, gen)
	}
	return nil
}

func (e *Executor) bringUp(ctx context.Context, st *engineState, engine string, rt Runtime, port int, vars map[string]string, allowLanBind bool) error {
	if rt.modeOrDefault() == "command" {
		return e.bringUpCommand(ctx, st, engine, rt, port, vars, allowLanBind)
	}
	return e.bringUpProcess(ctx, st, engine, rt, port, vars, allowLanBind)
}

// bringUpProcess spawns the engine as a foreground process this service
// owns, then waits for readiness.
func (e *Executor) bringUpProcess(ctx context.Context, st *engineState, engine string, rt Runtime, port int, vars map[string]string, allowLanBind bool) error {
	// The readiness allowance counts from here, so the work before launch
	// (vLLM's metadata fetch and tool-parser probe) is inside it, and a start
	// stays within what a remote peer waits for.
	began := time.Now()
	st.mu.Lock()
	binPath := st.binPath
	st.mu.Unlock()
	launch, err := resolveProcessLaunch(rt, binPath, vars, allowLanBind)
	if err == nil {
		err = validateEffectiveLaunch(rt, launch, vars["host"], vars["port"])
	}
	if err != nil {
		e.reportStartFailedUnlessShuttingDown(ctx, engine, err)
		return err
	}
	// The hub cache vLLM itself will use, from the environment it is started
	// with, and the model it serves. Auto-launch adds sizing and parser flags
	// but never changes --model or --revision, so they are read once here.
	env := hfEnv(launch.Env)
	hub := hfLaunchHub(launch.Args, env)
	model, _ := launchFlagValue(launch.Args, "--model")
	revision := hfRevision(launch.Args)
	fetch := sync.OnceValues(func() (hfPendingModel, bool) {
		return e.fetchHFMetadata(ctx, st, hub, model, revision, env)
	})
	launch = applyAutoLaunch(ctx, engine, rt, launch, hub, fetch)
	if err := checkLaunchWeights(rt.UnsupportedWeights, launch.Args, hub, fetch); err != nil {
		werr := fmt.Errorf("start %s: %w", engine, err)
		e.reportStartFailedUnlessShuttingDown(ctx, engine, werr)
		return werr
	}
	modelScopeEndpoint := ""
	if engine == "llamacpp" && modelSource(rt) == "modelscope" {
		modelScopeEndpoint, err = e.modelScopeEndpoint()
		if err != nil {
			return err
		}
		if launch.Env == nil {
			launch.Env = map[string]string{}
		}
		for key := range launch.Env {
			if environmentKey(key) == environmentKey("MODEL_ENDPOINT") {
				delete(launch.Env, key)
			}
		}
		launch.Env["MODEL_ENDPOINT"] = modelScopeEndpoint
	}

	diagnostics := newStartupOutput(launchDiagnosticArgs(rt), launch.Env)
	defer diagnostics.close()
	proc, err := startManagedProc(launch.Bin, launch.Args, launch.Env, func(stream, line string) {
		line = redactModelScopeEndpoint(line, modelScopeEndpoint)
		_, _ = diagnostics.Write([]byte(line + "\n"))
		// Vendor diagnostics may echo arbitrary custom arguments. Keep those
		// out of exported engine logs; report exit/readiness failures separately.
		if !rt.hasCustomLaunch() {
			st.logs.append(stream, line)
		}
	})
	if err != nil {
		werr := fmt.Errorf("start %s: %w", engine, err)
		e.reportStartFailedUnlessShuttingDown(ctx, engine, werr)
		return werr
	}
	st.mu.Lock()
	st.proc = proc
	st.mu.Unlock()

	readyCtx, readyCancel := context.WithCancel(ctx)
	defer readyCancel()
	go func() {
		select {
		case <-proc.done:
			readyCancel()
		case <-readyCtx.Done():
		}
	}()
	readyErr := e.waitReady(readyCtx, rt.Ready, port, began)
	select {
	case <-proc.done:
		readyErr = fmt.Errorf("process exited before readiness; check the launch options")
	default:
	}
	if err := readyErr; err != nil {
		// Clean up the failed start before returning its single readiness error.
		st.mu.Lock()
		st.stopping = true
		st.mu.Unlock()
		proc.stop(e.stopGraceFor(rt))
		st.mu.Lock()
		st.proc = nil
		st.mu.Unlock()
		werr := fmt.Errorf("engine %q did not become ready: %w", engine, diagnostics.failure(ctx, err))
		e.reportStartFailedUnlessShuttingDown(ctx, engine, werr)
		e.emitState(engine)
		return werr
	}
	return nil
}

// bringUpCommand runs the manifest's ordered start commands (for a
// daemon-style engine such as LM Studio), then waits for readiness.
// There is no owned process — liveness comes from the probe.
func (e *Executor) bringUpCommand(ctx context.Context, st *engineState, engine string, rt Runtime, port int, vars map[string]string, allowLanBind bool) error {
	st.mu.Lock()
	st.proc = nil
	st.mu.Unlock()
	started := false
	cleanup := func(startErr error) error {
		if !started {
			return startErr
		}
		if stopErr := e.runCommandStop(st, engine, rt, port); stopErr != nil {
			// A non-zero stop CLI can still have taken the daemon down. Confirm
			// that before surfacing a cleanup failure.
			if rt.Ready != nil && e.waitUnavailable(rt.Ready, port, time.Second) {
				return startErr
			}
			return errors.Join(startErr, fmt.Errorf("clean up failed %s start: %w", engine, stopErr))
		}
		return startErr
	}
	if engine == "lmstudio" && rt.CLI != "" {
		e.startLMStudioHost(ctx, expandPath(rt.CLI))
	}
	for index := range rt.Start {
		launch, err := resolveRuntimeCommand(rt, index, vars, allowLanBind)
		if err != nil {
			e.reportStartFailedUnlessShuttingDown(ctx, engine, err)
			return cleanup(err)
		}
		if launch.Bin == "" {
			continue
		}
		if rt.EditableLaunch != nil && index == rt.EditableLaunch.StartIndex {
			if err := validateEffectiveLaunch(rt, launch, vars["host"], vars["port"]); err != nil {
				e.reportStartFailedUnlessShuttingDown(ctx, engine, err)
				return cleanup(err)
			}
		}
		argv := append([]string{launch.Bin}, launch.Args...)
		run := e.runCommand
		if rt.LaunchArgs != nil || rt.LaunchEnv != nil || len(launch.Env) > 0 {
			run = func(ctx context.Context, argv []string) error {
				return runPrivateLaunchCommand(ctx, argv, launch.Env, launchDiagnosticArgs(rt))
			}
			// A vendor command may spawn its daemon and then exit unsuccessfully.
			// Attempt its official cleanup even if the first command failed.
			started = true
		}
		if err := run(ctx, argv); err != nil {
			werr := fmt.Errorf("start command failed: %w", err)
			e.reportStartFailedUnlessShuttingDown(ctx, engine, werr)
			return cleanup(werr)
		}
		// A successful control command may have launched a detached daemon.
		// From here on, any readiness/cancellation failure must run the bounded
		// official stop command before Start releases the lifecycle lock.
		started = true
	}
	if err := e.waitReady(ctx, rt.Ready, port, time.Now()); err != nil {
		werr := fmt.Errorf("engine %q did not become ready: %w", engine, err)
		e.reportStartFailedUnlessShuttingDown(ctx, engine, werr)
		e.emitState(engine)
		return cleanup(werr)
	}
	return nil
}

// Capture vendor startup diagnostics without interpreting engine options.
func runPrivateLaunchCommand(ctx context.Context, argv []string, environment map[string]string, privateArgs []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("launch executable is missing")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	diagnostics := newStartupOutput(privateArgs, environment)
	defer diagnostics.close()
	cmd.Stdout, cmd.Stderr = diagnostics, diagnostics
	if len(environment) > 0 {
		cmd.Env = os.Environ()
		for key, value := range environment {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	configureSysProcAttr(cmd)
	if err := cmd.Run(); err != nil {
		return diagnostics.failure(ctx, fmt.Errorf("launch command failed: %w", err))
	}
	return nil
}

// watch reports an unexpected engine exit (one not initiated by Stop).
func (e *Executor) watch(st *engineState, engine string, proc *managedProc) {
	go func() {
		<-proc.done
		st.mu.Lock()
		stopping := st.stopping
		current := st.proc == proc
		if current {
			st.proc = nil
			st.running = false
			st.healthy = false
			st.revision++
			if st.healthStop != nil {
				st.healthStop()
				st.healthStop = nil
			}
		}
		st.mu.Unlock()
		if current && !stopping {
			e.reporter.report(serviceError{
				ID: exitedID(engine), Message: engine + " exited unexpectedly",
				Severity: "error", Action: "none", EngineType: engine,
			})
			e.emitState(engine)
		}
	}()
}

// Stop terminates a running engine. In process mode it signals the
// owned process (graceful then forced); in command mode it runs the
// manifest's stop command. No-op if not running.
func (e *Executor) Stop(engine string) error {
	st, err := e.state(engine)
	if err != nil {
		return err
	}
	done, _ := e.requestStop(st)
	defer done()
	st.lockOperation()
	defer st.unlockOperation()
	stopErr := e.doStop(st, engine)
	// A user-initiated Stop is explicit OFF intent. Persist it even when
	// doStop declines a genuinely-foreign listener we can't terminate, so the
	// health loop and RestoreEnabled honor the OFF instead of flipping the
	// engine back on. Restart and StopAll call doStop directly and never
	// rewrite intent — shutdown must not erase the user's saved choice.
	setErr := e.setDesiredEnabled(engine, false)
	// Explicit commands must finish the client's transitional state even when
	// the engine was already stopped and doStop had no change to announce.
	if stopErr == nil {
		if st.retryUpdateRecovery {
			stopErr = recoverStagedEngineInstall(st)
		}
		e.emitState(engine)
	}
	return errors.Join(stopErr, setErr)
}

// doStop performs the stop. Callers must hold st.opMu.
func (e *Executor) doStop(st *engineState, engine string) error {
	rt := st.plat.Runtime
	mode := rt.modeOrDefault()
	st.mu.Lock()
	if !st.running {
		// A Stop during an in-flight passive adoption still records OFF. The
		// old probe is invalidated by the operation revision, and later status
		// checks must not adopt the listener behind the user's explicit Stop.
		st.stopping = true
		wasAwaiting := st.awaitingModel
		st.awaitingModel = false
		st.mu.Unlock()
		if wasAwaiting {
			e.emitState(engine)
		}
		return nil
	}
	proc := st.proc
	port := st.port
	adopted := st.adopted
	binPath := st.binPath
	if mode != "command" && proc == nil {
		st.mu.Unlock()
		if adopted {
			if rt.Ready != nil && e.waitUnavailable(rt.Ready, port, time.Second) {
				e.markStopped(st, engine)
				return nil
			}
			// The listener is still up. If it's a PAIR-managed orphan on our
			// own port — our engine binary left running by a prior run that
			// lost its handle — reclaim it by terminating the PID bound to the
			// port, so a user OFF actually takes effect instead of being
			// refused forever. This is precise to the port, so a genuine
			// desktop app on a different port (e.g. Ollama's own :11434 while
			// we manage :11435) is never touched; we decline only a process
			// whose image we can't confirm is ours.
			pid, image, ok := pidOnPort(port)
			if ok && isManagedInstallPath(binPath, st.installDir) && (isOurEngineImage(image, binPath) || procRunsScript(pid, binPath)) {
				st.mu.Lock()
				st.stopping = true
				if st.healthStop != nil {
					st.healthStop()
					st.healthStop = nil
				}
				st.mu.Unlock()
				grace := e.stopGraceFor(rt)
				terminatePID(pid, grace)
				if !pidAlive(pid) {
					e.markStopped(st, engine)
					return nil
				}
				if rt.Ready == nil || e.waitUnavailable(rt.Ready, port, grace+2*time.Second) {
					e.markStopped(st, engine)
					return nil
				}
			}
			e.emitState(engine)
			if ok {
				return fmt.Errorf("cannot stop engine %q: it is running under external management (pid %d, %s); stop it in its own application, then retry", engine, pid, image)
			}
			return fmt.Errorf("cannot stop engine %q: it is running under external management; stop it in its own application, then retry", engine)
		}
		e.emitState(engine)
		return fmt.Errorf("cannot stop engine %q: no NVPAIR-owned process is available to stop", engine)
	}
	st.stopping = true
	if st.healthStop != nil {
		st.healthStop()
		st.healthStop = nil
	}
	st.mu.Unlock()

	if mode == "command" {
		sp := rt.Stop
		if sp == nil || len(sp.Cmd) == 0 {
			return e.reconcileFailedCommandStop(st, engine, true, fmt.Errorf("cannot stop engine %q: no stop command is configured", engine))
		}
		if err := e.runCommandStop(st, engine, rt, port); err != nil {
			return e.reconcileFailedCommandStop(st, engine, rt.Ready == nil || !e.waitUnavailable(rt.Ready, port, time.Second), err)
		}
	} else if proc != nil {
		proc.stop(e.stopGraceFor(rt))
	}

	e.markStopped(st, engine)
	return nil
}

// runCommandStop executes a command-mode engine's bounded official stop CLI
// and confirms that its listener closes. It is shared by normal Stop and by
// failed/cancelled startup cleanup after a start CLI has detached a daemon.
func (e *Executor) runCommandStop(st *engineState, engine string, rt Runtime, port int) error {
	sp := rt.Stop
	if sp == nil || len(sp.Cmd) == 0 {
		return fmt.Errorf("cannot stop engine %q: no stop command is configured", engine)
	}
	vars := st.pathVars()
	vars["port"] = strconv.Itoa(port)
	if cli := observedEngineCLI(st); cli != "" {
		vars["cli"] = cli
	}
	argv, err := resolveArgs(sp.Cmd, vars)
	if err != nil {
		return fmt.Errorf("resolve %s stop command: %w", engine, err)
	}
	for i := range argv {
		argv[i] = expandPath(argv[i])
	}
	// Bound the stop CLI (e.g. `lms server stop`): the broker no longer
	// force-kills engine-manager on a timeout, so an unbounded stop command
	// would wedge StopAll and, in turn, the whole app shutdown.
	stopCtx, cancelStop := context.WithTimeout(context.Background(), commandStopTimeout(rt))
	var runErr error
	if engine == "lmstudio" && slices.Equal(sp.Cmd, []string{"{cli}", "daemon", "down"}) {
		runErr = e.stopLMStudio(stopCtx, argv[0])
	} else {
		runErr = e.runCommand(stopCtx, argv)
	}
	cancelStop()
	if runErr != nil {
		return fmt.Errorf("stop %s: %w", engine, runErr)
	}
	if rt.Ready != nil {
		grace := 5 * time.Second
		if sp.GraceS > 0 {
			grace = time.Duration(sp.GraceS) * time.Second
		}
		if !e.waitUnavailable(rt.Ready, port, grace) {
			return fmt.Errorf("stop %s: engine is still serving on port %d after %s", engine, port, grace)
		}
	}
	return nil
}

// stopGrace is how long to wait after a graceful stop before escalating to a
// forced kill, taken from the manifest's stop spec: default 5s, the spec's
// grace_s when set, or 0 when the spec asks for an immediate kill.
// shutdownStopGraceCap is the longest an engine is given to exit on a polite
// signal once the whole service is shutting down. The parent bounds the engine
// stop to a few seconds (the broker allows engine-manager 5s for it) and then
// kills engine-manager, which cannot escalate to a forced kill after that: the
// engine, running in its own process group, would be left behind. So at
// shutdown the force kill has to come inside that window, however generous the
// manifest's grace is for an ordinary stop. An engine that is still loading
// (vLLM with its weights half read) does not answer a polite signal at all.
const shutdownStopGraceCap = 3 * time.Second

// stopGraceFor is the grace for stopping an engine now: the manifest's, capped
// during shutdown.
func (e *Executor) stopGraceFor(rt Runtime) time.Duration {
	grace := stopGrace(rt)
	if e.shuttingDown.Load() && grace > shutdownStopGraceCap {
		return shutdownStopGraceCap
	}
	return grace
}

func stopGrace(rt Runtime) time.Duration {
	grace := 5 * time.Second
	if sp := rt.Stop; sp != nil {
		if sp.GraceS > 0 {
			grace = time.Duration(sp.GraceS) * time.Second
		}
		if strings.EqualFold(sp.Signal, "kill") {
			grace = 0
		}
	}
	return grace
}

// commandStopTimeout bounds how long a command-mode stop CLI is allowed to run
// before it is cancelled. Derived from the manifest grace with a floor, so a
// hung stop command can never wedge StopAll now that the broker no longer
// force-kills engine-manager on a timeout.
func commandStopTimeout(rt Runtime) time.Duration {
	t := max(stopGrace(rt), 5*time.Second)
	return t
}

func (e *Executor) markStopped(st *engineState, engine string) {
	st.mu.Lock()
	if st.healthStop != nil {
		st.healthStop()
		st.healthStop = nil
	}
	st.running = false
	st.awaitingModel = false
	st.healthy = false
	st.stopping = true
	st.adopted = false
	st.proc = nil
	st.mu.Unlock()
	// A deliberately-stopped engine has no live unhealthy/crash condition.
	e.reporter.clear(unhealthyID(engine))
	e.reporter.clear(exitedID(engine))
	e.emitState(engine)
}

// waitUnavailable confirms that an engine's listener is gone before reporting
// it stopped. Readiness and reachability are deliberately separate here: a
// live listener returning 503 is unhealthy, not stopped. A successful control
// command is likewise not proof that its daemon actually exited. The port a stop
// was carried out against has no relocation to follow, so this asks that one port.
func (e *Executor) waitUnavailable(p *Probe, port int, timeout time.Duration) bool {
	return e.confirmPortsQuiet(context.Background(), p, singlePortSweep(port), timeout)
}

// probeListener reports whether the transport endpoint described by a
// readiness probe accepts connections, explicitly refuses them, or cannot be
// determined. Callers must fail closed on indeterminate results.
func probeListener(ctx context.Context, p *Probe, port int) listenerProbeResult {
	addr, err := probeListenerAddress(p, port)
	if err != nil {
		return listenerProbeIndeterminate
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	if err == nil {
		_ = conn.Close()
		return listenerProbeReachable
	}
	if ctx.Err() != nil {
		return listenerProbeIndeterminate
	}
	if !isConnectionRefused(err) {
		return listenerProbeIndeterminate
	}
	// Only an explicit connection refusal proves there is no listener. DNS,
	// routing, firewall, timeout, and resource errors remain indeterminate.
	return listenerProbeRefused
}

func isConnectionRefused(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	if runtime.GOOS == "windows" {
		const wsaeconnrefused syscall.Errno = 10061
		return errno == wsaeconnrefused
	}
	return errno == syscall.ECONNREFUSED
}

func probeListenerAddress(p *Probe, port int) (string, error) {
	if p == nil {
		return "", errors.New("no probe configured")
	}
	vars := map[string]string{"port": strconv.Itoa(port)}
	if p.HTTP != "" {
		raw, err := resolvePlaceholders(p.HTTP, vars)
		if err != nil {
			return "", err
		}
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return "", fmt.Errorf("invalid HTTP probe URL %q", raw)
		}
		servicePort := u.Port()
		if servicePort == "" {
			switch strings.ToLower(u.Scheme) {
			case "http":
				servicePort = "80"
			case "https":
				servicePort = "443"
			default:
				return "", fmt.Errorf("HTTP probe URL %q has no port", raw)
			}
		}
		return net.JoinHostPort(u.Hostname(), servicePort), nil
	}
	if p.TCP != "" {
		addr, err := resolvePlaceholders(p.TCP, vars)
		if err != nil {
			return "", err
		}
		if _, _, err := net.SplitHostPort(addr); err != nil {
			return "", fmt.Errorf("invalid TCP probe address %q: %w", addr, err)
		}
		return addr, nil
	}
	return "", errors.New("probe has no HTTP or TCP endpoint")
}

// reconcileFailedCommandStop keeps the in-memory state aligned with the
// readiness endpoint after a stop command fails or fails to take effect.
func (e *Executor) reconcileFailedCommandStop(st *engineState, engine string, running bool, stopErr error) error {
	if !running {
		e.markStopped(st, engine)
		slog.Warn("engine stop command returned an error, but the endpoint is confirmed down", "engine", engine, "err", stopErr)
		return nil
	}
	rt := st.plat.Runtime
	var port int
	var healthCtx context.Context
	var gen int64

	st.mu.Lock()
	port = st.port
	st.running = true
	st.healthy = true
	st.stopping = false
	if rt.Health != nil {
		st.gen++
		gen = st.gen
		var cancel context.CancelFunc
		healthCtx, cancel = context.WithCancel(context.Background())
		st.healthStop = cancel
	}
	st.mu.Unlock()

	if healthCtx != nil {
		go e.runHealth(healthCtx, st, engine, port, gen)
	}
	e.emitState(engine)
	return stopErr
}

// Restart stops then starts the engine, holding the op lock across both
// so nothing can interleave between the stop and the start.
func (e *Executor) Restart(ctx context.Context, engine string) error {
	st, err := e.state(engine)
	if err != nil {
		return err
	}
	st.lockOperation()
	defer st.unlockOperation()
	if err := e.doStop(st, engine); err != nil {
		return err
	}
	if err := e.doStart(ctx, st, engine, startOpts{}); err != nil {
		return e.startStopped(st, err)
	}
	return e.setDesiredEnabled(engine, true)
}

// StopAll rejects new starts and terminates every running engine during
// shutdown without changing the user's saved ON/OFF intent.
//
// It stops every download too, and starts no more. A download's tool is no
// engine, so stopping the engines would leave it running past engine-manager's
// exit, above all one a peer started, whose request nothing else cancels. The
// sweep waits for the downloads while the engines stop, for at most
// downloadShutdownBudget. Shutdown is no cancel someone asked for, so a
// download only it stopped keeps its partial files for the next attempt to
// resume.
//
// Two entry points ask for it on an ordinary quit — the
// engine:prepare-shutdown handler, which the broker calls from its own
// teardown, and the stdin-EOF path in Run, which follows when the broker then
// closes stdin — because each is the right trigger for a different way of
// being shut down: a broker ordering its teardown, and a parent that simply
// severed the pipe.
//
// One sweep runs per process, and every caller returns only once it has
// finished. A caller that returned while the sweep was still running would
// report engines stopped before they were: the broker would close stdin,
// engine-manager would exit, and the engines it launched would be orphaned.
// Repeating the sweep would re-pay doStop's readiness probe for every adopted
// engine whose stop it declines, each time.
//
// A later caller does retry the engines whose stop failed through a process
// handle or a stop command, such as an `lms server stop` that errored, because
// another attempt can succeed where a declined stop cannot.
func (e *Executor) StopAll() {
	swept := false
	e.stopAllOnce.Do(func() {
		swept = true
		e.stopAllNow()
	})
	if !swept {
		e.retryFailedStops()
	}
}

func (e *Executor) stopAllNow() {
	e.shuttingDown.Store(true)
	downloads := e.stopDownloads()
	e.mu.Lock()
	names := make([]string, 0, len(e.engines))
	for n := range e.engines {
		names = append(names, n)
	}
	e.mu.Unlock()
	var stopping sync.WaitGroup
	stopping.Go(func() { awaitDownloads(downloads) })
	e.failedStops = e.stopEngines(names)
	stopping.Wait()
	e.mu.Lock()
	if e.modelScope != nil {
		_ = e.modelScope.Close()
	}
	e.mu.Unlock()
}

// retryFailedStops tries again to stop the engines whose stop failed in the
// sweep. Callers take turns, so two retries never stop one engine at once.
func (e *Executor) retryFailedStops() {
	e.retryMu.Lock()
	defer e.retryMu.Unlock()
	if len(e.failedStops) == 0 {
		return
	}
	e.failedStops = e.stopEngines(e.failedStops)
}

// stopEngines stops the named engines and returns those whose stop failed
// through a process handle or a stop command, the failures a later attempt can
// fix. Without either, doStop declines a foreign listener or has already
// escalated against PAIR's own orphan, and a retry would only repeat that.
//
// Engines stop concurrently. Each doStop can wait up to the manifest grace
// (default 5s) for its engine to exit, so a sequential sweep would take
// sum(grace) across engines and let a slow first engine delay — or, if the
// parent severs us mid-sweep, entirely prevent — every later engine from even
// being signaled. Running them in parallel bounds the whole sweep to ~one grace
// and guarantees every engine gets its stop signal immediately. Each engine
// still serializes on its own opMu, so this is safe.
func (e *Executor) stopEngines(names []string) []string {
	var wg sync.WaitGroup
	// Each goroutine writes only its own index, so no lock is needed.
	retry := make([]bool, len(names))
	for i, n := range names {
		st, err := e.state(n)
		if err != nil {
			continue
		}
		wg.Go(func() {
			st.mu.Lock()
			cancel := st.startCancel
			retryable := st.plat.Runtime.modeOrDefault() == "command" || st.proc != nil
			st.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			st.lockOperation()
			defer st.unlockOperation()
			if err := e.doStop(st, n); err != nil {
				slog.Warn("engine stop during shutdown failed", "engine", n, "err", err)
				retry[i] = retryable
			}
		})
	}
	wg.Wait()
	var failed []string
	for i, n := range names {
		if retry[i] {
			failed = append(failed, n)
		}
	}
	return failed
}

func (e *Executor) runHealth(ctx context.Context, st *engineState, engine string, port int, gen int64) {
	h := st.plat.Runtime.Health
	interval := 5 * time.Second
	if h.IntervalS > 0 {
		interval = time.Duration(h.IntervalS) * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			ok := e.probe(ctx, h, port)
			st.mu.Lock()
			// Bail if stopped or if a newer start superseded this loop —
			// a stale loop must never write health for a later run.
			if !st.running || st.gen != gen {
				st.mu.Unlock()
				return
			}
			was := st.healthy
			st.healthy = ok
			if was != ok {
				st.revision++
			}
			st.mu.Unlock()
			switch {
			case was && !ok:
				e.reporter.report(serviceError{
					ID: unhealthyID(engine), Message: engine + " failed its health probe",
					Severity: "warning", Action: "none", EngineType: engine,
				})
				e.emitState(engine)
			case !was && ok:
				e.reporter.clear(unhealthyID(engine))
				e.emitState(engine)
			}
		}
	}
}

// waitReady polls the readiness probe until it passes or the manifest's
// allowance, counted from began, runs out. A credential refusal ends the wait
// at once: that answer does not change with time, so spending the remaining
// window on it only delays telling the user.
func (e *Executor) waitReady(ctx context.Context, p *Probe, port int, began time.Time) error {
	if p == nil {
		return nil
	}
	timeout := 20 * time.Second
	if p.TimeoutS > 0 {
		timeout = time.Duration(p.TimeoutS) * time.Second
	}
	deadline := began.Add(timeout)
	for {
		answer := e.probeIdentity(ctx, p, port)
		switch {
		case answer.outcome == probeIdentified:
			return nil
		case answer.blocked():
			return &readyBlockedError{port: port, status: answer.status}
		}
		if time.Now().After(deadline) {
			return &readyTimeoutError{timeout: timeout}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// probeOutcome is what an identity probe learned, not merely whether PAIR was
// satisfied. "Not this engine" splits in three, because a service that refuses
// PAIR for credentials is this engine configured in a way PAIR cannot work with,
// a service that answers another engine's identity question is somebody else's, and
// a port PAIR could not read proves nothing — and the three need different advice.
type probeOutcome uint8

const (
	// probeUnanswered covers the answers that say nothing about who is listening:
	// nothing listening, a status the manifest did not expect, a body that names no
	// engine either.
	probeUnanswered probeOutcome = iota
	// probeIdentified is the expected status and, where the manifest asks for
	// one, a body that matches.
	probeIdentified
	// probeKeyProtected is HTTP 401: the service wants an API key. MTPLX answers
	// every route but its dashboard bundle this way once one is configured.
	probeKeyProtected
	// probeRefusedAuth is HTTP 403: the service refuses requests that carry no
	// credentials at all.
	probeRefusedAuth
	// probeOtherService is a listener that answered and, by what it answered, said
	// it is not this engine: it replied to an identity question some other engine
	// declares as its own, or its body was too large for PAIR to have read at all.
	// Both mean somebody is listening who is not this engine, which is why they
	// share an outcome. Whether that somebody stands in the way of a second copy is
	// answered later, by portObservation, against the port a copy would need.
	probeOtherService

	// probePairFacade is HTTP 409 carrying PAIR's own `proxy-facade` error code:
	// NVIDIA PAIR's compatibility personality answering that it is not an inference
	// engine. The facade listens on every port it fronts, so it is the ordinary
	// thing a search finds on loopback, and it is not somebody to leave alone. It
	// is read as an empty port, which is why it is not filed with probeOtherService:
	// a rule that called any 409 "somebody else is here" would let a web app that
	// 409s /health block an install, and a rule that called it "this engine" would
	// send a model name to a process that only forwards it. The 409 is only read
	// this way because the request carries PAIR's probe marker; an unmarked request
	// would have been forwarded to whatever engine is behind the facade.
	probePairFacade
)

type probeResult struct {
	outcome probeOutcome
	status  int
}

// blocked says the port refused PAIR for credentials. Nothing is gained by
// waiting for that to change.
func (r probeResult) blocked() bool {
	return r.outcome == probeKeyProtected || r.outcome == probeRefusedAuth
}

// probe is the yes/no form of the identity probe, for the health loop, where a
// credential refusal simply means the engine is not answering PAIR.
func (e *Executor) probe(ctx context.Context, p *Probe, port int) bool {
	return e.probeIdentity(ctx, p, port).outcome == probeIdentified
}

func (e *Executor) probeIdentity(ctx context.Context, p *Probe, port int) probeResult {
	if p == nil {
		return probeResult{outcome: probeIdentified}
	}
	vars := map[string]string{"port": strconv.Itoa(port)}
	if p.HTTP != "" {
		u, err := resolvePlaceholders(p.HTTP, vars)
		if err != nil {
			return probeResult{}
		}
		pctx, cancel := context.WithTimeout(ctx, probeReadTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(pctx, http.MethodGet, u, nil)
		if err != nil {
			return probeResult{}
		}
		req.Header.Set(engineIdentityProbeHeader, "1")
		resp, err := e.client.Do(req)
		if err != nil {
			return probeResult{}
		}

		want := p.Status
		if want == 0 {
			want = 200
		}
		if resp.StatusCode != want {
			// readProbeBody drains and closes on every path here, so a refused
			// answer still returns its connection to the pool.
			body := readProbeBody(resp.Body)
			outcome := probeUnanswered
			switch resp.StatusCode {
			case http.StatusUnauthorized:
				outcome = probeKeyProtected
			case http.StatusForbidden:
				outcome = probeRefusedAuth
			case http.StatusConflict:
				// A 409 has to be read before it is filed, because two very
				// different things answer it: NVIDIA PAIR's own compatibility
				// facade, which is not an inference engine and has none behind it,
				// and a web app that 409s a path it does not serve, which is
				// somebody else's live service. Only the body tells them apart.
				if isPairFacadeAnswer(body) {
					outcome = probePairFacade
				}
			}
			return probeResult{outcome: outcome, status: resp.StatusCode}
		}
		// What happens to the status code now decides the rest. The body is read
		// for every probe, not only for one that asks for a key, because a status
		// code is not evidence about which engine answered: on one Mac's loopback,
		// vLLM answers /health with 200 and no body, llama.cpp with 200 and
		// {"status":"ok"}, and MTPLX with 200 and {"ok":true,...}. A probe satisfied
		// by any 200 reports all three as the engine it asked about, and PAIR then
		// sends the wrong router a model name and gets confident wrong answers.
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxProbeJSONBytes+1))
		httpcon.DrainAndClose(resp.Body)
		if len(bytes.TrimSpace(body)) == 0 {
			// Nothing arrived to identify with, and an empty answer is how one of
			// these engines really behaves: vLLM's /health is a bare 200. A probe
			// that asks no question of its own therefore still takes that as its
			// engine, because the alternative is reporting a working vLLM offline.
			// A probe that does ask for a key has nothing to compare, so it cannot
			// claim to have found the engine.
			return probeEmptyBodyResult(p)
		}
		if len(body) > maxProbeJSONBytes || readErr != nil {
			// A body that never finished arriving, or was larger than PAIR reads,
			// says nothing about who is listening, so it is never taken as proof of
			// this engine. It is also not how any of these engines answer a health
			// check, which is why the port is called somebody else's rather than
			// empty: a truncated read must not become a reason to launch a second
			// router onto a port that is already serving.
			return probeResult{outcome: probeOtherService}
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(body, &obj); err != nil {
			// A body that is not a JSON object answers no identity question. This
			// is how a web app with history-api fallback replies to every path
			// including /health, and believing such an answer is how a front-end
			// dev server came to be reported as a running inference engine.
			return probeResult{outcome: probeOtherService}
		}
		if p.JSONMatch == nil {
			if e.bodyNamesAnotherEngine(obj) {
				return probeResult{outcome: probeOtherService}
			}
			return probeResult{outcome: probeIdentified}
		}
		value, ok := resolveObjectPath(obj, p.JSONMatch.Field)
		if !ok {
			return probeResult{outcome: probeUnanswered}
		}
		if jsonIdentityMatches(value, p.JSONMatch.Value) {
			return probeResult{outcome: probeIdentified}
		}
		return probeResult{outcome: probeUnanswered}
	}
	if p.TCP != "" {
		addr, err := resolvePlaceholders(p.TCP, vars)
		if err != nil {
			return probeResult{}
		}
		pctx, cancel := context.WithTimeout(ctx, probeReadTimeout)
		defer cancel()
		conn, err := (&net.Dialer{}).DialContext(pctx, "tcp", addr)
		if err != nil {
			return probeResult{}
		}
		conn.Close()
		return probeResult{outcome: probeIdentified}
	}
	return probeResult{outcome: probeIdentified}
}

// proxyFacadeCode is the error code NVIDIA PAIR's compatibility facade gives a
// marked identity check, written by writeIngressError in nvpair-proxy/ingress.go.
// It is the one code only PAIR writes, which is what makes it usable as evidence:
// a status code alone cannot tell PAIR's own plumbing from a stranger.
const proxyFacadeCode = "proxy-facade"

// readProbeBody reads a bounded response body and closes it. The cap is the one
// every probe answer is read under, because a body too large for PAIR to have read
// is not an engine's health answer either way.
func readProbeBody(body io.ReadCloser) string {
	raw, err := io.ReadAll(io.LimitReader(body, maxProbeJSONBytes+1))
	httpcon.DrainAndClose(body)
	if err != nil || len(raw) > maxProbeJSONBytes {
		return ""
	}
	return string(raw)
}

// isPairFacadeAnswer says a body carries PAIR's own facade code. It is keyed on that
// code rather than on the 409 status alone because a status code is not evidence
// about who answered: a blanket "any 409 is an empty port" would let a web app that
// answers 409 for unknown paths pass as nobody being there, and PAIR would then
// launch a second engine onto the port it occupies.
func isPairFacadeAnswer(body string) bool {
	var answer struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		return false
	}
	return answer.Code == proxyFacadeCode
}

// probeEmptyBodyResult answers a response that carried no body to identify with.
// Where the manifest declares an identity key, an empty body cannot answer it.
// Where it declares none, the manifest is asserting that a bare success is its
// engine's behaviour, and for vLLM that assertion is true: its /health is a 200
// with no body. The empty case therefore keeps the manifest's answer instead of
// being lumped in with bodies that name somebody else.
func probeEmptyBodyResult(p *Probe) probeResult {
	if p.JSONMatch != nil {
		return probeResult{outcome: probeUnanswered}
	}
	return probeResult{outcome: probeIdentified}
}

// bodyNamesAnotherEngine asks whether the answer a port gave belongs to some other
// engine. It is asked only by a probe that declares no identity of its own, and it
// is answered from the identity keys every loaded manifest declares, so knowing
// that MTPLX reports "ok": true is enough on its own: no manifest has to list the
// routers it might be confused with, and a router nobody has heard of still gets
// caught as soon as its own manifest declares how it identifies itself.
//
// The asking probe never appears in this comparison as a claim against itself: the
// index is consulted only by a probe that declares no identity key, and a probe that
// declares one is answered by that key alone.
func (e *Executor) bodyNamesAnotherEngine(obj map[string]json.RawMessage) bool {
	for _, declared := range e.identityAnswers {
		value, ok := resolveObjectPath(obj, declared.field)
		if !ok {
			continue
		}
		if jsonIdentityMatches(value, declared.value) {
			return true
		}
	}
	return false
}

// jsonIdentityMatches compares a probe key with the value the manifest expects.
//
// A key holding a string is decoded first, which is how llama.cpp's router marker
// and every action result filter are written. Anything else is compared as the JSON
// text it holds, which is how a manifest can name a boolean: MTPLX's health answer
// identifies it with "ok": true, and a matcher limited to strings could not express
// that, leaving MTPLX with no way to be recognised as itself and every engine
// sharing /health indistinguishable from every other.
func jsonIdentityMatches(value json.RawMessage, want string) bool {
	var asString string
	if err := json.Unmarshal(value, &asString); err == nil {
		return asString == want
	}
	return string(value) == strings.TrimSpace(want)
}

func (e *Executor) reportStartFailed(engine string, err error) {
	e.reporter.report(serviceError{
		ID: startFailedID(engine), Message: err.Error(),
		Severity: "error", Action: "retry", EngineType: engine, Operation: "start",
	})
}

func (e *Executor) reportStartFailedUnlessShuttingDown(ctx context.Context, engine string, err error) {
	if ctx.Value(settingsApplyContextKey{}) != nil {
		return
	}
	// CommandContext can surface an exit status instead of context.Canceled on
	// Windows, so the canceled operation context is the authoritative signal.
	// A start the user stopped did not fail either.
	if ctx.Err() != nil && (e.shuttingDown.Load() || e.stopWaitingFor(engine)) {
		return
	}
	e.reportStartFailed(engine, err)
}

// requestStop cancels a start in flight, as StopAll does, so a Stop or Eject
// does not wait out a readiness window of minutes for an engine it is about to
// stop, and keeps any other start from beginning until the caller is done. The
// returned function ends the request; call it after the stop, once opMu is
// released or about to be. cancelled reports whether a start was in flight.
func (e *Executor) requestStop(st *engineState) (done func(), cancelled bool) {
	st.mu.Lock()
	st.stopsWaiting++
	cancel := st.startCancel
	st.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return func() {
		st.mu.Lock()
		st.stopsWaiting--
		st.mu.Unlock()
	}, cancel != nil
}

// stopWaiting reports whether a Stop or Eject is waiting for the engine.
func (e *Executor) stopWaiting(st *engineState) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.stopsWaiting > 0
}

func (e *Executor) stopWaitingFor(engine string) bool {
	st, err := e.state(engine)
	return err == nil && e.stopWaiting(st)
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

func fileExists(p string) bool {
	if p == "" {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}
