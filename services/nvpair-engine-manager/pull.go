// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// pull.go is the streaming model-pull path. It runs the same manifest-declared
// pull_model action as engine:action, but instead of only returning the final
// blob it tees the engine's progress to both consumers via emitPullProgress:
// the local engine:pull-progress notification (this node's UI) and the progress
// hub (so an ec streaming handler can relay live download progress to a remote
// initiator). engine:action with action "pull_model" is routed here for exactly
// this reason — a local pull streams progress just like a remote one.
//
// Ollama's /api/pull streams newline-delimited JSON status objects
// ({"status":...,"total":N,"completed":M}); each line maps to a progress event,
// coalesced so only changes in stage/percent are emitted (a single layer streams
// many byte-progress lines at the same rendered percent). llama.cpp instead
// acknowledges POST /models immediately and reports completion on /models/sse;
// its manifest opts into that named adapter. LM Studio's lms get output is
// streamed through lmspull.go, including its cancellation prompt.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"nvpair-shared/engines"
	"strconv"
	"strings"
	"time"
)

const (
	// pullModelAction is the manifest action name every engine uses for model pulls.
	pullModelAction = "pull_model"
	// pullProgressProtocolLlamaCPPModelsSSE names the pinned llama.cpp router
	// protocol: subscribe first, POST /models, then await a matching terminal SSE.
	pullProgressProtocolLlamaCPPModelsSSE = "llamacpp-models-sse"
)

var errPullProgressTimeout = errors.New("model download made no progress")

type pullProgressWatchdog struct {
	cancel      context.CancelCauseFunc
	timer       *time.Timer
	timeout     time.Duration
	completedBy map[string]int64
}

func newPullProgressWatchdog(parent context.Context, timeout time.Duration) (context.Context, *pullProgressWatchdog) {
	ctx, cancel := context.WithCancelCause(parent)
	timeoutErr := fmt.Errorf("%w for %s", errPullProgressTimeout, timeout)
	watchdog := &pullProgressWatchdog{
		cancel:      cancel,
		timeout:     timeout,
		completedBy: make(map[string]int64),
	}
	watchdog.timer = time.AfterFunc(timeout, func() {
		cancel(timeoutErr)
	})
	return ctx, watchdog
}

func (w *pullProgressWatchdog) stop() {
	w.timer.Stop()
	w.cancel(nil)
}

func (w *pullProgressWatchdog) recordProgress(key string, completed int64) {
	previous, seen := w.completedBy[key]
	if completed <= 0 || (seen && completed <= previous) {
		return
	}
	w.completedBy[key] = completed
	w.timer.Reset(w.timeout)
}

func (w *pullProgressWatchdog) resolveError(ctx context.Context, fallback error) error {
	cause := context.Cause(ctx)
	if errors.Is(cause, errPullProgressTimeout) {
		return cause
	}
	return fallback
}

// modelFromParams extracts the model an engine:action pull_model params object
// names, preferring Ollama's "name" body key then the generic {model}
// placeholder. That model keys the download — the claim a cancel finds, the
// queue, and the progress frames — while the params themselves still pass
// through to the action verbatim.
func modelFromParams(params json.RawMessage) string {
	if len(params) == 0 {
		return ""
	}
	var p struct {
		Name  string `json:"name"`
		Model string `json:"model"`
	}
	_ = json.Unmarshal(params, &p)
	if p.Name != "" {
		return p.Name
	}
	return p.Model
}

// PullModelStream runs the engine's pull_model action, publishing progress to
// the hub as it advances, and returns the action's final JSON result. When
// params is empty it defaults to {"name","model"} (covering Ollama's `name` body
// key and the {model} CLI placeholder), so a caller can pass just a model name.
//
// The model keys the download a cancel targets and the progress it reports,
// while params decide what the engine fetches, so params naming a different
// model are refused rather than tracked under a name the engine never sees.
func (e *Executor) PullModelStream(ctx context.Context, engine, model string, params json.RawMessage) (json.RawMessage, error) {
	if fromParams := modelFromParams(params); fromParams != "" {
		if model != "" && model != fromParams {
			return nil, fmt.Errorf("pull %q: params name a different model, %q", model, fromParams)
		}
		model = fromParams
	}
	return e.trackedPull(ctx, engine, model, func(ctx context.Context) (json.RawMessage, error) {
		return e.pullModelStream(ctx, engine, model, params)
	})
}

