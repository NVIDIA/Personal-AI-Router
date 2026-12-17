// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Cross-process tests for the identity and recovery guarantees the
// workload store + workload-manager must uphold:
//
//   - Cross-engine identity: Ollama and LM Studio each begin their request
//     counter at 1, so two concurrent cross-engine jobs both mint workload id
//     "1". They must remain DISTINCT records all the way to the client stream
//     ((origin,engine,runId,id) key), not collapse into one.
//
//   - Rehydration on restart: when the supervised workload-manager crashes and
//     the supervisor respawns it, the broker replays its still-active local
//     workloads so the fresh manager can keep re-asserting them to peers. Kill
//     the manager mid-flight and assert a discovered peer hears the active
//     workload again from the restarted process.
//
//   - Proxy crash: a replacement proxy cannot finish its predecessor's jobs.
//
// These drive the real binaries TestMain builds. Manager rehydration uses
// mDNS to advertise a stub peer, so it runs outside the network sandbox.
package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/jsonrpc"
)

// TestWorkloadCrossEngineIdentityDistinct fires exactly one inference through
// each supervised proxy — the first request each serves, so both mint workload
// id "1". They differ only by engine (ollama vs lmstudio) and the proxy's
// per-process runId, which must keep them as two separate records on the
// broker's workloads:* stream. Before the identity fix the (origin,id) store
// key collapsed them into one.
func TestWorkloadIdentity_DistinguishesEnginesAcrossProcesses(t *testing.T) {
	if portBusy(11435) || portBusy(1234) {
		t.Skip("ollama-proxy (11435) or lmstudio-proxy (1234) default port already in use; skipping")
	}

	// Fake engines: 200 on any request so each inference completes promptly.
	fakeEngine := func(body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, copyErr := io.Copy(io.Discard, r.Body)
			assert.NoError(t, copyErr)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, writeErr := w.Write([]byte(body))
			assert.NoError(t, writeErr)
		}))
	}
	ollama := fakeEngine(`{"done":true}`)
	defer ollama.Close()
	lmstudio := fakeEngine(`{"choices":[]}`)
	defer lmstudio.Close()
	ollamaPort := portOfURL(t, ollama.URL)
	lmstudioPort := portOfURL(t, lmstudio.URL)

	stdin, msgs, _, cleanup := startBrokerWith(t,
		"--proxy-path", proxyBin, "--proxy-engines", "ollama,lmstudio",
		"--workload-manager-path", workloadMgrBin,
	)
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "app:ready", 10*time.Second)
	t.Log("broker ready")

	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","id":1,"method":"workloads:subscribe"}`)
	ack := waitForResponse(t, msgs, 5*time.Second)
	var sr subscriptionResult
	require.NoError(t, json.Unmarshal(ack.Result, &sr), "workloads:subscribe ack")
	require.True(t, sr.Subscribed, "workloads:subscribe ack")

	ollamaProxyPort := waitProxyReady(t, stdin, msgs, 15*time.Second)
	lmstudioProxyPort := waitLMStudioProxyReady(t, stdin, msgs, 15*time.Second)
	t.Logf("proxies ready: ollama=%d lmstudio=%d", ollamaProxyPort, lmstudioProxyPort)

	// Pin each fake engine into its proxy so inference routes deterministically.
	// These are stdio control notifications, not HTTP hits on the proxy port,
	// so the first HTTP request each proxy serves is the inference below → id "1".
	writeRawFrame(t, stdin, fmt.Sprintf(`{"jsonrpc":"2.0","id":50,"method":"ollama-proxy:node/add-manual","params":{"id":"fake-ollama","host":"127.0.0.1","port":%d,"addresses":["127.0.0.1"],"models":["crossengine-model"]}}`, ollamaPort))
	waitForResponse(t, msgs, 5*time.Second)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","id":51,"method":"ollama-proxy:node/select","params":{"id":"fake-ollama"}}`)
	waitForResponse(t, msgs, 5*time.Second)
	writeRawFrame(t, stdin, fmt.Sprintf(`{"jsonrpc":"2.0","id":52,"method":"lmstudio-proxy:node/add-manual","params":{"id":"fake-lmstudio","host":"127.0.0.1","port":%d,"addresses":["127.0.0.1"],"models":["crossengine-model"]}}`, lmstudioPort))
	waitForResponse(t, msgs, 5*time.Second)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","id":53,"method":"lmstudio-proxy:node/select","params":{"id":"fake-lmstudio"}}`)
	waitForResponse(t, msgs, 5*time.Second)
	t.Log("both fake engines pinned as proxy targets")

	client := &http.Client{Timeout: 5 * time.Second}
	fire := func(port int, path string) {
		resp, err := client.Post(
			fmt.Sprintf("http://127.0.0.1:%d%s", port, path),
			"application/json",
			strings.NewReader(`{"model":"crossengine-model","messages":[]}`),
		)
		if err == nil {
			_, copyErr := io.Copy(io.Discard, resp.Body)
			require.NoError(t, copyErr)
			resp.Body.Close()
		}
	}
	fire(ollamaProxyPort, "/api/chat")
	fire(lmstudioProxyPort, "/v1/chat/completions")

	// Collect the first workload id observed per engine. Both cross-engine
	// workloads must surface; the fix is proven when they share one id yet
	// arrive as two distinct engine records.
	engineIDs := map[string]string{}
	deadline := time.After(20 * time.Second)
	for len(engineIDs) < 2 {
		select {
		case msg, ok := <-msgs:
			require.True(t, ok, "broker stream closed before both engine workloads seen")
			if msg.Method != "workloads:upsert" {
				continue
			}
			var p wlParams
			require.NoError(t, json.Unmarshal(msg.Params, &p))
			eng := p.WorkloadInfo.Engine
			if (eng == "ollama" || eng == "lmstudio") && p.WorkloadInfo.ID != "" {
				if _, seen := engineIDs[eng]; !seen {
					engineIDs[eng] = p.WorkloadInfo.ID
					t.Logf("tracked %s workload id=%q state=%q", eng, p.WorkloadInfo.ID, p.WorkloadInfo.State)
				}
			}
		case <-deadline:
			require.FailNow(t, fmt.Sprintf("timed out: only saw engine workloads %v, want both ollama and lmstudio (cross-engine records collapsed?)", engineIDs))
		}
	}

	require.Equal(t, engineIDs["lmstudio"], engineIDs["ollama"], "expected the two proxies to collide on one workload id (both counters start at 1)")
	t.Logf("cross-engine OK: ollama and lmstudio both tracked distinct workloads sharing id %q", engineIDs["ollama"])
}

