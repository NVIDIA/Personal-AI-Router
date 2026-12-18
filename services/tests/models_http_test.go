// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Cross-process test for model inventory from a pinned cluster peer. Scanner
// authenticates its node-info metadata, then fetches /v1/models over mTLS and
// carries the flat, per-engine, and loaded inventories through the broker.
package tests

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"nvpair-shared/noderec"
)

func TestDiscovery_EnrichesModelsThroughHTTP(t *testing.T) {
	requireMulticastLoopback(t)
	const instance = "xproc-models-1"
	cluster := newInterNodeCluster(t)
	cluster.startModelsPeer(t, instance, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Flat union + per-engine attribution, exactly the shape engine-manager's
		// ModelsResult serializes. The daemon must enrich both onto the node.
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"models": []string{"llama3:8b", "qwen:0.5b", "org/router-model-GGUF:Q4_K_M"},
			"modelsByEngine": map[string][]string{
				"ollama":   {"llama3:8b"},
				"lmstudio": {"qwen:0.5b"},
				"llamacpp": {"org/router-model-GGUF:Q4_K_M"},
			},
			"loadedByEngine": map[string][]string{
				"ollama":   {"llama3:8b"},
				"lmstudio": {},
				"llamacpp": {"org/router-model-GGUF:Q4_K_M"},
			},
		}))
	}))

	stdin, msgs, _, cleanup := startBrokerWithDirs(t, t.TempDir(), cluster.nodeDir)
	t.Cleanup(cleanup)

	pollForNode(t, stdin, msgs, cluster.peerUUID, 30*time.Second, func(n availableNode) bool {
		return n.ID == instance && modelsMatch(n.Models) && modelsByEngineMatch(n.ModelsByEngine) &&
			loadedByEngineMatch(n.LoadedByEngine)
	})
}

// startModelsPeer serves authenticated node metadata and a model handler using
// the same pinned identity. The one announcement remains fixed during refresh tests.
func (c *interNodeCluster) startModelsPeer(t *testing.T, instance string, models http.Handler) {
	t.Helper()
	routes := http.NewServeMux()
	routes.Handle("/v1/models", models)
	port := c.servePeer(t, instance, "127.0.0.1", []noderec.ServiceKey{noderec.ServiceNodeInfo, noderec.ServiceEngineManager}, routes)

	txt := []string{"v=1", "uuid=" + c.peerUUID, "cluster-uuid=" + c.peerUUID, "ip=127.0.0.1",
		fmt.Sprintf("ni=%d", port), fmt.Sprintf("em=%d", port)}
	registerTestAdvertisement(t, instance, nodeRecordService, testHostSeven, port, txt)
	t.Logf("advertising %s with pinned node-info and models (port=%d, host=%s)", instance, port, testHostSeven)
}

// servePeer publishes the supplied service ports only through authenticated
// node-info. Tests that need multicast register an announcement separately.
func (c *interNodeCluster) servePeer(t *testing.T, name, advertisedAddress string, services []noderec.ServiceKey, api http.Handler) int {
	t.Helper()
	return c.startPeerServer(t, httptest.NewUnstartedServer(nil), name, advertisedAddress, services, api)
}

func (c *interNodeCluster) startPeerServer(t *testing.T, server *httptest.Server, name, advertisedAddress string, services []noderec.ServiceKey, api http.Handler) int {
	t.Helper()
	port := server.Listener.Addr().(*net.TCPAddr).Port
	ports := make(map[noderec.ServiceKey]int, len(services))
	for _, service := range services {
		ports[service] = port
	}
	info := noderec.NodeInfo{
		HostUUID: c.peerUUID, ClusterUUID: &c.peerUUID,
		Peer: &noderec.PeerMetadata{Name: name, Addresses: []string{advertisedAddress}, Services: ports},
	}
	c.servePeerInfo(t, server, info, api)
	return port
}

func (c *interNodeCluster) servePeerInfo(t *testing.T, server *httptest.Server, info noderec.NodeInfo, api http.Handler) {
	t.Helper()
	routes := http.NewServeMux()
	routes.HandleFunc("GET /v1/node-info", func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(info))
	})
	routes.Handle("/", api)
	c.startPinnedService(t, server, routes)
}

func (c *interNodeCluster) startPinnedService(t *testing.T, server *httptest.Server, api http.Handler) {
	t.Helper()
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := c.peer.VerifyClientPin(r); !ok {
			http.Error(w, "forbidden: not a pinned cluster peer", http.StatusForbidden)
			return
		}
		api.ServeHTTP(w, r)
	})
	server.TLS = c.peer.ServerTLSConfig()
	server.StartTLS()
	t.Cleanup(server.Close)
}

func modelsMatch(models []string) bool {
	want := []string{"llama3:8b", "qwen:0.5b", "org/router-model-GGUF:Q4_K_M"}
	if len(models) != len(want) {
		return false
	}
	for i := range want {
		if models[i] != want[i] {
			return false
		}
	}
	return true
}

func modelsByEngineMatch(byEngine map[string][]string) bool {
	want := map[string][]string{
		"ollama":   {"llama3:8b"},
		"lmstudio": {"qwen:0.5b"},
		"llamacpp": {"org/router-model-GGUF:Q4_K_M"},
	}
	return byEngineEqual(byEngine, want)
}

// loadedByEngineMatch asserts the loaded set the stub served (Ollama and
// llama.cpp each have one resident model; LM Studio is running but empty)
// survives the daemon->broker projection onto the client-facing node.
func loadedByEngineMatch(loaded map[string][]string) bool {
	want := map[string][]string{
		"ollama":   {"llama3:8b"},
		"lmstudio": {},
		"llamacpp": {"org/router-model-GGUF:Q4_K_M"},
	}
	return byEngineEqual(loaded, want)
}

// byEngineEqual reports whether a per-engine map equals want: same key set, each
// with the same ordered list (an empty list and a present-but-empty key both
// count, so "running, nothing loaded" is distinguishable from a missing key).
func byEngineEqual(got, want map[string][]string) bool {
	if len(got) != len(want) {
		return false
	}
	for engine, wantList := range want {
		gotList, ok := got[engine]
		if !ok || len(gotList) != len(wantList) {
			return false
		}
		for i := range wantList {
			if gotList[i] != wantList[i] {
				return false
			}
		}
	}
	return true
}
