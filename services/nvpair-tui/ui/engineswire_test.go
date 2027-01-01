// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"regexp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/engines"
	"nvpair-tui/rpc"
)

// wireOf builds a model operation's envelope, failing the test if the engine
// or operation is not known.
func wireOf(t *testing.T, engine, op, model string) map[string]any {
	t.Helper()
	envelope, err := modelActionWire(engine, op, model)
	require.NoError(t, err, "%s %s", engine, op)
	return envelope
}

// actionOf unwraps an engine:action envelope for assertions.
func actionOf(t *testing.T, envelope map[string]any) (string, map[string]any) {
	t.Helper()
	action, _ := envelope["action"].(string)
	params, ok := envelope["params"].(map[string]any)
	require.True(t, ok, "params must be map[string]any")
	return action, params
}

// TestPullSendsBothKeys guards the LM Studio fix: a pull must carry the model
// under BOTH "name" (Ollama's /api/pull body key) and "model" (LM Studio's
// `lms get {model}` CLI placeholder). Sending only "name" silently ran
// `lms get "" --yes`, so the download never reached LM Studio.
func TestPull_SendsBothKeys(t *testing.T) {
	test := func(name, engine string) {
		t.Run(name, func(t *testing.T) {
			envelope := wireOf(t, engine, "pull", "owner/model")
			require.Equal(t, engine, envelope["engine"])
			action, params := actionOf(t, envelope)
			require.Equal(t, "pull_model", action)
			assert.Equal(t, "owner/model", params["name"], "pull must set name")
			assert.Equal(t, "owner/model", params["model"], "pull must set model")
		})
	}
	test("Ollama", engines.NameOllama)
	test("LM Studio", engines.NameLMStudio)
}

// TestOllamaLoadUsesRunModel guards the contract the two engines do NOT share.
// Ollama has no load action — warming a model is run_model with streaming off —
// so sending load_model errors, and the failure is quiet enough to look like the
// model simply not loading.
func TestOllamaLoad_UsesRunModel(t *testing.T) {
	envelope := wireOf(t, engines.NameOllama, "load", "llama3.2")
	action, params := actionOf(t, envelope)

	assert.Equal(t, "run_model", action)
	assert.Equal(t, "llama3.2", params["model"])
	assert.Equal(t, false, params["stream"], "a streaming load never completes here")

	// LM Studio does declare a real load action.
	lmEnvelope := wireOf(t, engines.NameLMStudio, "load", "owner/model")
	lmAction, _ := actionOf(t, lmEnvelope)
	assert.Equal(t, "load_model", lmAction)
}

// TestOllamaUnloadSendsKeepAlive guards the other asymmetry: Ollama only frees a
// model when keep_alive is 0. Without it the request succeeds and the model
// stays resident, so eject appears to do nothing.
func TestOllamaUnload_SendsKeepAlive(t *testing.T) {
	envelope := wireOf(t, engines.NameOllama, "unload", "llama3.2")
	action, params := actionOf(t, envelope)

	assert.Equal(t, "unload_model", action)
	assert.Equal(t, 0, params["keep_alive"], "without keep_alive the model is not evicted")

	// LM Studio's unload takes no keep_alive.
	lmEnvelope := wireOf(t, engines.NameLMStudio, "unload", "owner/model")
	_, lmParams := actionOf(t, lmEnvelope)
	assert.Nil(t, lmParams["keep_alive"], "LM Studio's unload takes no keep_alive")
}

// TestPullDeadlineReportsDetachedNotSilence guards the acknowledgement for a
// long download. A multi-gigabyte pull outlasts the reply deadline while the
// engine keeps working, so a failure would be wrong — but the previous silence
// was too, leaving the operator unable to tell a started download from a
// keystroke that missed.
func TestPullDeadline_ReportsDetachedNotSilence(t *testing.T) {
	op := classifyOpResult("download big-model", "ollama", "pull", context.DeadlineExceeded)
	require.NoError(t, op.err, "a still-running download must not be reported as failed")
	assert.True(t, op.detached, "a still-running download must not be reported as complete")
}

// A pull's reply is the engine manager's result on this machine, and from a peer
// it arrives wrapped beside the operation's id. A check that read only one
// shape called the other's cancelled download complete.
func TestPullWasCancelled_ReadsBothReplyShapes(t *testing.T) {
	test := func(name, result string, want bool) {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, want, pullWasCancelled(&rpc.Message{Result: json.RawMessage(result)}))
		})
	}
	test("this machine's cancelled download", `{"status":"cancelled"}`, true)
	test("a peer's cancelled download", `{"opId":"op-1","result":{"status":"cancelled"}}`, true)
	test("this machine's completed download", `{"status":"success"}`, false)
	test("a peer's completed download", `{"opId":"op-1","result":{"status":"success"}}`, false)
	test("an engine's reply that is not an object", `"downloaded"`, false)
	test("a peer relaying such a reply", `{"opId":"op-1","result":"downloaded"}`, false)
	t.Run("no reply", func(t *testing.T) {
		assert.False(t, pullWasCancelled(nil))
	})
}