func (e *Executor) pullModelStream(ctx context.Context, engine, model string, params json.RawMessage) (json.RawMessage, error) {
	st, err := e.state(engine)
	if err != nil {
		return nil, err
	}
	act, ok := st.manifest.Actions[pullModelAction]
	if !ok {
		return nil, fmt.Errorf("engine %q has no action %q", engine, pullModelAction)
	}
	if len(params) == 0 || string(params) == "null" {
		params, _ = json.Marshal(map[string]string{"name": model, "model": model})
	}
	// Strata's install CLI fetches a model as a family and quant pair while the
	// fleet names one model by a single "family/quant" string, so the pair is
	// derived here for every pull path (local, remote, engine:action). A name
	// without both halves is refused rather than assigned a family: one
	// quantization belongs to several families, and a family chosen here would
	// not necessarily be the one a later `strata launch --model <quant>` picks,
	// so the person would end up with a model they did not ask for.
	if engine == engines.NameStrata {
		var pm map[string]any
		_ = json.Unmarshal(params, &pm)
		if pm["family"] == nil {
			family, quant, err := splitFamilyModel(model)
			if err != nil {
				return nil, err
			}
			params, _ = json.Marshal(map[string]string{"name": model, "model": quant, "family": family})
		}
	}

	if act.ModelResolution == modelResolutionLMSGet {
		actionCtx, cancel := context.WithTimeoutCause(ctx, e.actionTimeout, fmt.Errorf("the download did not finish within %s", e.actionTimeout))
		defer cancel()
		return e.pullLMSModel(actionCtx, st, engine, model)
	}

	// Hugging Face repository (vLLM): download with the engine's own `hf` tool and
	// report progress from the bytes landing in the cache. It needs no running
	// engine, so a model can be fetched before it is first served.
	if act.HFPull != nil {
		return e.pullHFModel(ctx, st, engine, model, act)
	}

	// Other CLI actions without a progress adapter emit a start
	// marker and return the final result via the existing runner.
	if len(act.Cmd) > 0 {
		actionCtx, cancel := context.WithTimeout(ctx, e.actionTimeout)
		defer cancel()
		st.mu.Lock()
		port := st.port
		st.mu.Unlock()
		e.emitPullProgress(ProgressEvent{Engine: engine, Model: model, Op: "pull", Stage: "pulling", Message: model})
		return e.runCmdAction(actionCtx, st, act, port, params)
	}

	st.mu.Lock()
	running := st.running
	port := st.port
	st.mu.Unlock()
	if !running {
		return nil, fmt.Errorf("engine %q is not running", engine)
	}
	if act.ProgressProtocol == pullProgressProtocolLlamaCPPModelsSSE {
		pullCtx, watchdog := newPullProgressWatchdog(ctx, e.pullProgressTimeout)
		defer watchdog.stop()
		return e.pullModelLlamaCPPSSE(pullCtx, engine, model, act, port, params, watchdog)
	}
	return e.pullModelNDJSON(ctx, st, engine, model, act, port, params)
}