func TestBroker_FailsRunningWorkloadWhenProxyCrashes(t *testing.T) {
	if portBusy(11435) {
		t.Skip("Ollama proxy port 11435 is in use")
	}

	// Flush one chunk to commit the inference. Hold the response open so
	// the proxy cannot send its normal terminal event before it dies.
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		assert.NoError(t, err)
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, err = io.WriteString(w, `{"done":false}`+"\n")
		assert.NoError(t, err)
		assert.NoError(t, http.NewResponseController(w).Flush())
		select {
		case <-r.Context().Done():
		case <-t.Context().Done():
		}
	}))
	t.Cleanup(engine.Close)

	stdin, msgs, stderr, cleanup := startBrokerWith(t, "--proxy-path", proxyBin, "--proxy-engines", "ollama")
	t.Cleanup(cleanup)
	waitForMethod(t, msgs, "app:ready", 10*time.Second)
	port := waitProxyReady(t, stdin, msgs, 15*time.Second)
	pid := mustPid(t, waitForStderr(t, stderr, proxyPidRe, 10*time.Second))
	callBrokerRPC(t, stdin, msgs, 1, "workloads:subscribe", nil)
	callBrokerRPC(t, stdin, msgs, 2, "ollama-proxy:node/add-manual", map[string]any{
		"id": "fake-ollama", "host": "127.0.0.1", "port": portOfURL(t, engine.URL),
		"addresses": []string{"127.0.0.1"}, "models": []string{"crash-test"},
	})

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Post(fmt.Sprintf("http://127.0.0.1:%d/api/chat", port),
		"application/json", strings.NewReader(`{"model":"crash-test","messages":[]}`))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var running wlParams
	for {
		msg := waitForMethod(t, msgs, "workloads:upsert", 5*time.Second)
		require.NoError(t, json.Unmarshal(msg.Params, &running))
		if running.WorkloadInfo.State != "queued" {
			break
		}
	}
	require.Equal(t, "running", running.WorkloadInfo.State)
	require.Equal(t, "crash-test", running.WorkloadInfo.Model)

	proxy, err := os.FindProcess(pid)
	require.NoError(t, err)
	defer proxy.Release()
	require.NoError(t, proxy.Kill())
	restarted := mustPid(t, waitForStderr(t, stderr, proxyPidRe, 15*time.Second))
	require.NotEqual(t, pid, restarted)

	want := running.WorkloadInfo
	want.State = "failed"
	failed := waitForWorkloadEvent(t, msgs, "workloads:upsert", want.ID, 5*time.Second)
	require.Equal(t, want, failed.WorkloadInfo)

	snapshot := callRPC(t, stdin, msgs, "workloads:get-initial", nil, 5*time.Second)
	require.Nil(t, snapshot.Error)
	var result struct {
		Workloads []wlInfo `json:"workloads"`
	}
	require.NoError(t, json.Unmarshal(snapshot.Result, &result))
	require.Equal(t, []wlInfo{want}, result.Workloads)
}