// A download is sent with the opId the screen names it by, which the engine
// manager puts on the download's frames. It goes at the top of the request in
// both shapes: the params of this machine's engine:action are the engine's
// own request, and an opId there would be passed on to the engine. The reply
// carries the opId back to the screen.
func TestPullRequest_CarriesTheOpIDBesideTheEnginesParams(t *testing.T) {
	test := func(name, node, wantMethod string, wantParams map[string]any) {
		t.Run(name, func(t *testing.T) {
			client, calls := removalBroker(t, "")

			reply := pullCmd(client, node, engines.NameOllama, "llama3.2", 7, "tui-0123456789abcdef-7")()

			var sent removalCall
			select {
			case sent = <-calls:
			case <-time.After(2 * time.Second):
				require.FailNow(t, "the broker received no request")
			}
			assert.Equal(t, wantMethod, sent.method)
			var params map[string]any
			require.NoError(t, json.Unmarshal(sent.params, &params), "decode %s params", sent.method)
			assert.Equal(t, wantParams, params)
			assert.Equal(t, pullDoneMsg{engine: engines.NameOllama, model: "llama3.2", attempt: 7, opID: "tui-0123456789abcdef-7"}, reply)
		})
	}
	test("this machine", "", "engine:action", map[string]any{
		"engine": "ollama", "action": "pull_model", "opId": "tui-0123456789abcdef-7",
		"params": map[string]any{"name": "llama3.2", "model": "llama3.2"},
	})
	test("a peer", "peer", "engine:remote-pull-model", map[string]any{
		"node": "peer", "engine": "ollama", "model": "llama3.2", "opId": "tui-0123456789abcdef-7",
	})
}

// A cancel stops every request running as the download, not only the one this
// screen sent, so it names the download by engine and model alone. The opId
// is the screen's own name for the download, and only its reply carries it.
func TestCancelPullRequest_NamesTheDownloadByEngineAndModel(t *testing.T) {
	test := func(name, node, wantMethod string, wantParams map[string]string) {
		t.Run(name, func(t *testing.T) {
			client, calls := removalBroker(t, "")

			reply := cancelPullCmd(client, node, engines.NameOllama, "llama3.2", 7, "tui-0123456789abcdef-7")()

			method, params := receivedCall(t, calls)
			assert.Equal(t, wantMethod, method)
			assert.Equal(t, wantParams, params)
			assert.Equal(t, cancelPullMsg{engine: engines.NameOllama, model: "llama3.2", attempt: 7, opID: "tui-0123456789abcdef-7"}, reply)
		})
	}
	test("this machine", "", "engine:cancel-pull", map[string]string{"engine": "ollama", "model": "llama3.2"})
	test("a peer", "peer", "engine:remote-cancel-pull", map[string]string{"node": "peer", "engine": "ollama", "model": "llama3.2"})
}

// The engine manager refuses a pull whose opId is not 1 to 128 characters of
// [A-Za-z0-9._:-], so every opId a screen hands out must be one it accepts,
// whatever the attempt, and no two attempts may share one.
func TestDownloadOpID_IsOneTheEngineManagerAccepts(t *testing.T) {
	accepted := regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	for _, attempt := range []int{1, 41, math.MaxInt} {
		assert.Regexp(t, accepted, downloadOpID(attempt), "attempt %d", attempt)
	}
	assert.Regexp(t, `^tui-[0-9a-f]{16}-41$`, downloadOpID(41), "the opId is the process's prefix and the attempt")
	assert.NotEqual(t, downloadOpID(41), downloadOpID(42))
}