// pullModelNDJSON runs an HTTP pull that streams newline-delimited JSON status
// (Ollama's /api/pull), removing the partial blobs a requested cancellation
// leaves behind.
func (e *Executor) pullModelNDJSON(
	ctx context.Context,
	st *engineState,
	engine, model string,
	act Action,
	port int,
	params json.RawMessage,
) (result json.RawMessage, resultErr error) {
	digests := make(map[string]bool)
	completed := false
	// Record the partial blobs on disk before a byte moves. Only the files this
	// pull goes on to create are unambiguously its own, so this snapshot is
	// what keeps a cancellation off another client's transfer and off a partial
	// an earlier attempt deliberately left resumable. A snapshot that could not
	// be taken stays nil, and cleanup then deletes nothing rather than guess.
	// The directory is resolved once, so the snapshot and the cleanup cannot
	// disagree about which cache they are looking at.
	var blobs string
	var before ollamaPartialsBefore
	if engine == "ollama" {
		blobs = ollamaBlobsDir(st)
		snapshot, snapshotErr := ollamaPartialSnapshot(blobs)
		if snapshotErr != nil {
			slog.Warn("could not snapshot partial downloads; cancelling this download will not remove its files",
				"engine", engine, "model", model, "err", snapshotErr)
		}
		before = snapshot
	}
	defer func() {
		if ctx.Err() != context.Canceled {
			return
		}
		if completed {
			result = json.RawMessage(`{"status":"success"}`)
			resultErr = nil
			return
		}
		// Only a cancellation someone asked for may delete partial blobs. The
		// same context also dies when PAIR quits mid-download and when a remote
		// initiator's connection drops, and a resumable transfer must survive
		// both rather than restart from zero on the next attempt.
		if engine == "ollama" && cancelRequested(ctx) {
			// Cleanup outlives the cancellation that triggered it, so it runs
			// on a context that keeps this one's values without its deadline.
			cleanupCtx := context.WithoutCancel(ctx)
			if err := cleanupOllamaAfterCancel(cleanupCtx, blobs, digests, before); err != nil {
				// The download did stop, which is what was asked for. Leftover
				// blobs are Ollama's to resume, so reporting a failed cancel
				// here would deny the one outcome that did happen and leave
				// the row on "Canceling" over a transfer that is gone.
				slog.Warn("partial-blob cleanup failed after cancellation",
					"engine", engine, "model", model, "err", err)
			}
		}
		resultErr = pullStopped(ctx, model)
	}()
	pullCtx, watchdog := newPullProgressWatchdog(ctx, e.pullProgressTimeout)
	defer watchdog.stop()
	path, err := resolvePlaceholders(act.HTTP.Path, map[string]string{"port": strconv.Itoa(port)})
	if err != nil {
		return nil, err
	}
	url := fmt.Sprintf("http://127.0.0.1:%d%s", port, path)
	req, err := http.NewRequestWithContext(pullCtx, strings.ToUpper(act.HTTP.Method), url, bytes.NewReader(params))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("pull %q: %w", model, watchdog.resolveError(pullCtx, err))
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return nil, fmt.Errorf("pull %q: engine returned HTTP %d: %s", model, resp.StatusCode, strings.TrimSpace(string(data)))
	}

	// Coalesce redundant frames: a chatty engine streams many byte-progress
	// lines per layer, most of which map to the same (stage, percent) pair. We
	// keep the newest raw line for the terminal result but only notify/publish
	// when the rendered stage or percent actually changes, bounding the event
	// volume a subscriber (local UI or remote relay) has to absorb. lastPct=-1
	// is a sentinel pullProgressFromLine never yields, so the first frame emits.
	last := json.RawMessage("null")
	lastStage, lastPct := "", -1
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20) // status lines are small; cap generously
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || !json.Valid(line) {
			continue
		}
		// Ollama can report a failed pull in an error record after sending HTTP
		// 200. Detect it before publishing progress or returning it as success
		// so callers use their existing terminal error paths.
		var frame struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(line, &frame); err == nil && frame.Error != "" {
			return nil, fmt.Errorf("pull %q: %s", model, frame.Error)
		}
		last = append(json.RawMessage(nil), line...)
		progress := decodeOllamaPullLine(line)
		watchdog.recordProgress(progress.progressKey(), progress.Completed)
		if progress.Status == "success" {
			// Ollama's last record: the model is installed. Waiting for the
			// stream to close would only hold back the outcome, whose terminal
			// frame is trackedPull's to send.
			completed = true
			break
		}
		if progress.Digest != "" {
			digests[progress.Digest] = true
		}
		ev := progress.event(engine, model)
		if ev.Stage == lastStage && ev.Percent == lastPct {
			continue
		}
		lastStage, lastPct = ev.Stage, ev.Percent
		e.emitPullProgress(ev)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("pull %q: %w", model, watchdog.resolveError(pullCtx, err))
	}
	// Ollama ends every pull with a success or an error record. A stream that
	// closed without either was cut off — the daemon exited or dropped the
	// connection — and the model is not installed.
	if !completed {
		return nil, fmt.Errorf("pull %q: the engine ended the download without reporting it complete", model)
	}
	return last, nil
}

