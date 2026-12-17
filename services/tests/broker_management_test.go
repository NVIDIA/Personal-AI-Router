// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Cross-process tests for broker management:
//
//	A. the broker bridges a reachable supervised manual node into
//	   ollama-proxy (node/add-manual), so inference can route to a node
//	   that never appears over mDNS;
//	B. the broker accepts a client-originated errors:report and forwards it
//	   into nvpair-errors, reflected in the next errors:update; and
//	C. the broker starts the vLLM facade by default.
//
// These reuse the supervision harness (startBrokerWith) and binaries built by
// TestMain.
package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/appdir"
	"nvpair-shared/noderec"
)

// fakeOllama stands up a minimal Ollama-looking HTTP server on the fixed
// port nvpair-manual-nodes probes (11434): GET / returns 200 (liveness) and
// GET /api/tags returns one model, so a manual node pointed at it reports
// ollama_up=true with a model list. Returns a stop func. Skips the test if
// the port can't be bound (real Ollama or something else holds it — we
// can't control the response then).
func fakeOllama(t *testing.T) func() {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:11434")
	if err != nil {
		t.Skipf("cannot bind fake ollama on 127.0.0.1:11434 (%v); skipping", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("/api/tags", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, writeErr := io.WriteString(w, `{"models":[{"name":"llama3.2:latest"}]}`)
		assert.NoError(t, writeErr)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	return func() { _ = srv.Close() }
}

// fakeLMStudio stands up a minimal LM Studio-looking OpenAI-API server on the
// fixed port nvpair-manual-nodes probes (1234): GET /v1/models returns 200 with a
// one-model list, so a manual node pointed at it reports lmstudio_up=true.
// Skips the test if the port can't be bound.
func fakeLMStudio(t *testing.T) func() {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:1234")
	if err != nil {
		t.Skipf("cannot bind fake lmstudio on 127.0.0.1:1234 (%v); skipping", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, writeErr := io.WriteString(w, `{"object":"list","data":[{"id":"qwen2.5-7b-instruct","object":"model"}]}`)
		assert.NoError(t, writeErr)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	return func() { _ = srv.Close() }
}

func persistLMStudioProxyPort(t *testing.T, port int) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("LOCALAPPDATA", root)
	t.Setenv("APPDATA", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("HOME", root)
	path, err := appdir.Path("lmstudio-proxy-port.json")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf(`{"port":%d}`, port)), 0o644))
	return root
}

// fakePinnedOllama serves the manual peer's Ollama inventory over mutually
// pinned TLS on the fixed engine port, the way a clustered peer's proxy
// ingress does. A peer that authenticates is read over that channel, never
// from a plaintext answer on the same port.
func fakePinnedOllama(t *testing.T, cluster *interNodeCluster) func() {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:11434")
	if err != nil {
		t.Skipf("cannot bind fake pinned ollama on 127.0.0.1:11434 (%v); skipping", err)
	}
	mux := http.NewServeMux()
	guard := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if _, ok := cluster.peer.VerifyClientPin(r); !ok {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			next(w, r)
		}
	}
	mux.HandleFunc("/", guard(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	mux.HandleFunc("/api/tags", guard(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, writeErr := io.WriteString(w, `{"models":[{"name":"llama3.2:latest"}]}`)
		assert.NoError(t, writeErr)
	}))
	srv := &http.Server{Handler: mux, TLSConfig: cluster.peer.ServerTLSConfig()}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	return func() { _ = srv.Close() }
}

// fakePinnedNodeInfo serves the manual peer's UUID over mutually pinned TLS.
func fakePinnedNodeInfo(t *testing.T, cluster *interNodeCluster) int {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/node-info", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := cluster.peer.VerifyClientPin(r); !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(noderec.NodeInfo{HostUUID: cluster.peerUUID, ClusterUUID: &cluster.peerUUID}); err != nil {
			t.Errorf("encode peer node-info: %v", err)
		}
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = cluster.peer.ServerTLSConfig()
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().(*net.TCPAddr).Port
}

// proxyNode mirrors the proxy's nodes/list element (ollama-proxy Node).
type proxyNode struct {
	ID        string   `json:"id"`
	Host      string   `json:"host"`
	Port      int      `json:"port"`
	Addresses []string `json:"addresses"`
	TXT       []string `json:"txt"`
}

type proxyNodesResult struct {
	Nodes []proxyNode `json:"nodes"`
}

func proxyNodesHas(t *testing.T, raw json.RawMessage, id string) bool {
	t.Helper()
	var res proxyNodesResult
	require.NoError(t, json.Unmarshal(raw, &res))
	for _, n := range res.Nodes {
		if n.ID == id {
			return true
		}
	}
	return false
}

// TestBrokerBridgesManualNodeIntoProxy is the leg-A repro: with the broker
// supervising both nvpair-manual-nodes and ollama-proxy, a manual node whose
// Ollama is reachable must be bridged into the proxy (node/add-manual) so it
// shows up in ollama-proxy:nodes/list and can be routed to — even though it never
// appears over mDNS.
func TestBroker_BridgesManualNodeIntoProxy(t *testing.T) {
	if portBusy(11435) {
		t.Skip("ollama-proxy port 11435 already in use; skipping")
	}
	stopOllama := fakeOllama(t) // skips if 11434 unavailable
	t.Cleanup(stopOllama)

	stdin, msgs, _, cleanup := startBrokerWith(t,
		"--manual-nodes-path", manualNodesBin,
		"--proxy-path", proxyBin, "--proxy-engines", "ollama",
	)
	t.Cleanup(cleanup)

	// Freshly built workers can take longer to launch on Windows. Give startup
	// its own allowance before checking whether the manual route converges.
	waitForMethod(t, msgs, "app:ready", 30*time.Second)

	const nodeName = "xproc-manual-proxy-bridge"
	addReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":900,"method":"node/add","params":{"address":"127.0.0.1","name":%q}}`, nodeName) + "\n"
	_, err := stdin.Write([]byte(addReq))
	require.NoError(t, err, "write node/add")

	// Poll the proxy's node set (via the broker's ollama-proxy: relay) until the
	// bridged manual node appears. The first probe fires immediately on
	// node/add; re-probes every 10s re-bridge if the proxy wasn't ready yet.
	deadline := time.After(25 * time.Second)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	reqID := 901
	sendReq(t, stdin, reqID, "ollama-proxy:nodes/list")
	for {
		select {
		case msg, ok := <-msgs:
			require.True(t, ok, "broker stream closed before the manual node bridged into the proxy")
			if msg.Method == "" && msg.ID != nil && proxyNodesHas(t, msg.Result, "manual:"+nodeName) {
				t.Logf("manual node %q bridged into proxy nodes/list", nodeName)
				return
			}
		case <-ticker.C:
			reqID++
			sendReq(t, stdin, reqID, "ollama-proxy:nodes/list")
		case <-deadline:
			require.FailNow(t, fmt.Sprintf("timed out waiting for manual node %q in ollama-proxy:nodes/list", nodeName))
		}
	}
}

// Once authenticated node-info reports a manual node's stable hostUuid, the
// proxy candidate must
// be keyed by that UUID — the same operational key the discovery store and
// scheduler use — so scheduler priority (node/set-priority) and scheduledOn
// resolve to it. The candidate must therefore appear in ollama-proxy:nodes/list under
// the learned hostUuid, not the user-supplied manual name.
func TestBroker_BridgesManualNodeUnderLearnedUUID(t *testing.T) {
	if portBusy(11435) {
		t.Skip("ollama-proxy port 11435 already in use; skipping")
	}
	cluster := newInterNodeCluster(t)
	stopOllama := fakePinnedOllama(t, cluster) // skips if 11434 unavailable
	t.Cleanup(stopOllama)
	nodeInfoPort := fakePinnedNodeInfo(t, cluster)

	stdin, msgs, _, cleanup := startBrokerWithDirs(t, t.TempDir(), cluster.nodeDir,
		"--manual-nodes-path", manualNodesBin,
		"--proxy-path", proxyBin, "--proxy-engines", "ollama",
	)
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	const nodeName = "609bf71e-18f0-4444-86d7-c0928255ed32"
	addReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":940,"method":"node/add","params":{"address":"127.0.0.1","name":%q,"tls_port":%d}}`, nodeName, nodeInfoPort) + "\n"
	_, err := stdin.Write([]byte(addReq))
	require.NoError(t, err, "write node/add")

	deadline := time.After(25 * time.Second)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	reqID := 941
	sendReq(t, stdin, reqID, "ollama-proxy:nodes/list")
	for {
		select {
		case msg, ok := <-msgs:
			require.True(t, ok, "broker stream closed before the manual node bridged under its learned UUID")
			if msg.Method == "" && msg.ID != nil {
				if proxyNodesHas(t, msg.Result, cluster.peerUUID) {
					t.Logf("manual node bridged into proxy under learned hostUuid")
					return
				}
				require.False(t, proxyNodesHas(t, msg.Result, nodeName), "proxy candidate keyed by manual name (%v)", nodeName)
			}
		case <-ticker.C:
			reqID++
			sendReq(t, stdin, reqID, "ollama-proxy:nodes/list")
		case <-deadline:
			require.FailNow(t, "timed out waiting for manual node under learned hostUuid in ollama-proxy:nodes/list")
		}
	}
}

// TestBrokerBridgesManualNodeIntoLMStudioProxy is the LM Studio counterpart of
// the Ollama bridge test: with the broker supervising both nvpair-manual-nodes and
// lmstudio-proxy, a manual node whose LM Studio is reachable must be bridged
// into lmstudio-proxy (node/add-manual) so it shows up in
// lmstudio-proxy:nodes/list — even though it never appears over mDNS.
func TestBroker_BridgesManualNodeIntoLMStudioProxy(t *testing.T) {
	configDir := persistLMStudioProxyPort(t, freePort(t))
	stopLM := fakeLMStudio(t) // skips if 1234 unavailable
	t.Cleanup(stopLM)

	stdin, msgs, _, cleanup := startBrokerWithConfigDir(t, configDir,
		"--manual-nodes-path", manualNodesBin,
		"--proxy-path", proxyBin, "--proxy-engines", "lmstudio",
	)
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	const nodeName = "xproc-manual-lmstudio-bridge"
	addReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":920,"method":"node/add","params":{"address":"127.0.0.1","name":%q}}`, nodeName) + "\n"
	_, err := stdin.Write([]byte(addReq))
	require.NoError(t, err, "write node/add")

	deadline := time.After(25 * time.Second)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	reqID := 921
	sendReq(t, stdin, reqID, "lmstudio-proxy:nodes/list")
	for {
		select {
		case msg, ok := <-msgs:
			require.True(t, ok, "broker stream closed before the manual node bridged into lmstudio-proxy")
			if msg.Method == "" && msg.ID != nil && proxyNodesHas(t, msg.Result, "manual:"+nodeName) {
				t.Logf("manual node %q bridged into lmstudio-proxy nodes/list", nodeName)
				return
			}
		case <-ticker.C:
			reqID++
			sendReq(t, stdin, reqID, "lmstudio-proxy:nodes/list")
		case <-deadline:
			require.FailNow(t, fmt.Sprintf("timed out waiting for manual node %q in lmstudio-proxy:nodes/list", nodeName))
		}
	}
}

// TestBrokerAcceptsClientErrorsReport is the leg-B repro: a client-originated
// errors:report (notification form) must be forwarded into nvpair-errors and
// reflected in the next errors:update — the same as a supervised worker
// emitting one on its stdout.
func TestBroker_AcceptsClientErrorsReport(t *testing.T) {
	stdin, msgs, _, cleanup := startBrokerWith(t, "--errors-path", errorsBin)
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	const id = "client:leg-b-notif"
	report := fmt.Sprintf(`{"jsonrpc":"2.0","method":"errors:report","params":{"id":%q,"message":"client-synthesized","severity":"error","operation":"update","retryAt":1893456000000}}`, id) + "\n"
	_, err := stdin.Write([]byte(report))
	require.NoError(t, err, "write errors:report notification")

	// The broker forwards it into nvpair-errors, which stores it and pushes an
	// errors:update the broker relays back unconditionally.
	waitForErrorsUpdateContaining(t, msgs, id, 10*time.Second)
	reply := callRPC(t, stdin, msgs, "errors:get-initial", nil, 10*time.Second)
	require.Nil(t, reply.Error)
	var entries []struct {
		ID      string `json:"id"`
		RetryAt int64  `json:"retryAt"`
	}
	require.NoError(t, json.Unmarshal(reply.Result, &entries))
	for _, entry := range entries {
		if entry.ID == id {
			assert.Equal(t, int64(1893456000000), entry.RetryAt)
			return
		}
	}
	t.Fatalf("error snapshot is missing %q", id)
}

// TestBrokerAcceptsClientErrorsReportRequest covers the request form of
// leg B: an id-bearing errors:report is acked with a null result and also
// reflected in errors:update.
func TestBroker_AcceptsClientErrorsReportRequest(t *testing.T) {
	stdin, msgs, _, cleanup := startBrokerWith(t, "--errors-path", errorsBin)
	t.Cleanup(cleanup)

	waitForMethod(t, msgs, "app:ready", 10*time.Second)

	const (
		reqID = 950
		id    = "client:leg-b-req"
	)
	report := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"errors:report","params":{"id":%q,"message":"client-synthesized","severity":"error"}}`, reqID, id) + "\n"
	_, err := stdin.Write([]byte(report))
	require.NoError(t, err, "write errors:report request")

	// Expect both the ack (result for reqID, no error) and the errors:update.
	gotAck := false
	gotUpdate := false
	deadline := time.After(10 * time.Second)
	for !(gotAck && gotUpdate) {
		select {
		case msg, ok := <-msgs:
			require.True(t, ok, "broker stream closed before the report was acked and reflected")
			switch {
			case msg.Method == "" && msg.ID != nil:
				if string(*msg.ID) == fmt.Sprintf("%d", reqID) {
					require.Nil(t, msg.Error, "errors:report request returned an error")
					gotAck = true
				}
			case msg.Method == methodErrorsUpdate:
				if errorsListHasID(t, msg.Params, id) {
					gotUpdate = true
				}
			}
		case <-deadline:
			require.FailNow(t, fmt.Sprintf("timed out (ack=%v update=%v) for errors:report request %q", gotAck, gotUpdate, id))
		}
	}
}

func TestBrokerDefaults_StartTheVLLMProxy(t *testing.T) {
	stdin, msgs, stderr, cleanup := startBrokerWith(t, "--proxy-path", proxyBin)
	t.Cleanup(cleanup)
	go func() {
		for range stderr {
		}
	}()

	waitForMethod(t, msgs, "app:ready", 10*time.Second)
	assert.Positive(t, waitEngineProxyReady(t, "vllm-proxy", stdin, msgs, 15*time.Second), "the default vLLM proxy must be a listening facade")
}
