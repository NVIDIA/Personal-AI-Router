// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"nvpair-shared/clustertrust"
	"nvpair-shared/clustertrusttest"
)

func TestRemoteUnload_WaitsForTerminalLlamaStatusWhenRequested(t *testing.T) {
	var resident atomic.Bool
	var releaseRequested atomic.Bool
	var probesAfterUnload atomic.Int32
	var statusUnavailable atomic.Bool
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/load":
			resident.Store(true)
			w.Write([]byte("{}"))
		case "/unload":
			releaseRequested.Store(true)
			w.Write([]byte("{}"))
		case "/models":
			if statusUnavailable.Load() {
				http.Error(w, "model status unavailable", http.StatusServiceUnavailable)
				return
			}
			status := "unloaded"
			if resident.Load() {
				status = "loaded"
			}
			if releaseRequested.Load() {
				switch probesAfterUnload.Add(1) {
				case 1:
					status = "loading"
				case 2:
					status = "sleeping"
				default:
					status = "unloaded"
				}
			}
			fmt.Fprintf(w, `{"data":[{"id":"sample","status":{"value":%q}}]}`, status)
		default:
			w.Write([]byte("{}"))
		}
	}))
	t.Cleanup(fake.Close)

	manifest := testEngineManifest(fakeEngineBin)
	manifest.Engine = "llamacpp"
	manifest.Actions["load_model"] = Action{HTTP: &ActionHTTP{Method: http.MethodPost, Path: "/load"}}
	manifest.Actions["unload_model"] = Action{HTTP: &ActionHTTP{Method: http.MethodPost, Path: "/unload"}}
	manifest.Actions["list_models"] = Action{HTTP: &ActionHTTP{Method: http.MethodGet, Path: "/models"}}
	exec := newTestExecutor(t, manifest)
	state, err := exec.state("llamacpp")
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(fake.Listener.Addr().String())
	require.NoError(t, err)
	state.port, err = strconv.Atoi(port)
	require.NoError(t, err)
	state.running = true

	caller, target := t.TempDir(), t.TempDir()
	const callerID = "594c103f-2c6e-44c3-88ab-059f031e0c1a"
	const targetID = "42aefbae-01d2-4fd9-81f7-da7d823d689e"
	clustertrusttest.Join(t, caller, "test", callerID)
	clustertrusttest.Join(t, target, "test", targetID)
	writePinFromCert(t, caller, targetID, filepath.Join(target, "node.crt"))
	writePinFromCert(t, target, callerID, filepath.Join(caller, "node.crt"))

	mesh := clustertrust.Open(target)
	control := httptest.NewUnstartedServer((&controlServer{mesh: mesh, exec: exec}).mux())
	control.TLS = mesh.ServerTLSConfig()
	control.StartTLS()
	t.Cleanup(control.Close)
	tlsConfig, ok := clustertrust.Open(caller).ClientTLSConfig(targetID)
	require.True(t, ok)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsConfig}}
	t.Cleanup(client.CloseIdleConnections)
	action := func(path string) {
		t.Helper()
		response, err := client.Post(control.URL+path, "application/json", strings.NewReader(`{"engine":"llamacpp","model":"sample"}`))
		require.NoError(t, err)
		defer response.Body.Close()
		require.Equal(t, http.StatusOK, response.StatusCode)
	}
	action(controlLoadPath)
	action(controlUnloadPath)
	require.True(t, releaseRequested.Load())
	require.Zero(t, probesAfterUnload.Load(), "ordinary unload returns on acknowledgment")

	releaseRequested.Store(false)
	action(controlUnloadPath + "?wait=true")
	require.EqualValues(t, 3, probesAfterUnload.Load(), "only an explicit terminal state confirms eviction")

	releaseRequested.Store(false)
	reply, err := client.Post(control.URL+controlUnloadPath+"?wait=invalid", "application/json",
		strings.NewReader(`{"engine":"llamacpp","model":"sample"}`))
	require.NoError(t, err)
	defer reply.Body.Close()
	require.Equal(t, http.StatusBadRequest, reply.StatusCode)
	require.False(t, releaseRequested.Load())

	statusUnavailable.Store(true)
	reply, err = client.Post(control.URL+controlUnloadPath+"?wait=true", "application/json",
		strings.NewReader(`{"engine":"llamacpp","model":"sample"}`))
	require.NoError(t, err)
	defer reply.Body.Close()
	require.Equal(t, http.StatusBadGateway, reply.StatusCode)
	require.False(t, releaseRequested.Load(), "check the status before asking the engine to unload")
}

func TestWaitForLlamaEviction_StopsWhenCallerCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	exec := newTestExecutor(t, &Manifest{Engine: "llamacpp"})
	require.ErrorIs(t, exec.waitForLlamaEviction(ctx, "sample"), context.Canceled)
}
