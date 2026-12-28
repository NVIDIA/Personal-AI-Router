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
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"nvpair-shared/clustertrust"
	"nvpair-shared/enginesettings"
	serviceerrors "nvpair-shared/errors"
	"nvpair-shared/jsonrpc"
	"nvpair-shared/noderec"
)

type pairedServiceFixture struct {
	port                              int
	info                              noderec.NodeInfo
	models                            []string
	byEngine, downloaded              map[string][]string
	workloadDelivered, errorDelivered *atomic.Bool
}

func startPairedServices(t *testing.T, cluster *interNodeCluster) pairedServiceFixture {
	t.Helper()
	server := httptest.NewUnstartedServer(nil)
	port := server.Listener.Addr().(*net.TCPAddr).Port
	services := map[noderec.ServiceKey]int{noderec.ServiceNodeInfo: port}
	service := func(key noderec.ServiceKey) *http.ServeMux {
		mux := http.NewServeMux()
		listener := httptest.NewUnstartedServer(nil)
		services[key] = listener.Listener.Addr().(*net.TCPAddr).Port
		cluster.startPinnedService(t, listener, mux)
		return mux
	}
	service(noderec.ServiceCluster)
	// This peer is reachable through loopback but reports only a private interface.
	info := noderec.NodeInfo{
		HostUUID: cluster.peerUUID, ClusterUUID: &cluster.peerUUID,
		CPU: &noderec.CPUInfo{Name: "fixture CPU", Cores: 16}, Memory: &noderec.MemoryInfo{TotalBytes: 1 << 35},
		GPUs: []noderec.GPUInfo{{Name: "fixture GPU", VramBytes: 1 << 34, UtilizationPercent: 75}}, TelemetryValid: true,
		Peer: &noderec.PeerMetadata{Name: "paired-DGX", Addresses: []string{"192.0.2.1"}, Services: services},
	}
	models := []string{"alpha:latest", "org/beta", "org/gamma", "org/qwen"}
	byEngine := map[string][]string{"ollama": {models[0]}, "lmstudio": {models[1]}, "llamacpp": {models[2]}, "vllm": {models[3]}}
	downloaded := map[string][]string{"vllm": {models[3], "org/stopped"}}
	var workloadDelivered, errorDelivered atomic.Bool
	service(noderec.ServiceEngineManager).HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
			"models": models, "modelsByEngine": byEngine, "loadedByEngine": byEngine, "downloadedByEngine": downloaded,
		}))
	})
	engineService := func(key noderec.ServiceKey, engine, pattern string) {
		service(key).HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			var req struct{ Model string }
			if assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
				assert.NoError(t, json.NewEncoder(w).Encode(map[string]string{"model": req.Model, "peer": cluster.peerUUID, "engine": engine}))
			}
		})
	}
	engineService(noderec.ServiceOllama, "ollama", "POST /api/chat")
	engineService(noderec.ServiceLMStudio, "lmstudio", "POST /v1/chat/completions")
	engineService(noderec.ServiceLlamaCPP, "llamacpp", "POST /v1/chat/completions")
	engineService(noderec.ServiceVLLM, "vllm", "POST /v1/chat/completions")
	control := service(noderec.ServiceEngineControl)
	control.HandleFunc("GET /v1/engines", func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"engines": []string{"vllm"}}))
	})
	// Echo the peer-side operation and arguments so the assertion checks the
	// actual authenticated request and does not perform any real lifecycle action.
	action := func(w http.ResponseWriter, r *http.Request) {
		var args map[string]any
		if assert.NoError(t, json.NewDecoder(r.Body).Decode(&args)) {
			args["path"] = r.URL.Path
			assert.NoError(t, json.NewEncoder(w).Encode(args))
		}
	}
	control.HandleFunc("POST /v1/engines/", action)
	control.HandleFunc("POST /v1/models/", action)
	control.HandleFunc("POST /v1/engine-settings/", action)
	control.HandleFunc("POST /v1/engines/check-updates", func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"updateAvailable": map[string]string{"latestVersion": "fixture-version"}}))
	})
	for _, path := range []string{"/v1/engines/install", "/v1/engines/update", "/v1/models/pull"} {
		control.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			var req struct{ Engine, OpID string }
			if assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{
					"type": "result", "status": map[string]string{"engine": req.Engine, "display_name": path},
					"result": map[string]string{"path": path}, "opId": req.OpID,
				}))
			}
		})
	}
	service(noderec.ServiceWorkload).HandleFunc("POST /v1/workloads/events", func(w http.ResponseWriter, r *http.Request) {
		var frame jsonrpc.Message
		var params wlParams
		if assert.NoError(t, json.NewDecoder(r.Body).Decode(&frame)) && assert.NoError(t, json.Unmarshal(frame.Params, &params)) &&
			frame.Method == "workload:started" && params.WorkloadInfo.Model == "org/qwen" {
			workloadDelivered.Store(true)
		}
		w.WriteHeader(http.StatusOK)
	})
	service(noderec.ServiceErrors).HandleFunc("POST /v1/errors", func(w http.ResponseWriter, r *http.Request) {
		var env serviceerrors.SyncEnvelope
		if assert.NoError(t, json.NewDecoder(r.Body).Decode(&env)) {
			for _, e := range env.Errors {
				if e.ID == "parity-probe" && e.NodeID == env.NodeID && env.NodeID != "" {
					errorDelivered.Store(true)
				}
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	cluster.servePeerInfo(t, server, info, http.NotFoundHandler())
	return pairedServiceFixture{
		port: port, info: info, models: models, byEngine: byEngine, downloaded: downloaded,
		workloadDelivered: &workloadDelivered, errorDelivered: &errorDelivered,
	}
}

func TestPairedDiscovery_ExposesPeerServicesFromEitherSource(t *testing.T) {
	run := func(t *testing.T, multicast bool) {
		if multicast {
			requireMulticastLoopback(t)
		}
		cluster := newInterNodeCluster(t)
		fixture := startPairedServices(t, cluster)
		// Give this broker its own Ollama listener. Windows allows a wildcard
		// listener to overlap a real engine listening on loopback at the same port.
		ports := freePorts(t, 2)
		journal, err := json.Marshal(map[string]any{"ollama": map[string]any{
			"explicit": true, "snapshot": enginesettings.Snapshot{
				Engine: "ollama", Phase: "idle", Revision: 1, AppliedRevision: 1,
				Settings: enginesettings.Config{ProxyPort: ports[0], ServerPort: ports[1]},
			},
		}})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(cluster.nodeDir), "engine-settings-operations.json"), journal, 0o600))
		stdin, msgs, _, stop := startBrokerWithDirs(t, t.TempDir(), cluster.nodeDir,
			"--manual-nodes-path", manualNodesBin, "--proxy-path", proxyBin, "--proxy-engines", "ollama,lmstudio,llamacpp,vllm",
			"--engine-manager-path", engineMgrBin, "--workload-manager-path", workloadMgrBin, "--errors-path", errorsBin,
			"--scheduler-path", schedulerBin)
		t.Cleanup(stop)
		waitForMethod(t, msgs, "app:ready", 30*time.Second)
		addManual := func(t *testing.T) {
			t.Helper()
			callBrokerRPC(t, stdin, msgs, 701, "node/add", map[string]any{"name": "manual-alias", "address": "127.0.0.1", "tls_port": fixture.port})
		}
		if multicast {
			txt := []string{"v=1", "uuid=" + cluster.peerUUID, "cluster-uuid=" + cluster.peerUUID,
				"ip=127.0.0.1", fmt.Sprintf("ni=%d", fixture.port)}
			registerTestAdvertisement(t, "nvpair-parity", nodeRecordService, testHostSeven, fixture.port, txt)
		} else {
			addManual(t)
		}
		pollForNode(t, stdin, msgs, cluster.peerUUID, 30*time.Second, func(n availableNode) bool {
			return len(n.Models) > 0 && n.Info != nil && n.Info.Peer != nil
		})
		t.Run("desktop inventory and authenticated service ports", func(t *testing.T) {
			res := decodeResult[availableNodesResult](t, callRPC(t, stdin, msgs, "discovery:get-nodes", nil, 5*time.Second))
			var peers []availableNode
			for _, n := range res.Nodes {
				if n.HostUUID == cluster.peerUUID {
					peers = append(peers, n)
				}
			}
			require.Len(t, peers, 1)
			n := peers[0]
			assert.Equal(t, "paired-DGX", n.Name)
			assert.Equal(t, "127.0.0.1", n.IPAddress)
			assert.Equal(t, fixture.port, n.Port)
			assert.Equal(t, clustertrust.Open(cluster.nodeDir).PeerRecordID(cluster.peerUUID), n.DiscoveryRecordID)
			assert.Equal(t, noderec.IdentityPinned, n.IdentityVerification)
			assert.True(t, n.Trusted)
			assert.True(t, n.Clustered)
			assert.ElementsMatch(t, fixture.models, n.Models)
			assert.Equal(t, fixture.byEngine, n.ModelsByEngine)
			assert.Equal(t, fixture.byEngine, n.LoadedByEngine)
			assert.Equal(t, fixture.downloaded, n.DownloadedByEngine)
			require.NotNil(t, n.Info)
			assert.Equal(t, fixture.info.Peer, n.Info.Peer)
			assert.Equal(t, fixture.info.CPU, n.Info.CPU)
			assert.Equal(t, fixture.info.Memory, n.Info.Memory)
			assert.Equal(t, fixture.info.GPUs, n.Info.GPUs)
			assert.True(t, n.Info.TelemetryValid)
		})
		requestModel := func(t *testing.T, endpoint, engine, model string) {
			t.Helper()
			resp := postInference(t, endpoint, []byte(fmt.Sprintf(`{"model":%q,"messages":[],"stream":false}`, model)))
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			var result struct{ Model, Peer, Engine string }
			require.NoError(t, json.NewDecoder(resp.Body).Decode(&result))
			assert.Equal(t, model, result.Model)
			assert.Equal(t, cluster.peerUUID, result.Peer)
			assert.Equal(t, engine, result.Engine)
		}
		for _, engine := range []string{"ollama", "lmstudio", "llamacpp", "vllm"} {
			t.Run(engine+" inference and model eligibility", func(t *testing.T) {
				proxyPort := waitEngineProxyReady(t, engine+"-proxy", stdin, msgs, 15*time.Second)
				path := "/v1/chat/completions"
				if engine == "ollama" {
					require.Equal(t, ports[0], proxyPort, "exercise the isolated broker listener")
					path = "/api/chat"
				}
				endpoint := fmt.Sprintf("http://127.0.0.1:%d%s", proxyPort, path)
				requestModel(t, endpoint, engine, fixture.byEngine[engine][0])
				resp := postInference(t, endpoint, []byte(`{"model":"org/stopped","messages":[]}`))
				defer resp.Body.Close()
				assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
			})
		}
		t.Run("remote engine and model controls", func(t *testing.T) {
			res := callRPC(t, stdin, msgs, "engine:remote-get-installed", map[string]string{"node": cluster.peerUUID}, 5*time.Second)
			require.Nil(t, res.Error)
			assert.JSONEq(t, `{"engines":["vllm"]}`, string(res.Result))
			for _, tc := range []struct{ operation, path, model string }{
				{"start", "/v1/engines/start", ""}, {"stop", "/v1/engines/stop", ""},
				{"load-model", "/v1/models/load", "org/qwen"}, {"unload-model", "/v1/models/unload", "org/qwen"},
				{"delete-model", "/v1/models/delete", "org/qwen"}, {"cancel-pull", "/v1/models/cancel-pull", "org/qwen"},
			} {
				res := callRPC(t, stdin, msgs, "engine:remote-"+tc.operation, map[string]string{
					"node": cluster.peerUUID, "engine": "vllm", "model": tc.model,
				}, 10*time.Second)
				require.Nil(t, res.Error, tc.operation)
				var args struct{ Path, Engine, Model string }
				require.NoError(t, json.Unmarshal(res.Result, &args))
				assert.Equal(t, tc.path, args.Path)
				assert.Equal(t, "vllm", args.Engine)
				assert.Equal(t, tc.model, args.Model)
			}
		})
		t.Run("cluster workload and error delivery", func(t *testing.T) {
			writeNotification(t, stdin, "errors:report", serviceerrors.ServiceError{ID: "parity-probe", Message: "test event"})
			require.Eventually(t, fixture.errorDelivered.Load, 15*time.Second, 100*time.Millisecond)
			proxyPort := waitEngineProxyReady(t, "vllm-proxy", stdin, msgs, 10*time.Second)
			url := fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", proxyPort)
			deadline := time.Now().Add(15 * time.Second)
			for !fixture.workloadDelivered.Load() && time.Now().Before(deadline) {
				requestModel(t, url, "vllm", "org/qwen")
				time.Sleep(250 * time.Millisecond)
			}
			require.True(t, fixture.workloadDelivered.Load(), "the paired peer should receive the vLLM workload")
		})
		t.Run("install update and pull reach the peer's streaming endpoints", func(t *testing.T) {
			params := map[string]string{"node": cluster.peerUUID, "engine": "vllm", "model": "org/qwen"}
			call := func(method string) jsonrpc.Message {
				t.Helper()
				res := callRPC(t, stdin, msgs, "engine:remote-"+method, params, 10*time.Second)
				require.Nil(t, res.Error, method)
				return res
			}
			updates := decodeResult[struct {
				UpdateAvailable struct{ LatestVersion string }
			}](t, call("check-updates"))
			assert.Equal(t, "fixture-version", updates.UpdateAvailable.LatestVersion)
			for _, op := range []string{"install", "update"} {
				resp := decodeResult[struct {
					OpID   string
					Status struct {
						Engine      string
						DisplayName string `json:"display_name"`
					}
				}](t, call(op))
				assert.NotEmpty(t, resp.OpID)
				assert.Equal(t, "vllm", resp.Status.Engine)
				assert.Equal(t, "/v1/engines/"+op, resp.Status.DisplayName)
			}
			pull := decodeResult[struct {
				OpID   string
				Result struct{ Path string }
			}](t, call("pull-model"))
			assert.NotEmpty(t, pull.OpID)
			assert.Equal(t, "/v1/models/pull", pull.Result.Path)
		})
		t.Run("settings read preview and apply reach the selected peer", func(t *testing.T) {
			for _, op := range []string{"get", "preview", "apply"} {
				res := callRPC(t, stdin, msgs, "engine:"+op+"-settings", map[string]any{
					"nodeId": cluster.peerUUID, "engine": "vllm", "expectedRevision": 7, "requestId": "fixture-change",
				}, 10*time.Second)
				require.Nil(t, res.Error, op)
				args := decodeResult[struct {
					Path, Engine, RequestID string
					ExpectedRevision        int
				}](t, res)
				assert.Equal(t, "/v1/engine-settings/"+op, args.Path)
				assert.Equal(t, "vllm", args.Engine)
				assert.Equal(t, 7, args.ExpectedRevision)
				assert.Equal(t, "fixture-change", args.RequestID)
			}
		})
		if multicast {
			t.Run("adding and removing a manual alias preserves the discovered route", func(t *testing.T) {
				addManual(t)
				require.Eventually(t, func() bool {
					list := decodeResult[struct {
						Nodes []struct {
							ID                   string
							IdentityVerification noderec.IdentityVerification
						}
					}](t,
						callRPC(t, stdin, msgs, "nodes/list", nil, 5*time.Second))
					return len(list.Nodes) == 1 && list.Nodes[0].ID == "manual-alias" && list.Nodes[0].IdentityVerification == noderec.IdentityPinned
				}, 20*time.Second, 250*time.Millisecond)
				current := decodeResult[availableNodesResult](t, callRPC(t, stdin, msgs, "discovery:get-nodes", nil, 5*time.Second))
				var matches int
				for _, peer := range current.Nodes {
					if peer.HostUUID == cluster.peerUUID || peer.Name == "manual-alias" {
						matches++
					}
				}
				require.Equal(t, 1, matches)
				callBrokerRPC(t, stdin, msgs, 702, "node/remove", map[string]string{"nodeId": cluster.peerUUID})
				list := decodeResult[struct{ Nodes []json.RawMessage }](t, callRPC(t, stdin, msgs, "nodes/list", nil, 5*time.Second))
				require.Empty(t, list.Nodes)
				proxyPort := waitEngineProxyReady(t, "vllm-proxy", stdin, msgs, 10*time.Second)
				requestModel(t, fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", proxyPort), "vllm", "org/qwen")
			})
		}
		t.Run("revoking the pin withdraws inference and engine control", func(t *testing.T) {
			require.NoError(t, os.Remove(filepath.Join(cluster.nodeDir, "trusted", cluster.peerUUID+".json")))
			proxyPort := waitEngineProxyReady(t, "vllm-proxy", stdin, msgs, 10*time.Second)
			resp := postInference(t, fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", proxyPort), []byte(`{"model":"org/qwen","messages":[]}`))
			defer resp.Body.Close()
			assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
			res := callRPC(t, stdin, msgs, "engine:remote-get-installed", map[string]string{"node": cluster.peerUUID}, 5*time.Second)
			assert.NotNil(t, res.Error)
		})
	}
	t.Run("saved manual address without multicast", func(t *testing.T) { run(t, false) })
	t.Run("multicast without a saved address", func(t *testing.T) { run(t, true) })
}
