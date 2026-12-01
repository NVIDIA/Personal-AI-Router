// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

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
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	settings "nvpair-shared/enginesettings"
)

// tensorFoldLiveURLEnv points the adoption test at a TensorFold server that is
// already running on this machine on TensorFold's engine port (8888), such as a
// multi-GB10 deployment its own scripts started, instead of the built-in fake.
// The test only adopts that server, lists its model and sends one short
// request through the facade: adoption never stops a server PAIR did not
// start, and the broker it starts uses a disposable config directory.
const tensorFoldLiveURLEnv = "PAIR_TENSORFOLD_LIVE_URL"

// tensorFoldEnginePort is the bundled manifest's engine port.
const tensorFoldEnginePort = 8888

type tensorFoldUpstream struct {
	port      int
	model     string
	inference *atomic.Int32 // nil for a live server, whose requests are not counted
}

// startFakeTensorFold answers on port as a TensorFold server does: /health
// with "status":"ok", /v1/models listing its served name, and chat completions.
func startFakeTensorFold(t *testing.T, port int) tensorFoldUpstream {
	t.Helper()
	const model = "TensorFold-Test-Model"
	var inference atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			_, _ = io.WriteString(w, `{"status": "ok", "model": "`+model+`", "model_ids": ["`+model+`"], "warming": false, "backend": "cuda"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   []map[string]string{{"id": model, "object": "model", "owned_by": "tensorfold"}},
			}))
		case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
			inference.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			_, _ = io.WriteString(w, `{"model": "`+model+`", "choices": [{"index": 0, "message": {"role": "assistant", "content": "ok"}, "finish_reason": "stop"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err, "listen on the TensorFold engine port")
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	return tensorFoldUpstream{port: port, model: model, inference: &inference}
}

func liveTensorFoldUpstream(t *testing.T, raw string) tensorFoldUpstream {
	t.Helper()
	u, err := url.Parse(raw)
	require.NoError(t, err, "%s", tensorFoldLiveURLEnv)
	require.Contains(t, []string{"127.0.0.1", "localhost"}, u.Hostname(), "%s must name a loopback server: the engine port PAIR adopts is on this machine", tensorFoldLiveURLEnv)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err, "%s needs an explicit port", tensorFoldLiveURLEnv)
	require.Equal(t, tensorFoldEnginePort, port, "%s must serve on TensorFold's engine port", tensorFoldLiveURLEnv)
	response, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/v1/models", port))
	require.NoError(t, err, "list the live server's models")
	defer func() { assert.NoError(t, response.Body.Close()) }()
	require.Equal(t, http.StatusOK, response.StatusCode, "live /v1/models")
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&list), "decode live /v1/models")
	require.NotEmpty(t, list.Data, "the live server serves no model")
	return tensorFoldUpstream{port: port, model: list.Data[0].ID}
}

