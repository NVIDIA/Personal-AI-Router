// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/clustertrust"
	"nvpair-shared/clustertrusttest"
	"nvpair-shared/noderec"
)

func TestRemoteUpdate_ChecksAndUpdatesOnlyTheSelectedPeer(t *testing.T) {
	controllerDir, targetDir := t.TempDir(), t.TempDir()
	clustertrusttest.Join(t, controllerDir, "cluster", "594c103f-2c6e-44c3-88ab-059f031e0c1a")
	clustertrusttest.Join(t, targetDir, "cluster", "42aefbae-01d2-4fd9-81f7-da7d823d689e")
	writePinFromCert(t, controllerDir, "42aefbae-01d2-4fd9-81f7-da7d823d689e", filepath.Join(targetDir, "node.crt"))
	writePinFromCert(t, targetDir, "594c103f-2c6e-44c3-88ab-059f031e0c1a", filepath.Join(controllerDir, "node.crt"))

	controller, controllerBinary := ollamaUpdateFixture(t, "1.1.0", false)
	require.NoError(t, os.WriteFile(controllerBinary+".version", []byte("0.9.0"), 0o600))
	target, targetBinary := ollamaUpdateFixture(t, "1.1.0", false)
	mesh := clustertrust.Open(targetDir)
	server := httptest.NewUnstartedServer((&controlServer{exec: target, mesh: mesh}).mux())
	server.TLS = mesh.ServerTLSConfig()
	server.StartTLS()
	t.Cleanup(server.Close)

	var output bytes.Buffer
	manager := NewManager(NewCodec(&output), controller, clustertrust.Open(controllerDir))
	t.Cleanup(manager.remoteHTTP.CloseIdle)
	t.Cleanup(manager.readyHTTP.CloseIdle)
	addr, err := net.ResolveTCPAddr("tcp", server.Listener.Addr().String())
	require.NoError(t, err)
	manager.peers.set([]noderec.DirectoryNode{{
		HostUUID: "target-host", ClusterUUID: "42aefbae-01d2-4fd9-81f7-da7d823d689e", IP: addr.IP.String(),
		IdentityVerification: noderec.IdentityPinned, Trusted: true,
		Services: map[noderec.ServiceKey]noderec.ServiceStatus{noderec.ServiceEngineControl: {Port: addr.Port}},
	}})
	id := json.RawMessage("1")
	request := &Message{ID: &id, Method: "engine:remote-check-updates", Params: json.RawMessage(`{"node":"target-host","engine":"ollama"}`)}
	manager.runRemote(t.Context(), request, remoteOrder{})
	var check Message
	require.NoError(t, json.NewDecoder(&output).Decode(&check))
	require.Nil(t, check.Error)
	assert.JSONEq(t, `{"updateAvailable":{"currentVersion":"1.0.0","latestVersion":"1.1.0","installType":"managed","releaseUrl":"https://github.com/ollama/ollama/releases/tag/v1.1.0"}}`, string(check.Result))

	request.Method = "engine:remote-dismiss-update-notice"
	request.Params = json.RawMessage(`{"node":"target-host","engine":"ollama","latestVersion":"1.1.0"}`)
	manager.runRemote(t.Context(), request, remoteOrder{})
	var dismissal Message
	require.NoError(t, json.NewDecoder(&output).Decode(&dismissal))
	require.Nil(t, dismissal.Error)
	targetStatus, err := target.Status("ollama")
	require.NoError(t, err)
	assert.True(t, targetStatus.UpdateNoticeDismissed)
	require.NotNil(t, targetStatus.Update)
	assert.Equal(t, "1.1.0", targetStatus.Update.LatestVersion)
	controllerStatus, err := controller.Status("ollama")
	require.NoError(t, err)
	assert.False(t, controllerStatus.UpdateNoticeDismissed)

	request.Method = "engine:remote-update"
	request.Params = json.RawMessage(`{"node":"target-host","engine":"ollama"}`)
	manager.runRemote(t.Context(), request, remoteOrder{})
	var progress []remoteProgress
	var updated struct {
		OpID   string       `json:"opId"`
		Status EngineStatus `json:"status"`
	}
	decoder := json.NewDecoder(&output)
	for decoder.More() {
		var msg Message
		require.NoError(t, decoder.Decode(&msg))
		require.Nil(t, msg.Error)
		if msg.ID != nil {
			require.NoError(t, json.Unmarshal(msg.Result, &updated))
			assert.False(t, decoder.More(), "the request ends with its result")
			break
		}
		require.Equal(t, "engine:remote-progress", msg.Method)
		var event remoteProgress
		require.NoError(t, json.Unmarshal(msg.Params, &event))
		progress = append(progress, event)
	}
	require.NotEmpty(t, updated.OpID)
	assert.Equal(t, "ollama", updated.Status.Engine)
	assert.True(t, updated.Status.Installed)
	assert.False(t, updated.Status.Running)
	require.NotEmpty(t, progress)
	for _, event := range progress {
		assert.Equal(t, "target-host", event.Node)
		assert.Equal(t, "ollama", event.Engine)
		assert.Equal(t, "update", event.Op)
		assert.Equal(t, updated.OpID, event.OpID)
	}
	targetVersion, err := ollamaBinaryVersion(t.Context(), targetBinary)
	require.NoError(t, err)
	assert.Equal(t, "1.1.0", targetVersion)
	controllerVersion, err := ollamaBinaryVersion(t.Context(), controllerBinary)
	require.NoError(t, err)
	assert.Equal(t, "0.9.0", controllerVersion)
}

