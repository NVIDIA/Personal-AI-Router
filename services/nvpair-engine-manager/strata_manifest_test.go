// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStrataManifest_DeclaresCommandLifecycleAndGuardedModelOps pins the
// bundled manifest's shape, so a manifest edit cannot quietly drop the
// lifecycle guarantees the Strata wiring relies on: a detached daemon
// stopped by its own CLI, readiness by HTTP health, a launch text PAIR
// may edit only through the reviewed controls, and model operations that
// match what Strata actually offers (no managed delete, no in-process
// unload). The per-platform pins cover the Windows entry: the CLI is the
// strata.cmd the one-line installer creates at a fixed location, and the
// adopt/block paths follow Strata's Windows state root under
// %LOCALAPPDATA%\Strata.
func TestStrataManifest_DeclaresCommandLifecycleAndGuardedModelOps(t *testing.T) {
	reg := NewRegistry()
	require.NoError(t, reg.LoadFS(bundledManifests, "manifests"))
	manifest, ok := reg.Get("strata")
	require.True(t, ok, "no bundled strata manifest")
	require.NotEmpty(t, manifest.Platforms)
	require.Contains(t, manifest.Platforms, "windows/amd64",
		"the terminal install's strata.cmd is Windows-capable, so the manifest must offer it")
	assert.NotContains(t, manifest.Platforms, "windows/arm64",
		"Strata on Windows ARM is unproven; ship amd64 only")

	for key, platform := range manifest.Platforms {
		t.Run(key, func(t *testing.T) {
			assert.Equal(t, "command", platform.Runtime.Mode,
				"strata daemonizes itself; PAIR must not own the process")
			require.NotEmpty(t, platform.Runtime.CLI)
			require.NotEmpty(t, platform.Detect, "the platform needs a detect path")
			assert.Equal(t, platform.Detect[0], platform.Runtime.CLI,
				"detect[0] and {cli} must be the same file")
			require.NotEmpty(t, platform.Runtime.Start, "command mode needs a start command")
			require.NotNil(t, platform.Runtime.Stop)
			assert.Equal(t, []string{"{cli}", "launch", "--stop"}, platform.Runtime.Stop.Cmd,
				"stop goes through Strata's own CLI")
			require.NotNil(t, platform.Runtime.Ready)
			assert.Contains(t, platform.Runtime.Ready.HTTP, "/health",
				"readiness is the server's health endpoint")
			require.NotNil(t, platform.Runtime.Ready.JSONMatch,
				"the ready probe must positively identify Strata by body")
			assert.Equal(t, "service", platform.Runtime.Ready.JSONMatch.Field)
			assert.Equal(t, "strata", platform.Runtime.Ready.JSONMatch.Value)
			require.NotNil(t, platform.Runtime.AdoptPortFiles,
				"PAIR reads Strata's runtime ready files to find instances on any port")
			ii := platform.Runtime.AdoptPortFiles.InstanceInfo
			require.NotNil(t, ii, "Strata's launch config store is declared for external-instance display")
			assert.Equal(t, "launch-", ii.StripPrefix)
			assert.Equal(t, "args_written", ii.ArgsField)
			assert.Equal(t, "model_name", ii.ModelField)
			assert.Equal(t, "bound_port", platform.Runtime.AdoptPortFiles.PortField)
			require.NotNil(t, platform.Runtime.BlockStartFiles,
				"starting while the desktop app or another launcher already serves would collide")
			require.NotNil(t, platform.Runtime.EditableLaunch)
			// Never an API key the health probe could not present. The access
			// kind itself is editable text (local or lan), not a fixed arg.
			assert.Contains(t, platform.Runtime.EditableLaunch.FixedArgs, "--no-api-key")
			require.NotEmpty(t, platform.Runtime.Start)
			assert.Contains(t, platform.Runtime.Start[0], "--access")
			assert.Contains(t, platform.Runtime.Start[0], "local")

			if strings.HasPrefix(key, "windows/") {
				cli := `%LOCALAPPDATA%\Strata\terminal\current\bin\strata.cmd`
				assert.Equal(t, []string{cli}, platform.Detect,
					"detect is the entry the PowerShell one-liner installer creates")
				assert.Equal(t, cli, platform.Runtime.CLI)
				assert.Equal(t, []string{`%LOCALAPPDATA%\Strata\runtime\*.ready.json`},
					platform.Runtime.AdoptPortFiles.Globs)
				assert.Equal(t, `%LOCALAPPDATA%\Strata\launch`, ii.ConfigDir)
				assert.Equal(t, []string{
					`%LOCALAPPDATA%\Strata\runtime\*.child.json`,
					`%LOCALAPPDATA%\Strata\runtime\*.ready.json`,
				}, platform.Runtime.BlockStartFiles.Globs)
				// Only the Windows marker producer records a process
				// creation time, so only Windows declares the field.
				assert.Equal(t, "pid", platform.Runtime.BlockStartFiles.PidField)
				assert.Equal(t, "started", platform.Runtime.BlockStartFiles.StartedField)
			} else {
				assert.Equal(t, "~/.local/bin/strata", platform.Runtime.CLI)
				assert.Equal(t, "~/.local/state/strata/launch", ii.ConfigDir)
				assert.Equal(t, []string{"~/.local/state/strata/runtime/*.ready.json"},
					platform.Runtime.AdoptPortFiles.Globs)
				assert.Equal(t, []string{
					"~/.local/state/strata/runtime/*.child.json",
					"~/.local/state/strata/runtime/*.ready.json",
				}, platform.Runtime.BlockStartFiles.Globs)
				assert.Empty(t, platform.Runtime.BlockStartFiles.PidField,
					"pid_field defaults in code; the manifest states no per-platform name")
				assert.Empty(t, platform.Runtime.BlockStartFiles.StartedField,
					"unix Strata never records a creation time; the contract must not imply one")
			}
		})
	}

	load := manifest.Actions["load_model"]
	require.NotNil(t, load.LaunchModel, "Strata's model is a launch argument")
	assert.Equal(t, "--model", load.LaunchModel.Flag)
	assert.Equal(t, "--family", load.LaunchModel.FamilyFlag,
		"a family/quant id must write both launch flags")

	assert.True(t, manifest.Actions["unload_model"].StopEngine,
		"one model per instance: unload stops it")

	list := manifest.Actions["list_models"]
	assert.Equal(t, []string{"{cli}", "models", "list", "--output", "json"}, list.Cmd)
	require.NotNil(t, list.Result)
	assert.Equal(t, "models", list.Result.Array)
	assert.Equal(t, "id", list.Result.Field)

	require.NotNil(t, manifest.Actions["loaded_models"].HTTP)
	assert.Equal(t, "/v1/models", manifest.Actions["loaded_models"].HTTP.Path)

	pull := manifest.Actions["pull_model"]
	require.NotEmpty(t, pull.Cmd)
	assert.Equal(t, []string{"{cli}", "install", "--family", "{family}", "--model", "{model}", "--yes"}, pull.Cmd,
		"download runs while the engine is down, named by family and quant")

	_, hasDelete := manifest.Actions["delete_model"]
	assert.False(t, hasDelete,
		"Strata model files live in a user-chosen library; there is no managed delete yet")
}