// A TensorFold server already serving on the engine's port is adopted: the
// engine reports running, the facade lists and routes its served model, and a
// Stop is declined because PAIR did not start that server and has no claim to
// end it.
func TestTensorFold_AdoptsARunningServerAndRoutesItsModel(t *testing.T) {
	if portBusy(8090) {
		t.Skip("the TensorFold facade's default port 8090 is already in use; skipping")
	}
	live := os.Getenv(tensorFoldLiveURLEnv)
	if live == "" && portBusy(tensorFoldEnginePort) {
		// Whatever serves there is what the engine reports, and a running
		// TensorFold it did not start keeps its settings locked.
		t.Skip("TensorFold's engine port 8888 is already in use; set " + tensorFoldLiveURLEnv + " to adopt that server instead")
	}

	// A cluster member, as a node serving its peers is: a node's own model
	// inventory reaches its proxy through authenticated discovery.
	cluster := newInterNodeCluster(t)
	stdin, messages, stderr, cleanup := startBrokerWithDirs(t, t.TempDir(), cluster.nodeDir,
		"--engine-manager-path", engineMgrBin, "--proxy-path", proxyBin, "--proxy-engines", "tensorfold")
	t.Cleanup(cleanup)
	go func() {
		for range stderr {
		}
	}()
	waitForMethod(t, messages, "app:ready", 15*time.Second)
	proxyPort := waitEngineProxyReady(t, "tensorfold-proxy", stdin, messages, 15*time.Second)
	call := func(method string, params any, timeout time.Duration) json.RawMessage {
		t.Helper()
		reply := callRPC(t, stdin, messages, method, params, timeout)
		require.Nil(t, reply.Error, "broker call %s", method)
		return reply.Result
	}

	var current settings.Snapshot
	require.NoError(t, json.Unmarshal(call("engine:get-settings", settings.Request{Engine: "tensorfold"}, 10*time.Second), &current))
	assert.Equal(t, tensorFoldEnginePort, current.Settings.ServerPort, "TensorFold's engine port")

	var upstream tensorFoldUpstream
	if live != "" {
		upstream = liveTensorFoldUpstream(t, live)
	} else {
		// A server that comes up on the engine port after it was chosen in
		// the settings, as a recipe started later does.
		port := freePort(t)
		changed := current.Settings
		changed.ServerPort = port
		var preview settings.Preview
		require.NoError(t, json.Unmarshal(call("engine:preview-settings", settings.Request{Engine: "tensorfold", ExpectedRevision: current.Revision, Settings: changed}, 10*time.Second), &preview))
		require.Empty(t, preview.Errors, "preview the engine port")
		require.Nil(t, preview.Conflict, "preview the engine port")
		var receipt struct {
			Phase string `json:"phase"`
		}
		require.NoError(t, json.Unmarshal(call("engine:apply-settings", settings.Request{Engine: "tensorfold", ExpectedRevision: current.Revision, RequestID: "tensorfold-port", Settings: preview.Settings}, 30*time.Second), &receipt))
		require.Equal(t, "succeeded", receipt.Phase, "apply the engine port")
		upstream = startFakeTensorFold(t, port)
	}

	call("engine:start", map[string]string{"engine": "tensorfold"}, 30*time.Second)
	var status struct {
		Engine  string `json:"engine"`
		Running bool   `json:"running"`
		Port    int    `json:"port"`
	}
	require.NoError(t, json.Unmarshal(call("engine:status", map[string]string{"engine": "tensorfold"}, 10*time.Second), &status))
	assert.Equal(t, "tensorfold", status.Engine)
	assert.True(t, status.Running, "the adopted server is reported running")
	assert.Equal(t, upstream.port, status.Port, "the adopted server's port")

	client := &http.Client{Timeout: 5 * time.Minute}
	t.Cleanup(client.CloseIdleConnections)
	facade := fmt.Sprintf("http://127.0.0.1:%d", proxyPort)

	t.Run("lists the served model", func(t *testing.T) {
		require.Eventually(t, func() bool {
			response, err := client.Get(facade + "/v1/models")
			if err != nil {
				return false
			}
			defer func() { assert.NoError(t, response.Body.Close()) }()
			var list struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if response.StatusCode != http.StatusOK || json.NewDecoder(response.Body).Decode(&list) != nil {
				return false
			}
			return slices.ContainsFunc(list.Data, func(m struct {
				ID string `json:"id"`
			}) bool {
				return m.ID == upstream.model
			})
		}, 30*time.Second, 250*time.Millisecond, "the facade never listed %q", upstream.model)
	})

	t.Run("routes a chat completion to the server", func(t *testing.T) {
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"Reply with exactly: ok"}],"max_tokens":16,"stream":false}`, upstream.model)
		response, err := client.Post(facade+"/v1/chat/completions", "application/json", strings.NewReader(body))
		require.NoError(t, err, "post through the facade")
		defer func() { assert.NoError(t, response.Body.Close()) }()
		raw, err := io.ReadAll(response.Body)
		require.NoError(t, err, "read the reply")
		require.Equal(t, http.StatusOK, response.StatusCode, "chat completion through the facade: %s", raw)
		var completion struct {
			Choices []json.RawMessage `json:"choices"`
		}
		require.NoError(t, json.Unmarshal(raw, &completion), "decode the reply")
		assert.NotEmpty(t, completion.Choices, "the reply has a choice")
		if upstream.inference != nil {
			assert.Equal(t, int32(1), upstream.inference.Load(), "the request reached the adopted server")
		}
	})

	t.Run("declines to stop a server it did not start", func(t *testing.T) {
		stop := callRPC(t, stdin, messages, "engine:stop", map[string]string{"engine": "tensorfold"}, 30*time.Second)
		require.NotNil(t, stop.Error, "engine:stop must decline an externally managed server")
		assert.Contains(t, stop.Error.Message, "external management")
		response, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", upstream.port))
		require.NoError(t, err, "the server still answers after the declined stop")
		assert.NoError(t, response.Body.Close())
		assert.Equal(t, http.StatusOK, response.StatusCode, "the server still answers after the declined stop")
	})
}