// TestDeadlineLeniencyTracksOperationLength checks which operations are excused
// for a slow reply.
//
// The set is not "downloads": it is every operation whose duration is set by how
// much data moves or how slow an engine is to become ready. Ollama's load is
// run_model with streaming off, which does not answer until the model is
// resident, so a large model on cold storage exceeds the deadline routinely —
// and reporting "load failed" at the moment the model finishes loading is worse
// than saying nothing. Quick operations get no such excuse, because a deadline
// there is a real fault.
func TestDeadlineLeniency_TracksOperationLength(t *testing.T) {
	// Start and restart wait on the engine's readiness probe, which the
	// manifests allow up to thirty minutes, so a deadline on either is a slow
	// reply rather than a failed start.
	longRunning := func(name, op string) {
		t.Run(name, func(t *testing.T) {
			result := classifyOpResult("x", "ollama", op, context.DeadlineExceeded)
			assert.True(t, result.detached, "a timed-out long operation must be reported as still running")
			require.NoError(t, result.err, "operation is still running")
		})
	}
	longRunning("pull remains running", "pull")
	longRunning("load remains running", "load")
	longRunning("install remains running", "install")
	longRunning("update remains running", "update")
	longRunning("uninstall remains running", "uninstall")
	longRunning("start remains running", "start")
	longRunning("restart remains running", "restart")

	quick := func(name, op string) {
		t.Run(name, func(t *testing.T) {
			result := classifyOpResult("x", "ollama", op, context.DeadlineExceeded)
			assert.False(t, result.detached, "a quick operation that times out has really failed")
			assert.Error(t, result.err, "a timeout must not be reported as success")
		})
	}
	quick("unload times out", "unload")
	quick("delete times out", "delete")
	quick("stop times out", "stop")

	// A real error is still an error, however long the operation usually takes.
	result := classifyOpResult("x", "ollama", "pull", errors.New("no such model"))
	assert.False(t, result.detached, "a genuine pull error must not be detached")
	assert.Error(t, result.err, "a genuine pull error must be reported")
}

// TestDeleteSendsBothKeys checks delete works on either engine, since Ollama
// keys it as "name" and LM Studio as "model".
func TestDelete_SendsBothKeys(t *testing.T) {
	test := func(name, engine string) {
		t.Run(name, func(t *testing.T) {
			envelope := wireOf(t, engine, "delete", "victim")
			action, params := actionOf(t, envelope)
			assert.Equal(t, "delete_model", action)
			assert.Equal(t, "victim", params["name"], "delete must set name")
			assert.Equal(t, "victim", params["model"], "delete must set model")
		})
	}
	test("Ollama", engines.NameOllama)
	test("LM Studio", engines.NameLMStudio)
}

// TestLlamaCPPSendsTheModelAlone checks every llama.cpp model operation carries
// the model under "model" and nothing else, as the engine manager's own wire
// for it does. Its delete sends the params as a query string, so an extra
// "name" would reach the engine as a parameter it does not take.
func TestLlamaCPP_SendsTheModelAlone(t *testing.T) {
	test := func(name, op, action string) {
		t.Run(name, func(t *testing.T) {
			envelope := wireOf(t, engines.NameLlamaCPP, op, "ggml-org/gemma-3-1b-it-GGUF:Q4_K_M")
			got, params := actionOf(t, envelope)
			assert.Equal(t, action, got)
			assert.Equal(t, map[string]any{"model": "ggml-org/gemma-3-1b-it-GGUF:Q4_K_M"}, params, "params must contain only the model")
		})
	}
	test("load", "load", "load_model")
	test("unload", "unload", "unload_model")
	test("delete", "delete", "delete_model")
	test("pull", "pull", "pull_model")
}

// TestDownloadPromptUsesTheEnginesSpelling is the regression guard for an
// Ollama example offered for every engine. "llama3.2" is not a name LM Studio
// or llama.cpp can download, and llama.cpp's needs a quantization after a colon.
func TestDownloadPrompt_UsesTheEnginesSpelling(t *testing.T) {
	for _, e := range engines.All() {
		assert.Contains(t, downloadExamples, e.Name, "every engine needs a download example")
	}
	assert.Contains(t, downloadPrompt(engines.NameLlamaCPP, "llama.cpp"), ":Q4_K_M", "llama.cpp prompt must show the quantization suffix")
	assert.Equal(t, "model name for No Such Engine", downloadPrompt("nosuchengine", "No Such Engine"))
}

// TestEveryEngine_HasAnAnswerForEveryModelOperation is what makes adding an
// engine a matter of adding its entry: for every engine and every operation the
// interface can issue, either the wire builds, or PAIR says in its own words
// that this engine does not do that. The generic "unknown model operation" is
// not an acceptable answer, because it reads as a fault in PAIR and sends a
// person looking for a bug that is not there.
func TestEveryEngine_HasAnAnswerForEveryModelOperation(t *testing.T) {
	for _, e := range engines.All() {
		for op := range modelActions {
			_, err := modelActionWire(e.Name, op, "m")
			if err == nil {
				continue
			}
			why, cannot := noModelOp[e.Name][op]
			require.Truef(t, cannot, "%s/%s refused without saying why: %v", e.Name, op, err)
			assert.NotEmptyf(t, why, "%s/%s says nothing", e.Name, op)
		}
	}
	_, err := modelActionWire("nosuchengine", "load", "m")
	assert.Error(t, err, "an engine with no wire must not be given one")
}