func TestControlUpdate_OffersVendorDownloadAndRefusesToReplaceExternalEngine(t *testing.T) {
	target, bin := ollamaUpdateFixture(t, "1.1.0", false)
	require.NoError(t, os.Remove(installMarkerPath(filepath.Dir(bin))))
	server := &controlServer{exec: target}
	check := httptest.NewRecorder()
	server.handleCheckUpdates(check, httptest.NewRequest(http.MethodPost, controlCheckUpdatesPath, strings.NewReader(`{"engine":"ollama"}`)))
	require.Equal(t, http.StatusOK, check.Code)
	assert.JSONEq(t, `{"updateAvailable":{"currentVersion":"1.0.0","latestVersion":"1.1.0","installType":"external","downloadUrl":"https://ollama.com/download","releaseUrl":"https://github.com/ollama/ollama/releases/tag/v1.1.0"}}`, check.Body.String())

	update := httptest.NewRecorder()
	server.handleUpdate(update, httptest.NewRequest(http.MethodPost, controlUpdatePath, strings.NewReader(`{"engine":"ollama","opId":"external-update"}`)))
	frames := decodeFrames(t, update.Body.String())
	require.NotEmpty(t, frames)
	terminal := frames[len(frames)-1]
	assert.Equal(t, "error", terminal.Type)
	assert.Equal(t, "external-update", terminal.OpID)
	assert.True(t, terminal.Reported)
	assert.Contains(t, terminal.Message, "PAIR-managed")
	version, err := ollamaBinaryVersion(t.Context(), bin)
	require.NoError(t, err)
	assert.Equal(t, "1.0.0", version)

	require.Equal(t, []serviceError{{
		ID: "engine-manager:update-failed:ollama", Message: terminal.Message,
		Severity: "error", Action: "retry", EngineType: "ollama", Operation: "update",
	}}, target.reporter.snapshot())

	require.NoError(t, writeInstallMarker(filepath.Dir(bin), "ollama"))
	retry := httptest.NewRecorder()
	server.handleUpdate(retry, httptest.NewRequest(http.MethodPost, controlUpdatePath, strings.NewReader(`{"engine":"ollama","opId":"managed-retry"}`)))
	retryFrames := decodeFrames(t, retry.Body.String())
	require.NotEmpty(t, retryFrames)
	assert.Equal(t, "result", retryFrames[len(retryFrames)-1].Type)
	assert.Empty(t, target.reporter.snapshot())
}