// pullModelLlamaCPPSSE runs llama.cpp's asynchronous router download protocol.
// The SSE response must be open before POST /models because terminal events are
// one-shot broadcasts; subscribing afterward can miss a fast completion.
func (e *Executor) pullModelLlamaCPPSSE(ctx context.Context, engine, model string, act Action, port int, params json.RawMessage, watchdog *pullProgressWatchdog) (result json.RawMessage, pullErr error) {
	if strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("pull model is required for %s", pullProgressProtocolLlamaCPPModelsSSE)
	}
	var requested struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(params, &requested); err != nil {
		return nil, fmt.Errorf("pull %q: decode model params: %w", model, err)
	}
	if requested.Model != model {
		return nil, fmt.Errorf("pull %q: params.model must match the requested model", model)
	}
	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	sseReq, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/models/sse", nil)
	if err != nil {
		return nil, err
	}
	sseReq.Header.Set("Accept", "text/event-stream")
	sseResp, err := e.client.Do(sseReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, pullStopped(ctx, model)
		}
		return nil, fmt.Errorf("pull %q: subscribe to model progress: %w", model, err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode < 200 || sseResp.StatusCode >= 300 {
		data, _ := io.ReadAll(io.LimitReader(sseResp.Body, 64*1024))
		return nil, fmt.Errorf("pull %q: progress stream returned HTTP %d: %s", model, sseResp.StatusCode, strings.TrimSpace(string(data)))
	}

	path, err := resolvePlaceholders(act.HTTP.Path, map[string]string{"port": strconv.Itoa(port)})
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, pullStopped(ctx, model)
	}
	// Cancelling POST /models does not cancel the router's download child. Keep
	// the bounded handshake alive so cancellation cannot discard its acceptance.
	startCtx, cancelStart := context.WithTimeout(context.WithoutCancel(ctx), e.pullStartTimeout)
	defer cancelStart()
	startReq, err := http.NewRequestWithContext(startCtx, strings.ToUpper(act.HTTP.Method), baseURL+path, bytes.NewReader(params))
	if err != nil {
		return nil, err
	}
	startReq.Header.Set("Content-Type", "application/json")
	startResp, err := e.client.Do(startReq)
	if err != nil {
		return nil, llamaCPPUnconfirmedStartError(ctx, model, err)
	}
	startData, readErr := io.ReadAll(io.LimitReader(startResp.Body, 64*1024))
	startResp.Body.Close()
	cancelStart()
	if readErr != nil {
		return nil, llamaCPPUnconfirmedStartError(ctx, model, readErr)
	}
	if startResp.StatusCode < 200 || startResp.StatusCode >= 300 {
		return nil, fmt.Errorf("pull %q: engine returned HTTP %d: %s", model, startResp.StatusCode, strings.TrimSpace(string(startData)))
	}
	var started struct {
		Success *bool `json:"success"`
	}
	if err := json.Unmarshal(startData, &started); err != nil {
		return nil, llamaCPPUnconfirmedStartError(ctx, model, err)
	}
	if started.Success == nil {
		return nil, llamaCPPUnconfirmedStartError(ctx, model, errors.New("start response has no success flag"))
	}
	if !*started.Success {
		return nil, fmt.Errorf("pull %q: engine did not accept the download", model)
	}
	terminal := false
	defer func() {
		if terminal {
			return
		}
		if ctx.Err() != nil {
			pullErr = pullStopped(ctx, model)
		}
		// Partial files are left for llama.cpp itself to resume or replace.
		cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), e.pullCleanupTimeout)
		defer cancelCleanup()
		if err := e.stopLlamaCPPDownload(cleanupCtx, baseURL, model); err != nil {
			// The download may still be running, so even a cancel someone
			// asked for has not done what it was asked to.
			pullErr = errors.Join(pullErr, stopUnconfirmed(fmt.Errorf("pull %q: could not confirm download stopped: %w", model, err)))
		}
	}()
	if ctx.Err() != nil {
		return nil, pullStopped(ctx, model)
	}

	lastPct := -1
	sc := bufio.NewScanner(sseResp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		var event llamaCPPModelsEvent
		if err := json.Unmarshal(bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:"))), &event); err != nil || event.Model != model {
			continue
		}
		switch event.Event {
		case "download_progress":
			event.recordProgress(watchdog)
			pct := event.percent()
			if pct != lastPct {
				lastPct = pct
				e.emitPullProgress(ProgressEvent{Engine: engine, Model: model, Op: "pull", Stage: "downloading", Percent: pct, Message: model})
			}
		case "download_finished":
			terminal = true
			return json.RawMessage(startData), nil
		case "download_failed":
			terminal = true
			return nil, fmt.Errorf("pull %q: llama.cpp reported download failure", model)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("pull %q: progress stream: %w", model, watchdog.resolveError(ctx, err))
	}
	return nil, fmt.Errorf("pull %q: progress stream ended before completion", model)
}

// pullStopped is the error for a pull its context stopped. A plain
// cancellation comes back bare, the way every engine returns one, so that
// trackedPull can tell a cancel someone asked for from a context that died on
// its own. So does shutdown's once someone has asked to cancel as well: the
// download stopped, as they asked. Any other cause, such as the progress
// watchdog's or shutdown's alone, is a failure.
func pullStopped(ctx context.Context, model string) error {
	cause := context.Cause(ctx)
	if cause == context.Canceled || (cause == errShuttingDown && cancelRequested(ctx)) {
		return context.Canceled
	}
	return fmt.Errorf("pull %q: %w", model, cause)
}

// A lost acknowledgement gives us no ownership of a router download: another
// caller may already be downloading this ID. Preserve the cause without blindly
// unloading somebody else's model, and without reporting the download stopped.
func llamaCPPUnconfirmedStartError(ctx context.Context, model string, err error) error {
	return stopUnconfirmed(fmt.Errorf("pull %q: download acceptance and cancellation could not be confirmed: %w", model, errors.Join(context.Cause(ctx), err)))
}