// TestWorkloadManagerRehydratesActiveWorkloadOnRestart drives the rehydration
// path end-to-end. A proxied inference is held open by a blocking fake engine,
// so its workload reaches "running" once the engine emits its first byte. The
// supervised workload-manager is then killed; the broker's supervisor respawns
// it and replays the still-active local workload. A discovered stub peer must
// hear the running workload AGAIN from the restarted manager — which only
// happens if the broker rehydrated the fresh process's active set.
func TestWorkloadManager_RehydratesActiveWorkloadOnRestart(t *testing.T) {
	requireMulticastLoopback(t)
	if portBusy(11435) {
		t.Skip("ollama-proxy default port 11435 already in use; skipping")
	}

	// Fake Ollama that starts a streaming response, flushes one chunk so the
	// proxy commits and the workload becomes "running", then blocks — keeping
	// the proxied inference in-flight so it never reaches a terminal state. The
	// handler also unblocks if the request is cancelled, so a client-side abort
	// can't wedge it.
	//
	// The chunk is required: the proxy commits on the first byte of response
	// body, not on the headers, because headers only prove an engine accepted
	// the request. An engine that blocks before producing content leaves the
	// workload "queued", which is the truth but not what this test is about.
	release := make(chan struct{})
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, copyErr := io.Copy(io.Discard, r.Body)
		assert.NoError(t, copyErr)
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		_, writeErr := io.WriteString(w, `{"message":{"role":"assistant","content":""},"done":false}`+"\n")
		assert.NoError(t, writeErr)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		// The request may have been canceled while the engine was held.
		_, _ = io.WriteString(w, `{"done":true}`+"\n")
	}))
	// Defer order matters: release must close before ollama.Close(), because
	// Close() blocks until the deliberately-held request finishes, which only
	// happens once release is closed. Registering ollama.Close() first makes it
	// run last (LIFO).
	defer ollama.Close()
	defer close(release)
	ollamaPort := portOfURL(t, ollama.URL)

	// Stub peer: a cross-pinned cluster peer that records every workload frame the
	// manager fans out to it. The inter-node interface is cluster mTLS only, so the
	// stub must hold a cluster identity the node under test pins.
	fx := newInterNodeCluster(t)
	received, _ := fx.startStubClusterPeer(t, "rehydrate-wm-peer")

	stdin, msgs, stderr, cleanup := startBrokerWithDirs(t, t.TempDir(), fx.nodeDir,
		"--proxy-path", proxyBin, "--proxy-engines", "ollama",
		"--workload-manager-path", workloadMgrBin,
	)
	t.Cleanup(cleanup)

	// Drain broker stderr continuously (avoids pipe backpressure over the long
	// waits) and surface each workload-manager start pid — the initial spawn and
	// every supervisor respawn.
	wmPids := make(chan int, 8)
	go func() {
		for line := range stderr {
			if m := wmStartedPidRe.FindStringSubmatch(line); m != nil {
				if pid, err := strconv.Atoi(m[1]); err == nil {
					select {
					case wmPids <- pid:
					default:
					}
				}
			}
		}
	}()

	waitForMethod(t, msgs, "app:ready", 10*time.Second)
	proxyPort := waitProxyReady(t, stdin, msgs, 15*time.Second)
	t.Logf("broker ready; proxy on %d", proxyPort)

	pid1 := awaitInt(t, wmPids, 10*time.Second, "initial workload-manager start")
	t.Logf("original workload-manager pid=%d", pid1)

	// Pin the fake ollama, then fire one inference in the background — the
	// backend blocks, so the workload stays running until teardown.
	writeRawFrame(t, stdin, fmt.Sprintf(`{"jsonrpc":"2.0","id":50,"method":"ollama-proxy:node/add-manual","params":{"id":"fake-ollama","host":"127.0.0.1","port":%d,"addresses":["127.0.0.1"],"models":["rehydrate-model"]}}`, ollamaPort))
	waitForResponse(t, msgs, 5*time.Second)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","id":51,"method":"ollama-proxy:node/select","params":{"id":"fake-ollama"}}`)
	waitForResponse(t, msgs, 5*time.Second)
	go func() {
		c := &http.Client{Timeout: 120 * time.Second}
		resp, err := c.Post(
			fmt.Sprintf("http://127.0.0.1:%d/api/chat", proxyPort),
			"application/json",
			strings.NewReader(`{"model":"rehydrate-model","messages":[]}`),
		)
		if err == nil {
			// The held stream ends during teardown or client cancellation.
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()

	// The original manager backfills its active set to the discovered peer.
	waitStubPeerWorkload(t, received, "rehydrate-model", "running", 45*time.Second)
	t.Log("original manager asserted the running workload to the peer")

	// Kill the manager; drain what the peer has already seen so the assertion
	// below can only pass on a post-restart re-assertion.
	drainWorkloadMessages(received)
	t.Logf("killing supervised workload-manager pid=%d", pid1)
	if proc, err := os.FindProcess(pid1); err == nil {
		_ = proc.Kill()
	}

	pid2 := awaitInt(t, wmPids, 30*time.Second, "workload-manager respawn")
	require.NotEqual(t, pid1, pid2, "respawned workload-manager reused pid")
	t.Logf("workload-manager respawned pid=%d", pid2)

	// The rehydrated manager must re-assert the still-active workload to the
	// (re-discovered) peer. Without rehydration its activeLocal is empty after
	// the restart and the peer never hears about the job again.
	waitStubPeerWorkload(t, received, "rehydrate-model", "running", 75*time.Second)
	t.Log("rehydrate OK: restarted manager re-asserted the active workload to the peer")
}

// TestWorkloadManagerRehydratesRecentTerminalOnRestart is the restart-during-
// terminal path the running-workload test doesn't cover. A proxied inference
// COMPLETES (terminal), which the manager keeps in its re-sync set for a couple
// of heartbeats so a peer that missed the terminal still converges. When the
// manager is killed mid-window, the broker must replay the recent terminal (not
// just active workloads) so the restarted manager re-asserts the completed
// state — otherwise a peer's wrongly-inferred "failed" (or a missed terminal)
// can never be repaired after a restart.
func TestWorkloadManager_RehydratesRecentTerminalOnRestart(t *testing.T) {
	requireMulticastLoopback(t)
	if portBusy(11435) {
		t.Skip("ollama-proxy default port 11435 already in use; skipping")
	}

	// Fake Ollama that completes immediately, so the workload reaches a terminal
	// (completed) state right away.
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, copyErr := io.Copy(io.Discard, r.Body)
		assert.NoError(t, copyErr)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, writeErr := w.Write([]byte(`{"done":true}`))
		assert.NoError(t, writeErr)
	}))
	defer ollama.Close()
	ollamaPort := portOfURL(t, ollama.URL)

	fx := newInterNodeCluster(t)
	received, _ := fx.startStubClusterPeer(t, "rehydrate-term-peer")

	stdin, msgs, stderr, cleanup := startBrokerWithDirs(t, t.TempDir(), fx.nodeDir,
		"--proxy-path", proxyBin, "--proxy-engines", "ollama",
		"--workload-manager-path", workloadMgrBin,
	)
	t.Cleanup(cleanup)

	wmPids := make(chan int, 8)
	go func() {
		for line := range stderr {
			if m := wmStartedPidRe.FindStringSubmatch(line); m != nil {
				if pid, err := strconv.Atoi(m[1]); err == nil {
					select {
					case wmPids <- pid:
					default:
					}
				}
			}
		}
	}()

	waitForMethod(t, msgs, "app:ready", 10*time.Second)
	proxyPort := waitProxyReady(t, stdin, msgs, 15*time.Second)
	pid1 := awaitInt(t, wmPids, 10*time.Second, "initial workload-manager start")

	writeRawFrame(t, stdin, fmt.Sprintf(`{"jsonrpc":"2.0","id":50,"method":"ollama-proxy:node/add-manual","params":{"id":"fake-ollama","host":"127.0.0.1","port":%d,"addresses":["127.0.0.1"],"models":["rehydrate-term-model"]}}`, ollamaPort))
	waitForResponse(t, msgs, 5*time.Second)
	writeRawFrame(t, stdin, `{"jsonrpc":"2.0","id":51,"method":"ollama-proxy:node/select","params":{"id":"fake-ollama"}}`)
	waitForResponse(t, msgs, 5*time.Second)

	// Fire one inference; it completes promptly → terminal workload.
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(
		fmt.Sprintf("http://127.0.0.1:%d/api/chat", proxyPort),
		"application/json",
		strings.NewReader(`{"model":"rehydrate-term-model","messages":[]}`),
	)
	if err == nil {
		_, copyErr := io.Copy(io.Discard, resp.Body)
		require.NoError(t, copyErr)
		resp.Body.Close()
	}

	// The original manager backfills the recent terminal to the discovered peer.
	waitStubPeerWorkload(t, received, "rehydrate-term-model", "completed", 45*time.Second)
	t.Log("original manager asserted the completed workload to the peer")

	drainWorkloadMessages(received)
	t.Logf("killing supervised workload-manager pid=%d", pid1)
	if proc, err := os.FindProcess(pid1); err == nil {
		_ = proc.Kill()
	}

	pid2 := awaitInt(t, wmPids, 30*time.Second, "workload-manager respawn")
	require.NotEqual(t, pid1, pid2, "respawned workload-manager reused pid")
	t.Logf("workload-manager respawned pid=%d", pid2)

	// The rehydrated manager must re-assert the recent terminal. If the broker
	// only replayed active workloads, the completed state is gone after the
	// restart and the peer never hears it again.
	waitStubPeerWorkload(t, received, "rehydrate-term-model", "completed", 75*time.Second)
	t.Log("rehydrate OK: restarted manager re-asserted the recent terminal to the peer")
}

