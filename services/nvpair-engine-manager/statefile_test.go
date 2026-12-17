// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoadedModelsFromStateFiles_NamesOnlyTheInstanceOnThatPort covers the
// fallback for a running engine that will not say what it serves: Strata keeps
// an API key on an instance the person started themselves, so its health
// endpoint answers, GET /v1/models is a 401, and the model is only in the
// runtime record the engine wrote for its own launcher. The records are
// per-instance, so the port decides which one belongs to the engine being
// asked - reporting another instance's model would claim a model nothing on
// this port answers for.
func TestLoadedModelsFromStateFiles_NamesOnlyTheInstanceOnThatPort(t *testing.T) {
	runtimeDir := t.TempDir()
	writeReady := func(name, body string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(runtimeDir, name), []byte(body), 0o644))
	}
	writeReady("app-1-aabb.ready.json", `{"bound_port": 45001, "model_id": "qwen-iq4xs"}`)
	writeReady("launch-my-work-ccdd.ready.json", `{"bound_port": 45002, "model_id": "gyro-fp8"}`)
	// The engine writes these as it starts, so a half-written record is normal
	// and must not cost the report of the instances that did finish writing.
	writeReady("app-2-half-written.ready.json", `{"bound_port": 45003, "model_id": "cut`)
	// A record with no port is not the engine's, and a record of this instance
	// that names no model is a manifest or vendor change worth logging.
	writeReady("no-port.ready.json", `{"model_id": "nowhere"}`)

	e := newTestExecutor(t, stateFileEngineManifest(t, []string{filepath.Join(runtimeDir, "*.ready.json")},
		"model_id", "bound_port"))

	models, ok := e.loadedModelsFromStateFiles("stfile", 45001)
	require.True(t, ok, "a record naming this port must answer")
	assert.Equal(t, []string{"qwen-iq4xs"}, models)

	models, ok = e.loadedModelsFromStateFiles("stfile", 45002)
	require.True(t, ok)
	assert.Equal(t, []string{"gyro-fp8"}, models,
		"the same directory read for another engine must report that engine's model")

	_, ok = e.loadedModelsFromStateFiles("stfile", 45999)
	assert.False(t, ok, "a port no record names is not an engine with a model")

	// Without a port there is nothing to choose a record by, and guessing would
	// be worse than reporting nothing.
	_, ok = e.loadedModelsFromStateFiles("stfile", 0)
	assert.False(t, ok, "an engine whose live port is unknown claims no model")
}

