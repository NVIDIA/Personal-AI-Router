// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func retainedEngineFixture(t *testing.T, engine string) (*Executor, string, int) {
	t.Helper()
	var e *Executor
	var binary string
	if engine == "ollama" {
		e, binary = ollamaUpdateFixture(t, "1.1.0", false)
	} else {
		e, binary = llamaManagedFixture(t, "100")
	}
	t.Cleanup(e.StopAll)
	port, err := freePort()
	require.NoError(t, err)
	e.overrideDir = t.TempDir()
	_, err = e.SetPort(t.Context(), engine, port)
	require.NoError(t, err)
	return e, binary, port
}

func TestUpdateEngine_UpdatesARetainedWindowsListener(t *testing.T) {
	for _, engine := range []string{"ollama", "llamacpp"} {
		t.Run(engine, func(t *testing.T) {
			e, binary, port := retainedEngineFixture(t, engine)
			old := spawnFakeListener(t, binary, port)
			offer, err := e.CheckEngineUpdate(t.Context(), engine)
			require.NoError(t, err)
			require.NotNil(t, offer)
			assert.Equal(t, "managed", offer.InstallType)

			require.NoError(t, e.UpdateEngine(t.Context(), engine))
			next, _, ok := pidOnPort(port)
			require.True(t, ok)
			assert.NotEqual(t, old.Process.Pid, next)
			offer, err = e.CheckEngineUpdate(t.Context(), engine)
			require.NoError(t, err)
			assert.Nil(t, offer)
		})
	}
}

func TestUpdateEngine_ProtectsOtherWindowsInstallations(t *testing.T) {
	for _, engine := range []string{"ollama", "llamacpp"} {
		t.Run(engine, func(t *testing.T) {
			e, binary, port := retainedEngineFixture(t, engine)
			external := filepath.Join(t.TempDir(), filepath.Base(binary))
			copyFile(t, binary, external)
			suffix := ".version"
			if engine == "llamacpp" {
				suffix = ".version-output"
			}
			copyFile(t, binary+suffix, external+suffix)
			process := spawnFakeListener(t, external, port)
			offer, err := e.CheckEngineUpdate(t.Context(), engine)
			require.NoError(t, err)
			require.NotNil(t, offer)
			assert.Equal(t, "external", offer.InstallType)

			require.ErrorContains(t, e.UpdateEngine(t.Context(), engine), "external management")
			assert.True(t, pidAlive(process.Process.Pid))
		})
	}
}

func TestUpdateEngine_ProtectsRetainedListenersModelStore(t *testing.T) {
	for _, engine := range []string{"ollama", "llamacpp"} {
		t.Run(engine, func(t *testing.T) {
			e, binary, port := retainedEngineFixture(t, engine)
			variable := "OLLAMA_MODELS"
			if engine == "llamacpp" {
				variable = "LLAMA_CACHE"
			}
			store := filepath.Join(filepath.Dir(binary), "models")
			require.NoError(t, os.Mkdir(store, 0700))
			previous := os.Getenv(variable)
			t.Setenv(variable, store)
			process := spawnFakeListener(t, binary, port)
			t.Setenv(variable, previous)

			offer, err := e.CheckEngineUpdate(t.Context(), engine)
			require.NoError(t, err)
			require.NotNil(t, offer)
			assert.Equal(t, "external", offer.InstallType)
			require.ErrorContains(t, e.UpdateEngine(t.Context(), engine), "external management")
			assert.True(t, pidAlive(process.Process.Pid))
		})
	}
}