// --- helpers ---

var wmStartedPidRe = regexp.MustCompile(`workload-manager started.*\bpid=(\d+)`)

// waitStubPeerWorkload blocks until the stub peer records a workload:* frame
// for the given model in the given state.
func waitStubPeerWorkload(t *testing.T, received <-chan jsonrpc.Message, model, state string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case msg, ok := <-received:
			require.True(t, ok, "stub peer channel closed before (%v, %v)", model, state)
			if !strings.HasPrefix(msg.Method, "workload:") {
				continue
			}
			var p wlParams
			require.NoError(t, json.Unmarshal(msg.Params, &p))
			if p.WorkloadInfo.Model == model && p.WorkloadInfo.State == state {
				return
			}
		case <-deadline:
			require.FailNow(t, fmt.Sprintf("timed out (%s) waiting for stub peer to receive %q workload in state %q", timeout, model, state))
		}
	}
}

// drainWorkloadMessages empties the channel of anything buffered so far.
func drainWorkloadMessages(ch <-chan jsonrpc.Message) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// awaitInt receives one int from ch or fails after timeout.
func awaitInt(t *testing.T, ch <-chan int, timeout time.Duration, what string) int {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		require.FailNow(t, fmt.Sprintf("timed out (%s) waiting for %s", timeout, what))
		return 0
	}
}

// portOfURL extracts the TCP port from an httptest server URL.
func portOfURL(t *testing.T, raw string) int {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err, "parse url (%v)", raw)
	_, portStr, err := net.SplitHostPort(u.Host)
	require.NoError(t, err, "split host:port")
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err, "atoi port (%v)", portStr)
	return port
}