// TestLoadedModelsFromStateFiles_ReadsEveryRootTheManifestNames covers an
// engine with more than one state root (Strata keeps its runtime under
// XDG_STATE_HOME or its own override when either is set) and the same file
// reached through two of them.
func TestLoadedModelsFromStateFiles_ReadsEveryRootTheManifestNames(t *testing.T) {
	kept, moved := t.TempDir(), t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(kept, "app-1-aa.ready.json"),
		[]byte(`{"bound_port": 45010, "model_id": "qwen-q2_0"}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(moved, "pair-bb.ready.json"),
		[]byte(`{"bound_port": 45010, "model_id": "coder-iq1_m"}`), 0o644))

	e := newTestExecutor(t, stateFileEngineManifest(t,
		[]string{
			filepath.Join(kept, "*.ready.json"),
			filepath.Join(moved, "*.ready.json"),
			// Same file again: a record read twice is still one model.
			filepath.Join(moved, "pair-*.ready.json"),
		}, "model_id", "bound_port"))

	models, ok := e.loadedModelsFromStateFiles("stfile", 45010)
	require.True(t, ok)
	assert.Equal(t, []string{"qwen-q2_0", "coder-iq1_m"}, models,
		"every root is read, in the order the manifest lists them, without duplicates")

	// A root the user did not configure is skipped rather than probed: an unset
	// variable would otherwise leave a pattern rooted at the filesystem root.
	_, name := probeGlobRef()
	require.Empty(t, os.Getenv(name), "this test needs the variable absent")
	pattern, _ := probeGlobRef()
	e = newTestExecutor(t, stateFileEngineManifest(t,
		[]string{filepath.Join(moved, "*.ready.json"), pattern}, "model_id", "bound_port"))
	models, ok = e.loadedModelsFromStateFiles("stfile", 45010)
	require.True(t, ok, "an unset root must not break the roots that are set")
	assert.Equal(t, []string{"coder-iq1_m"}, models)

	// The same manifest, with the variable now set: that root is read too.
	t.Setenv(name, moved)
	require.NoError(t, os.MkdirAll(filepath.Join(moved, "runtime"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(moved, "runtime", "pair-cc.ready.json"),
		[]byte(`{"bound_port": 45010, "model_id": "relocated-model"}`), 0o644))
	e = newTestExecutor(t, stateFileEngineManifest(t, []string{pattern}, "model_id", "bound_port"))
	models, ok = e.loadedModelsFromStateFiles("stfile", 45010)
	require.True(t, ok, "the state root the user configured is the one that gets read")
	assert.Equal(t, []string{"relocated-model"}, models)
}

// TestLoadedModelsFromStateFiles_TakesNamesFromTheDeclaredShape pins the two
// other shapes a manifest may declare: a model key nested in the record, and a
// key whose value is a list of names.
func TestLoadedModelsFromStateFiles_TakesNamesFromTheDeclaredShape(t *testing.T) {
	runtimeDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(runtimeDir, "nested.ready.json"),
		[]byte(`{"bound_port": 45020, "model": {"name": "nested-model"}}`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(runtimeDir, "list.ready.json"),
		[]byte(`{"port": 45021, "serving": ["first-model", "second-model"]}`), 0o644))

	e := newTestExecutor(t, stateFileEngineManifest(t,
		[]string{filepath.Join(runtimeDir, "nested*.ready.json")}, "model.name", "bound_port"))
	models, ok := e.loadedModelsFromStateFiles("stfile", 45020)
	require.True(t, ok)
	assert.Equal(t, []string{"nested-model"}, models)

	e = newTestExecutor(t, stateFileEngineManifest(t,
		[]string{filepath.Join(runtimeDir, "list*.ready.json")}, "serving", "port"))
	models, ok = e.loadedModelsFromStateFiles("stfile", 45021)
	require.True(t, ok)
	assert.Equal(t, []string{"first-model", "second-model"}, models,
		"an engine that serves several models records them as a list")
}

// TestLoadedModelFiles_DeclaredShapeIsCheckedAtLoad pins that a state-file
// declaration cannot be half a declaration. PortField is required, not
// optional: an engine with one record per instance otherwise answers for every
// instance on the machine.
func TestLoadedModelFiles_DeclaredShapeIsCheckedAtLoad(t *testing.T) {
	key := runtime.GOOS + "/" + runtime.GOARCH
	platform := func(spec *LoadedModelFiles) *Platform {
		return &Platform{Runtime: Runtime{Bin: "state-file-engine", LoadedModelFiles: spec}}
	}

	err := platform(&LoadedModelFiles{Globs: []string{"*.ready.json"}, Field: "model_id"}).validate(key)
	require.ErrorContains(t, err, "needs both field and port_field",
		"without the port key, another instance's record answers for this engine")

	err = platform(&LoadedModelFiles{Globs: []string{"*.ready.json"}, PortField: "bound_port"}).validate(key)
	require.ErrorContains(t, err, "needs both field and port_field")

	err = platform(&LoadedModelFiles{
		Globs: []string{"["}, PortField: "bound_port", Field: "model_id",
	}).validate(key)
	require.ErrorContains(t, err, "not a valid glob pattern",
		"a malformed glob silently switches the fallback off")

	err = platform(&LoadedModelFiles{
		Globs: []string{" "}, PortField: "bound_port", Field: "model_id",
	}).validate(key)
	require.ErrorContains(t, err, "glob cannot be blank")

	// No globs at all is legal: a user override deep-merges and disables the
	// fallback by replacing the list with [].
	require.NoError(t, platform(&LoadedModelFiles{PortField: "bound_port", Field: "model_id"}).validate(key))
	require.NoError(t, platform(&LoadedModelFiles{
		Globs: []string{"~/.local/state/strata/runtime/*.ready.json"}, PortField: "bound_port", Field: "model_id",
	}).validate(key))
}

// TestStrataManifest_DeclaresItsRuntimeRecordsForTheLoadedModel keeps the
// fallback wired to the vendor's real shape: the same ready files the port
// probe already reads, whose model_id is what the instance answers as.
func TestStrataManifest_DeclaresItsRuntimeRecordsForTheLoadedModel(t *testing.T) {
	reg := loadWithOverrides(t, t.TempDir())
	manifest, ok := reg.Get("strata")
	require.True(t, ok)
	for key, platform := range manifest.Platforms {
		lmf := platform.Runtime.LoadedModelFiles
		require.NotNil(t, lmf, "strata/%s reads no state files", key)
		assert.Equal(t, "model_id", lmf.Field)
		assert.Equal(t, "bound_port", lmf.PortField)
		// Every runtime root the port probe reads must be read for the model
		// too, or an instance found on one of them reports no model.
		require.NotNil(t, platform.Runtime.AdoptPortFiles)
		assert.Equal(t, platform.Runtime.AdoptPortFiles.Globs, lmf.Globs,
			"strata/%s reads the model from different files than it finds the port in", key)
	}
}

// stateFileEngineManifest builds the smallest manifest whose engine declares
// state files to read its served model from.
func stateFileEngineManifest(t *testing.T, globs []string, field, portField string) *Manifest {
	t.Helper()
	missing := filepath.Join(t.TempDir(), "nvpair-state-file-absent"+exeExt())
	return &Manifest{
		Engine: "stfile", DisplayName: "State File Engine", ManifestVersion: 1,
		Platforms: map[string]Platform{
			runtime.GOOS + "/" + runtime.GOARCH: {
				Detect: []string{missing},
				Runtime: Runtime{
					Bin: missing, Port: 45999,
					LoadedModelFiles: &LoadedModelFiles{Globs: globs, Field: field, PortField: portField},
				},
			},
		},
	}
}
