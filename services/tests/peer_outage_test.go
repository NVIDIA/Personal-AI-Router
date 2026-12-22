// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nvpair-shared/clustertrust"
	"nvpair-shared/noderec"
)

// This acceptance run exercises real timers and sockets with disposable profiles.
func TestPeerOutage_WithdrawsServicesAndRoutesAgainWithoutPairing(t *testing.T) {
	c := newInterNodeCluster(t)
	proof := clustertrust.Open(c.nodeDir).PeerRecordID(c.peerUUID)
	require.NotEmpty(t, proof)
	listen := func(port int, model string) (*httptest.Server, int) {
		s := httptest.NewUnstartedServer(nil)
		require.NoError(t, s.Listener.Close())
		l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		require.NoError(t, err)
		s.Listener = l
		api := http.NewServeMux()
		api.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"models": []string{model}, "modelsByEngine": map[string][]string{"vllm": {model}}}))
		})
		api.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"model": model}))
		})
		return s, c.startPeerServer(t, s, "outage-peer", "127.0.0.1", []noderec.ServiceKey{noderec.ServiceNodeInfo, noderec.ServiceEngineManager, noderec.ServiceVLLM}, api)
	}
	server, port := listen(0, "org/old")
	stdin, msgs, _, stop := startBrokerWithDirs(t, t.TempDir(), c.nodeDir, "--manual-nodes-path", manualNodesBin, "--proxy-path", proxyBin, "--proxy-engines", "vllm")
	t.Cleanup(stop)
	waitForMethod(t, msgs, "app:ready", 30*time.Second)
	proxyPort := waitEngineProxyReady(t, "vllm-proxy", stdin, msgs, 15*time.Second)
	callBrokerRPC(t, stdin, msgs, 984, "node/add", map[string]any{"address": "127.0.0.1", "name": "outage-peer", "tls_port": port})
	pollForNode(t, stdin, msgs, c.peerUUID, 30*time.Second, func(n availableNode) bool { return slices.Contains(n.ModelsByEngine["vllm"], "org/old") })
	infer := func(model string) int {
		response := postInference(t, fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", proxyPort), []byte(fmt.Sprintf(`{"model":%q,"messages":[]}`, model)))
		defer response.Body.Close()
		return response.StatusCode
	}
	require.Equal(t, http.StatusOK, infer("org/old"))
	server.Close()
	outage := time.Now()
	require.Eventually(t, func() bool {
		result := callRPC(t, stdin, msgs, "discovery:get-nodes", nil, 5*time.Second)
		require.Nil(t, result.Error)
		var n availableNodesResult
		require.NoError(t, json.Unmarshal(result.Result, &n))
		for _, peer := range n.Nodes {
			if peer.HostUUID == c.peerUUID && peer.Trusted {
				return false
			}
		}
		return true
	}, 125*time.Second, time.Second)
	t.Logf("offline directory withdrawal after %s", time.Since(outage).Round(time.Second))
	require.Equal(t, http.StatusBadGateway, infer("org/old"))
	require.Equal(t, proof, clustertrust.Open(c.nodeDir).PeerRecordID(c.peerUUID))
	offline := decodeResult[availableNodesResult](t, callRPC(t, stdin, msgs, "discovery:get-nodes", nil, 5*time.Second))
	for _, row := range offline.Nodes {
		require.NotEqual(t, "manual:outage-peer", row.DiscoveryRecordID)
	}
	listen(port, "org/new")
	pollForNode(t, stdin, msgs, c.peerUUID, 65*time.Second, func(n availableNode) bool { return slices.Equal(n.ModelsByEngine["vllm"], []string{"org/new"}) })
	require.Equal(t, http.StatusOK, infer("org/new"))
	require.Equal(t, http.StatusBadGateway, infer("org/old"))
}
