// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nvpair-shared/clustertrust"
	"nvpair-shared/noderec"
)

func TestScheduler_PrefersTheLessBusyPeerAcrossDiscoverySources(t *testing.T) {
	requireMulticastLoopback(t)
	manual := newInterNodeCluster(t)
	secondDir := t.TempDir()
	const autoUUID = "221b0bf8-6d0b-49d3-a6d6-b48c44eb6601"
	cert := mintClusterIdentity(t, secondDir, autoUUID)
	writePin(t, manual.nodeDir, autoUUID, cert)
	hostCert, err := os.ReadFile(filepath.Join(manual.nodeDir, "node.crt"))
	require.NoError(t, err)
	writePin(t, secondDir, manual.nodeUUID, string(hostCert))
	writeActiveAdmission(t, secondDir)
	auto := &interNodeCluster{
		nodeDir: manual.nodeDir, nodeUUID: manual.nodeUUID,
		peerUUID: autoUUID, peer: clustertrust.Open(secondDir),
	}

	const model = "org/shared-model"
	serve := func(cluster *interNodeCluster, gpu *atomic.Uint32) (int, func()) {
		server := httptest.NewUnstartedServer(nil)
		port := server.Listener.Addr().(*net.TCPAddr).Port
		routes := http.NewServeMux()
		routes.HandleFunc("GET /v1/node-info", func(w http.ResponseWriter, _ *http.Request) {
			info := noderec.NodeInfo{
				HostUUID: cluster.peerUUID, ClusterUUID: &cluster.peerUUID,
				GPUs:           []noderec.GPUInfo{{Name: "fixture GPU", UtilizationPercent: gpu.Load()}},
				TelemetryValid: true,
				Peer: &noderec.PeerMetadata{
					Name: cluster.peerUUID, Addresses: []string{"127.0.0.1"},
					Services: map[noderec.ServiceKey]int{
						noderec.ServiceNodeInfo: port, noderec.ServiceEngineManager: port, noderec.ServiceVLLM: port,
					},
				},
			}
			assert.NoError(t, json.NewEncoder(w).Encode(info))
		})
		routes.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"models": []string{model}, "modelsByEngine": map[string][]string{"vllm": {model}}}))
		})
		routes.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
			assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"peer": cluster.peerUUID}))
		})
		cluster.startPinnedService(t, server, routes)
		return port, server.Close
	}
	var manualGPU, autoGPU atomic.Uint32
	manualGPU.Store(99)
	autoGPU.Store(1)
	manualPort, _ := serve(manual, &manualGPU)
	autoPort, stopAuto := serve(auto, &autoGPU)
	stdin, msgs, _, stop := startBrokerWithDirs(t, t.TempDir(), manual.nodeDir,
		"--manual-nodes-path", manualNodesBin, "--proxy-path", proxyBin,
		"--proxy-engines", "vllm", "--scheduler-path", schedulerBin)
	t.Cleanup(stop)
	waitForMethod(t, msgs, "app:ready", 30*time.Second)
	callBrokerRPC(t, stdin, msgs, 731, "node/add", map[string]any{"name": "manual-pressure", "address": "127.0.0.1", "tls_port": manualPort})
	txt := []string{"v=1", "uuid=" + autoUUID, "cluster-uuid=" + autoUUID, "ip=127.0.0.1", fmt.Sprintf("ni=%d", autoPort)}
	registerTestAdvertisement(t, "nvpair-parity-scheduler", nodeRecordService, testHostSeven, autoPort, txt)
	proxyPort := waitEngineProxyReady(t, "vllm-proxy", stdin, msgs, 10*time.Second)
	for _, id := range []string{manual.peerUUID, autoUUID} {
		pollForNode(t, stdin, msgs, id, 30*time.Second, func(n availableNode) bool { return slices.Contains(n.ModelsByEngine["vllm"], model) })
	}
	checkRoute := func(want string) {
		t.Helper()
		deadline := time.Now().Add(30 * time.Second)
		consecutive := 0
		for time.Now().Before(deadline) && consecutive < 3 {
			endpoint := fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", proxyPort)
			resp := postInference(t, endpoint, []byte(`{"model":"org/shared-model","messages":[]}`))
			var out struct{ Peer string }
			err := json.NewDecoder(resp.Body).Decode(&out)
			require.NoError(t, resp.Body.Close())
			require.Equal(t, http.StatusOK, resp.StatusCode)
			require.NoError(t, err)
			if out.Peer == want {
				consecutive++
			} else {
				consecutive = 0
			}
			time.Sleep(300 * time.Millisecond)
		}
		require.Equal(t, 3, consecutive, "expected consistent routed responses from %s", want)
	}
	checkRoute(autoUUID)
	manualGPU.Store(1)
	autoGPU.Store(99)
	checkRoute(manual.peerUUID)
	manualGPU.Store(99)
	autoGPU.Store(1)
	checkRoute(autoUUID)
	stopAuto()
	checkRoute(manual.peerUUID)
}