// TestModelActionWire_StrataHasNoManagedDelete covers the engine whose model
// files live wherever the person told Strata to keep them. Deleting one is not
// PAIR's call, so the key must explain where the files are rather than send an
// action the engine does not declare or claim the operation worked.
func TestModelActionWire_StrataHasNoManagedDelete(t *testing.T) {
	_, err := modelActionWire(engines.NameStrata, "delete", "inkling-2-mini-gsq-rco-iq3_s")

	require.Error(t, err, "deleting a Strata model is not offered")
	assert.Contains(t, err.Error(), "model library", "the refusal says where Strata keeps models")
	assert.NotContains(t, err.Error(), "unknown model operation",
		"a refusal that blames PAIR's own key sends a person looking for a bug")

	for _, op := range []string{"load", "unload", "pull"} {
		_, err := modelActionWire(engines.NameStrata, op, "inkling-2-mini/GSQ-RCO-IQ3_S")
		assert.NoErrorf(t, err, "strata/%s is offered", op)
	}
}

// TestLongRunningOpsAreRealOperations keeps the leniency set honest: every
// entry must be an operation the interface can actually issue, or the set
// documents behaviour nothing exercises.
func TestLongRunningOps_AreRealOperations(t *testing.T) {
	for op := range longRunningOps {
		_, isLifecycle := engineOps[op]
		_, isModel := modelActions[op]
		assert.True(t, isLifecycle || isModel, "%q must be a lifecycle or model operation", op)
	}
}

// TestModelActionsCarryRemoteEquivalents checks every model operation has a
// remote method, since all four are offered on a peer's node.
func TestModelActions_DeclareRemoteEquivalentMethods(t *testing.T) {
	for name, act := range modelActions {
		assert.NotEmpty(t, act.op, "%s: no operation name", name)
		assert.NotEmpty(t, act.remote, "%s: model operations are offered on remote nodes", name)
		assert.NotEmpty(t, act.what, "%s: no operator-facing verb", name)
	}
}

// TestLifecycleRemoteCoverageMatchesManager pins which lifecycle operations have
// a remote counterpart. The engine manager has remote install, start, and stop
// but no remote restart, uninstall, or port change — those need process
// ownership on the target host — so those three must be marked local-only or the
// UI would offer an operation that always fails.
func TestLifecycleRemoteCoverage_MatchesManager(t *testing.T) {
	for name, op := range engineOps {
		_, hasRemote := remoteEngineMethods[op.method]
		assert.Equal(t, !op.localOnly, hasRemote, "%s: remote coverage must match the manager", name)
	}

	for _, name := range []string{"restart", "uninstall"} {
		assert.True(t, engineOps[name].localOnly, "%s must be local-only: the manager exposes no remote variant", name)
	}
	for _, name := range []string{"install", "start", "stop"} {
		assert.False(t, engineOps[name].localOnly, "%s has a remote variant and should not be local-only", name)
	}
}

// A vLLM Load that a Stop or Eject ended replies with stopped set. That is what
// the user asked for, so it must not read as a failure, nor as a model loaded.
func TestModelOpResult_ReportsAStoppedLoadAsStopped(t *testing.T) {
	test := func(name, op, result string, want engineOpMsg) {
		t.Run(name, func(t *testing.T) {
			msg := classifyModelOpResult("load org/m", "vllm", op, &rpc.Message{Result: json.RawMessage(result)}, nil)
			assert.Equal(t, want, msg)
		})
	}
	test("a stopped Load", "load", `{"model":"org/m","restarted":false,"stopped":true}`,
		engineOpMsg{what: "load org/m", engine: "vllm", stopped: true})
	test("a Load that finished", "load", `{"model":"org/m","restarted":true}`,
		engineOpMsg{what: "load org/m", engine: "vllm"})
	test("another engine's Load result", "load", `{"ok":true}`,
		engineOpMsg{what: "load org/m", engine: "vllm"})
	test("only a Load can be stopped", "delete", `{"stopped":true}`,
		engineOpMsg{what: "load org/m", engine: "vllm"})

	d := localDetail()
	d.update(engineOpMsg{what: "load org/m", engine: "vllm", stopped: true})
	assert.Contains(t, d.status.render(), "was stopped before it finished")
	assert.NotContains(t, d.status.render(), "failed")
}