// stopLlamaCPPDownload uses the same router as the start request. Inventory is
// checked first because a missed terminal SSE may mean the model is now loaded;
// unload would then interrupt inference rather than stop an active download.
func (e *Executor) stopLlamaCPPDownload(ctx context.Context, baseURL, model string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/models", nil)
	if err != nil {
		return err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("check download inventory: %w", err)
	}
	var inventory struct {
		Data *[]struct {
			ID     string `json:"id"`
			Status struct {
				Value string `json:"value"`
			} `json:"status"`
		} `json:"data"`
	}
	decodeErr := json.NewDecoder(io.LimitReader(resp.Body, 8*1024*1024)).Decode(&inventory)
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("check download inventory: HTTP %d", resp.StatusCode)
	}
	if decodeErr != nil {
		return fmt.Errorf("decode download inventory: %w", decodeErr)
	}
	if inventory.Data == nil {
		return errors.New("download inventory has no data array")
	}
	for _, entry := range *inventory.Data {
		if entry.ID != model {
			continue
		}
		if entry.Status.Value == "" {
			return errors.New("download inventory has no model status")
		}
		if entry.Status.Value != "downloading" {
			return nil
		}
		params, err := json.Marshal(map[string]string{"model": model})
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/models/unload", bytes.NewReader(params))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := e.client.Do(req)
		if err != nil {
			return fmt.Errorf("stop download: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("stop download: HTTP %d", resp.StatusCode)
		}
		var stopped struct {
			Success bool `json:"success"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&stopped); err != nil {
			return fmt.Errorf("decode download stop response: %w", err)
		}
		if !stopped.Success {
			return errors.New("engine did not confirm download stopped")
		}
		return nil
	}
	return nil
}

type llamaCPPModelsEvent struct {
	Model string `json:"model"`
	Event string `json:"event"`
	Data  struct {
		Progress map[string]struct {
			Done  int64 `json:"done"`
			Total int64 `json:"total"`
		} `json:"progress"`
	} `json:"data"`
}

func (e llamaCPPModelsEvent) recordProgress(watchdog *pullProgressWatchdog) {
	for file, progress := range e.Data.Progress {
		watchdog.recordProgress(file, progress.Done)
	}
}

func (e llamaCPPModelsEvent) percent() int {
	var done, total int64
	for _, file := range e.Data.Progress {
		if file.Total <= 0 {
			continue
		}
		total += file.Total
		if file.Done > 0 {
			done += min(file.Done, file.Total)
		}
	}
	if total == 0 {
		return 0
	}
	return int(done * 100 / total)
}

// engineDisplayName returns the manifest display name for user-facing copy.
func (e *Executor) engineDisplayName(engine string) string {
	st, err := e.state(engine)
	if err == nil && strings.TrimSpace(st.manifest.DisplayName) != "" {
		return st.manifest.DisplayName
	}
	return engine
}

// reportPullFailed records a pull failure for the errors pipeline and returns
// the user-facing message for progress frames and JSON-RPC errors.
func (e *Executor) reportPullFailed(engine, model string, err error) string {
	msg := formatEnginePullError(e.engineDisplayName(engine), err)
	e.reporter.report(serviceError{
		ID: pullFailedID(engine, model), Message: msg,
		Severity: "error", Action: "retry", EngineType: engine, Operation: "pull", ModelName: model,
	})
	return msg
}

type ollamaPullLine struct {
	Status    string `json:"status"`
	Digest    string `json:"digest"`
	Total     int64  `json:"total"`
	Completed int64  `json:"completed"`
}

func decodeOllamaPullLine(line []byte) ollamaPullLine {
	var progress ollamaPullLine
	_ = json.Unmarshal(line, &progress)
	return progress
}

func (p ollamaPullLine) progressKey() string {
	if p.Digest != "" {
		return p.Digest
	}
	return p.Status
}

func (p ollamaPullLine) event(engine, model string) ProgressEvent {
	pct := 0
	if p.Total > 0 {
		pct = int(p.Completed * 100 / p.Total)
	}
	return ProgressEvent{Engine: engine, Model: model, Op: "pull", Stage: p.Status, Percent: pct, Message: p.Status}
}

// pullProgressFromLine maps an Ollama /api/pull status line into a ProgressEvent,
// computing a percentage when the line carries total/completed byte counts.
func pullProgressFromLine(engine, model string, line []byte) ProgressEvent {
	return decodeOllamaPullLine(line).event(engine, model)
}
