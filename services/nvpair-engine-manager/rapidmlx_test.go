// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func rapidMLXManifest(t *testing.T) (*Manifest, Platform) {
	t.Helper()
	reg := NewRegistry()
	require.NoError(t, reg.LoadFS(bundledManifests, "manifests"))
	manifest, ok := reg.Get("rapidmlx")
	require.True(t, ok)
	platform, ok := manifest.PlatformFor("darwin", "arm64")
	require.True(t, ok)
	return manifest, *platform
}

func TestRapidMLXManifest_DetectsExistingAppleSiliconInstalls(t *testing.T) {
	manifest, platform := rapidMLXManifest(t)

	assert.Len(t, manifest.Platforms, 1)
	assert.Equal(t, []string{"/opt/homebrew/bin/rapid-mlx", "~/.local/bin/rapid-mlx"}, platform.Detect)
	assert.Nil(t, platform.Install)
	assert.Equal(t, 8011, platform.Runtime.Port)
}

func TestRapidMLXStart_LaunchesWithTheInheritedPositionalModel(t *testing.T) {
	manifest, platform := rapidMLXManifest(t)
	port, err := freePort()
	require.NoError(t, err)
	startLog := filepath.Join(t.TempDir(), "starts.jsonl")
	platform.Detect = []string{fakeEngineBin}
	platform.Runtime.Port = port
	platform.Runtime.Ready.TimeoutS = 10
	platform.Runtime.Env = map[string]string{"FAKE_ADDR": "{host}:{port}", "FAKE_START_LOG": startLog}
	platform.Runtime.Args = []string{"serve", "org/default-model", "--host", "{host}", "--port", "{port}"}
	require.Nil(t, platform.Runtime.LaunchArgs)
	manifest.Platforms[runtime.GOOS+"/"+runtime.GOARCH] = platform
	e := newTestExecutor(t, manifest)
	t.Cleanup(func() { assert.NoError(t, e.Stop(manifest.Engine)) })

	require.NoError(t, e.Start(t.Context(), manifest.Engine))

	status, err := e.Status(manifest.Engine)
	require.NoError(t, err)
	assert.False(t, status.AwaitingModel)
	require.True(t, status.Running)
	log, err := os.ReadFile(startLog)
	require.NoError(t, err)
	var args []string
	require.NoError(t, json.Unmarshal(log, &args))
	assert.Equal(t, []string{"serve", "org/default-model", "--host", "127.0.0.1", "--port", strconv.Itoa(port)}, args)
}

func TestRapidMLXLoadModel_PassesTheModelImmediatelyAfterServe(t *testing.T) {
	manifest, platform := rapidMLXManifest(t)
	port, err := freePort()
	require.NoError(t, err)
	startLog := filepath.Join(t.TempDir(), "starts.jsonl")
	platform.Detect = []string{fakeEngineBin}
	platform.Runtime.Port = port
	platform.Runtime.Ready.TimeoutS = 10
	platform.Runtime.Env = map[string]string{"FAKE_ADDR": "{host}:{port}", "FAKE_START_LOG": startLog}
	manifest.Platforms[runtime.GOOS+"/"+runtime.GOARCH] = platform
	e := newTestExecutor(t, manifest)
	e.overrideDir = t.TempDir()
	t.Cleanup(func() { assert.NoError(t, e.Stop(manifest.Engine)) })

	require.NoError(t, e.Start(t.Context(), manifest.Engine))
	status, err := e.Status(manifest.Engine)
	require.NoError(t, err)
	assert.True(t, status.AwaitingModel)
	assert.NoFileExists(t, startLog)

	_, err = e.Action(t.Context(), manifest.Engine, "load_model", json.RawMessage(`{"model":"mlx-community/Qwen3.5-4B-MLX-4bit"}`))
	require.NoError(t, err)
	_, err = e.Action(t.Context(), manifest.Engine, "load_model", json.RawMessage(`{"model":"second-alias"}`))
	require.NoError(t, err)

	log, err := os.Open(startLog)
	require.NoError(t, err)
	defer log.Close()
	decoder := json.NewDecoder(log)
	for _, model := range []string{"mlx-community/Qwen3.5-4B-MLX-4bit", "second-alias"} {
		var args []string
		require.NoError(t, decoder.Decode(&args))
		assert.Equal(t, []string{"serve", model, "--host", "127.0.0.1", "--port", strconv.Itoa(port)}, args)
		t.Logf("launch argv: %q", args)
	}
}
