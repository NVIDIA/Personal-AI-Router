// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"io"
	"net/http"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/httpcon/testclient"
)

func bundledTensorFold(t *testing.T) *Manifest {
	t.Helper()
	reg := NewRegistry()
	require.NoError(t, reg.LoadFS(bundledManifests, "manifests"))
	m, ok := reg.Get("tensorfold")
	require.True(t, ok, "tensorfold manifest not loaded")
	return m
}

// A server already listening on TensorFold's port is adopted only when its
// health answer is TensorFold's, so the readiness probe is what keeps PAIR from
// adopting another engine's server. TensorFold's /health carries "status":"ok"
// with or without API keys; vLLM's /health answers 200 with an empty body.
func TestTensorFoldReadiness_IdentifiesOnlyATensorFoldServer(t *testing.T) {
	m := bundledTensorFold(t)
	test := func(name string, status int, body string, want bool) {
		t.Helper()
		for key, p := range m.Platforms {
			t.Run(name+"/"+key, func(t *testing.T) {
				client, _ := testclient.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, "/health", r.URL.Path, "probe path")
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(status)
					_, err := io.WriteString(w, body)
					assert.NoError(t, err, "write probe response")
				}))
				ex := &Executor{client: client}
				require.NotNil(t, p.Runtime.Ready, "readiness probe")
				require.NotNil(t, p.Runtime.Health, "health probe")
				assert.Equal(t, want, ex.probe(context.Background(), p.Runtime.Ready, 1), "readiness")
				assert.Equal(t, want, ex.probe(context.Background(), p.Runtime.Health, 1), "health")
			})
		}
	}

	test("server without keys", http.StatusOK, `{"status": "ok", "model": "GLM-5.3-Flash-EXL3", "model_ids": ["GLM-5.3-Flash-EXL3"], "max_batch_size": 8, "warming": false, "version": "1.3.7", "backend": "cuda"}`, true)
	test("server with keys", http.StatusOK, `{"status": "ok"}`, true)
	test("engine reporting unhealthy", http.StatusServiceUnavailable, `{"status": "unavailable"}`, false)
	test("vLLM health", http.StatusOK, ``, false)
	test("other JSON service", http.StatusOK, `{"ok": true}`, false)
}

// TensorFold serves one model per process, chosen by a positional launch
// argument, and the first version manages no downloads. It advertises only the
// names its running server answers for, and offers no model operation the
// engine manager would have to fake.
func TestTensorFoldManifest_AdvertisesOnlyTheServedModel(t *testing.T) {
	m := bundledTensorFold(t)
	assert.Equal(t, advertisedModelsLoaded, m.AdvertisedModels, "advertised models")

	loaded, ok := m.Actions["loaded_models"]
	require.True(t, ok, "loaded_models action")
	require.NotNil(t, loaded.HTTP, "loaded_models reads the server")
	assert.Equal(t, http.MethodGet, loaded.HTTP.Method, "loaded_models method")
	assert.Equal(t, "/v1/models", loaded.HTTP.Path, "loaded_models path")
	require.NotNil(t, loaded.Result, "loaded_models result")
	assert.Equal(t, "data", loaded.Result.Array, "loaded_models array")
	assert.Equal(t, "id", loaded.Result.Field, "loaded_models field")

	names := make([]string, 0, len(m.Actions))
	for name := range m.Actions {
		names = append(names, name)
	}
	slices.Sort(names)
	assert.Equal(t, []string{"loaded_models"}, names, "model operations TensorFold declares")
}

// The release archives TensorFold publishes are for Linux on arm64 and x86_64
// and for Apple Silicon. Windows builds are compiled from source, so a Windows
// node lists no TensorFold engine of its own and still routes to a peer's.
func TestTensorFoldManifest_InstallsThePinnedReleaseArchives(t *testing.T) {
	m := bundledTensorFold(t)
	keys := make([]string, 0, len(m.Platforms))
	for key, p := range m.Platforms {
		keys = append(keys, key)
		require.NotNil(t, p.Install, "%s: install", key)
		require.NotNil(t, p.Install.Fetch, "%s: install fetch", key)
		assert.Regexp(t, `^https://github\.com/ashhart/TensorFold/releases/download/v[0-9.]+/tensorfold-[0-9.]+-[a-z0-9_-]+\.tar\.gz$`, p.Install.Fetch.URL, "%s: release URL", key)
		assert.Len(t, p.Install.Fetch.SHA256, 64, "%s: pinned checksum", key)
		assert.Equal(t, "{install_dir}/bin/tensorfold-native", p.Runtime.Bin, "%s: binary", key)
		assert.Equal(t, []string{"serve", "--host", "{host}", "--port", "{port}"}, p.Runtime.Args, "%s: args", key)
	}
	slices.Sort(keys)
	assert.Equal(t, []string{"darwin/arm64", "linux/amd64", "linux/arm64"}, keys, "platforms")
}