func TestRemoteUpdate_RelaysOnlyProgressFromItsOwnOperation(t *testing.T) {
	exec := newTestExecutor(t, testEngineManifest(fakeEngineBin))
	var localProgress installProgressRecorder
	exec.emit = localProgress.emit
	state, err := exec.state("fake")
	require.NoError(t, err)
	// An install already holds the engine lock when the peer subscribes.
	state.lockOperation()
	installEvents, unsubscribe := exec.progress.subscribe("fake")
	defer unsubscribe()
	rec := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, controlUpdatePath, nil)
	(&controlServer{exec: exec}).streamOp(rec, request, "op1", "fake", "update", nil, func(ctx context.Context) (streamFrame, error) {
		exec.emitInstallProgress("fake", "installing", 80)
		state.unlockOperation()
		err := exec.withEngineUpdate(ctx, "fake", func(context.Context, *engineState) error {
			exec.emitPullProgress(ProgressEvent{Engine: "fake", Op: "pull", Model: "demo", Stage: "downloading", Percent: 30})
			exec.emitInstallProgress("fake", "verified", 50)
			return nil
		})
		exec.emitInstallProgress("fake", "downloading", 10)
		return streamFrame{Type: "result"}, err
	})

	require.Equal(t, []streamFrame{
		{Type: "progress", OpID: "op1", Engine: "fake", Op: "update", Stage: "verified", Percent: 50},
		{Type: "progress", OpID: "op1", Engine: "fake", Op: "update", Stage: "done", Percent: 100},
		{Type: "result"},
	}, decodeFrames(t, rec.Body.String()))
	assert.Equal(t, []ProgressEvent{
		{Engine: "fake", Op: "install", Stage: "installing", Percent: 80},
		{Engine: "fake", Op: "pull", Model: "demo", Stage: "downloading", Percent: 30},
		{Engine: "fake", Op: "install", Stage: "downloading", Percent: 10},
	}, publishedFrames(installEvents), "an install subscriber must not receive the update's installer frames")
	assert.Contains(t, localProgress.events, map[string]any{"engine": "fake", "stage": "verified", "percent": 50})
	assert.Contains(t, localProgress.events, map[string]any{"engine": "fake", "stage": "done", "percent": 100})
}

func TestControlUpdateRoutes_RejectUnpinnedRequests(t *testing.T) {
	mux := (&controlServer{mesh: clustertrust.Open(t.TempDir())}).mux()
	for _, path := range []string{controlCheckUpdatesPath, controlDismissUpdateNoticePath, controlUpdatePath} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"engine":"ollama"}`)))
			assert.Equal(t, http.StatusForbidden, rec.Code)
		})
	}
}

func TestUpdateEngine_ReportsGitHubRetryDeadlineForLocalAndPeerUpdates(t *testing.T) {
	for _, mode := range []string{"local update", "peer update"} {
		t.Run(mode, func(t *testing.T) {
			engine, _ := ollamaUpdateFixture(t, "1.1.0", false)
			offer, err := engine.CheckEngineUpdate(t.Context(), "ollama")
			require.NoError(t, err)
			require.NotNil(t, offer)
			require.Equal(t, "managed", offer.InstallType)
			engine.githubReleases["ollama/ollama"].expires = time.Now().Add(-time.Second)
			deadline := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
			transport := engine.client.Transport
			engine.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == latestOllamaReleaseURL {
					return releaseAPIResponse(http.StatusForbidden, http.Header{"Retry-After": {deadline.Format(http.TimeFormat)}}, "")
				}
				return transport.RoundTrip(req)
			})
			if mode == "peer update" {
				server := &controlServer{exec: engine}
				reply := httptest.NewRecorder()
				server.handleUpdate(reply, httptest.NewRequest(http.MethodPost, controlUpdatePath, strings.NewReader(`{"engine":"ollama","opId":"retry-test"}`)))
				frames := decodeFrames(t, reply.Body.String())
				require.NotEmpty(t, frames)
				require.True(t, frames[len(frames)-1].Reported)
				reported := engine.reporter.snapshot()
				require.Len(t, reported, 1)
				assert.Equal(t, deadline.UnixMilli(), reported[0].RetryAt)
				return
			}

			var out bytes.Buffer
			manager := &Manager{exec: engine, codec: NewCodec(&out)}
			id := json.RawMessage("1")
			manager.runOp(t.Context(), &Message{Method: "engine:update", ID: &id, Params: json.RawMessage(`{"engine":"ollama"}`)})
			reply, err := NewCodec(&out).Read()
			require.NoError(t, err)
			require.NotNil(t, reply.Error)
			assert.Equal(t, -32000, reply.Error.Code)
			var data struct {
				RetryAt int64 `json:"retryAt"`
			}
			require.NoError(t, json.Unmarshal(reply.Error.Data, &data))
			assert.Equal(t, deadline.UnixMilli(), data.RetryAt)
		})
	}
}
