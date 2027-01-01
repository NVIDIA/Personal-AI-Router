// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"slices"
	"sort"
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
	// The allowlist is exactly where Strata itself runs. Its desktop app ships
	// for Windows x64, Linux x86-64 and Apple Silicon macOS; its Terminal (the
	// `strata` CLI PAIR drives) additionally runs on Linux ARM64, where there is
	// no desktop app, so PAIR can still offer Strata on those machines. Intel
	// Macs and Windows ARM are not supported by any Strata package, so a host
	// outside this set must not be offered the engine at all.
	assert.Equal(t,
		[]string{"darwin/arm64", "linux/amd64", "linux/arm64", "windows/amd64"},
		sortedPlatformKeys(manifest.Platforms),
		"Strata is offered on exactly the platforms Strata supports")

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
			// `strata launch --stop` with no preset stops every launch the
			// machine has, including one the person started themselves, so
			// both the start and the stop name the preset PAIR owns.
			assert.Equal(t, []string{"{cli}", "launch", "--stop", "--preset", strataManagedPreset},
				platform.Runtime.Stop.Cmd,
				"stop goes through Strata's own CLI, scoped to PAIR's instance")
			assertPresetNamedLaunch(t, platform.Runtime)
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
			assert.Equal(t, []string{"--save-preset"}, platform.Runtime.EditableLaunch.ReservedFlags,
				"the flag that names PAIR's launch cannot be repeated by the user")
			require.NotEmpty(t, platform.Runtime.Start)
			assert.Contains(t, platform.Runtime.Start[0], "--access")
			assert.Contains(t, platform.Runtime.Start[0], "local")

			if strings.HasPrefix(key, "windows/") {
				cli := `%LOCALAPPDATA%\Strata\terminal\current\bin\strata.cmd`
				assert.Equal(t, []string{cli}, platform.Detect,
					"detect is the entry the PowerShell one-liner installer creates")
				assert.Equal(t, cli, platform.Runtime.CLI)
				// Strata's state root is %LOCALAPPDATA%\Strata, its home
				// AppData\Local when LOCALAPPDATA is unset, and
				// STRATA_RUNTIME_DIR replaces the runtime folder outright.
				assert.Equal(t, []string{
					`%LOCALAPPDATA%\Strata\runtime\*.ready.json`,
					`~\AppData\Local\Strata\runtime\*.ready.json`,
					`%STRATA_RUNTIME_DIR%\*.ready.json`,
				}, platform.Runtime.AdoptPortFiles.Globs)
				assert.Equal(t, []string{
					`%LOCALAPPDATA%\Strata\launch`,
					`~\AppData\Local\Strata\launch`,
				}, ii.ConfigDirs)
				assert.Equal(t, []string{
					`%LOCALAPPDATA%\Strata\runtime\*.child.json`,
					`%LOCALAPPDATA%\Strata\runtime\*.ready.json`,
					`~\AppData\Local\Strata\runtime\*.child.json`,
					`~\AppData\Local\Strata\runtime\*.ready.json`,
					`%STRATA_RUNTIME_DIR%\*.child.json`,
					`%STRATA_RUNTIME_DIR%\*.ready.json`,
				}, platform.Runtime.BlockStartFiles.Globs)
				// Only the Windows marker producer records a process
				// creation time, so only Windows declares the field.
				assert.Equal(t, "pid", platform.Runtime.BlockStartFiles.PidField)
				assert.Equal(t, "started", platform.Runtime.BlockStartFiles.StartedField)
			} else {
				// POSIX state root: $XDG_STATE_HOME/strata, or
				// ~/.local/state/strata when that variable is unset;
				// STRATA_RUNTIME_DIR replaces the runtime folder outright.
				assert.Equal(t, "~/.local/bin/strata", platform.Runtime.CLI)
				assert.Equal(t, []string{
					"~/.local/state/strata/launch",
					"$XDG_STATE_HOME/strata/launch",
				}, ii.ConfigDirs)
				assert.Equal(t, []string{
					"~/.local/state/strata/runtime/*.ready.json",
					"$XDG_STATE_HOME/strata/runtime/*.ready.json",
					"$STRATA_RUNTIME_DIR/*.ready.json",
				}, platform.Runtime.AdoptPortFiles.Globs)
				assert.Equal(t, []string{
					"~/.local/state/strata/runtime/*.child.json",
					"~/.local/state/strata/runtime/*.ready.json",
					"$XDG_STATE_HOME/strata/runtime/*.child.json",
					"$XDG_STATE_HOME/strata/runtime/*.ready.json",
					"$STRATA_RUNTIME_DIR/*.child.json",
					"$STRATA_RUNTIME_DIR/*.ready.json",
				}, platform.Runtime.BlockStartFiles.Globs)
				assert.Empty(t, platform.Runtime.BlockStartFiles.PidField,
					"pid_field defaults in code; the manifest states no per-platform name")
				assert.Empty(t, platform.Runtime.BlockStartFiles.StartedField,
					"unix Strata never records a creation time; the contract must not imply one")
				// Strata's macOS state root is the same POSIX rule as Linux
				// ($XDG_STATE_HOME/strata, default ~/.local/state/strata), so the
				// paths above are inherited unchanged.
				if strings.HasPrefix(key, "darwin/") {
					// The macOS desktop app does not put a `strata` on PATH: it
					// carries its own CLI inside the bundle. A Mac with only the
					// app installed must still be detected, and a Terminal install
					// (which does create ~/.local/bin/strata) is the one PAIR prefers.
					assert.Equal(t, []string{
						"~/.local/bin/strata",
						"/Applications/Strata.app/Contents/Resources/control/bin/strata",
					}, platform.Detect,
						"detect covers the Terminal install first, then the app bundle's own CLI")
				}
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
	// The run-config list must carry the file-state filter. A model whose weights
	// were deleted is still listed by Strata, and offering it makes Load a
	// re-download. The desktop parses the same command's raw output and applies
	// the same rule (desktop/src/electron/service-bridge/modular-supervisor.ts
	// parseListModelNames), so this field name is the contract between the two.
	// Pinned here rather than only in the cross-process test, which skips on the
	// CI hosts where Strata ships for neither platform.
	require.NotNil(t, list.Result.Match,
		"Strata's model list must drop rows the engine does not report present")
	assert.Equal(t, "component_status", list.Result.Match.Field)
	assert.Equal(t, []string{"present"}, list.Result.Match.In)

	require.NotNil(t, manifest.Actions["loaded_models"].HTTP)
	assert.Equal(t, "/v1/models", manifest.Actions["loaded_models"].HTTP.Path)

	pull := manifest.Actions["pull_model"]
	require.NotEmpty(t, pull.Cmd)
	assert.Equal(t, []string{"{cli}", "install", "--family", "{family}", "--model", "{model}", "--yes", "--no-start", "--no-browser"}, pull.Cmd,
		"download runs while the engine is down, named by family and quant, and must not start what it fetched")

	_, hasDelete := manifest.Actions["delete_model"]
	assert.False(t, hasDelete,
		"Strata model files live in a user-chosen library; there is no managed delete yet")
}

// sortedPlatformKeys lists a manifest's platform keys in a stable order, so a
// test can pin the whole allowlist at once: adding a platform nobody checked
// and dropping one users depend on both show up as a diff here.
func sortedPlatformKeys(platforms map[string]Platform) []string {
	keys := make([]string, 0, len(platforms))
	for key := range platforms {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// strataManagedPreset is the launch name the bundled manifest gives PAIR's own
// Strata instance. The name has to be on both the start and the stop:
// `strata launch --stop` with no preset stops every launch on the machine,
// including a model the person loaded themselves in a Terminal.
const strataManagedPreset = "pair"

// assertPresetNamedLaunch pins that the name survives both shapes of launch -
// the never-edited one, which is the start template as written, and an edited
// one, assembled from the fixed args plus the managed controls - and that it
// sits in the fixed args, which are the part the editable launch text cannot
// reach.
func assertPresetNamedLaunch(t *testing.T, rt Runtime) {
	t.Helper()
	require.NotNil(t, rt.EditableLaunch, "the launch name rides on the editable policy")
	fixed := rt.EditableLaunch.FixedArgs
	at := slices.Index(fixed, "--save-preset")
	require.GreaterOrEqual(t, at, 0, "PAIR names its launch with --save-preset")
	require.Less(t, at+1, len(fixed), "--save-preset needs its name")
	assert.Equal(t, strataManagedPreset, fixed[at+1])
	require.Greater(t, len(rt.Start[0]), len(fixed), "the start template is longer than the fixed prefix")
	assert.Equal(t, fixed, rt.Start[0][1:len(fixed)+1],
		"the start template must begin with the fixed args, or an edited launch would differ from a default one")
}

// TestStrataManifest_FindsTheDesktopAppInstallThroughItsControlComponent pins
// the front door for a person who installed only Strata's desktop app, which is
// how most people install it: that host has no terminal CLI to detect, so the
// manifest must reach the CLI the app put in its component store, through the
// pointer file the app maintains for it. Without that entry, Strata reports as
// not installed on such a host, and because the status probe is gated on
// installation, the person's running instance is never looked for either.
//
// The pins are the ones a later edit can break silently: that every supported
// platform declares the pointer at all, that the pointer is versionless (the
// folder it names is replaced by the app's own update every few days, so a
// version in a manifest path is a bug waiting for the next release), and that a
// terminal install the person made is still the copy PAIR runs.
func TestStrataManifest_FindsTheDesktopAppInstallThroughItsControlComponent(t *testing.T) {
	reg := NewRegistry()
	require.NoError(t, reg.LoadFS(bundledManifests, "manifests"))
	manifest, ok := reg.Get("strata")
	require.True(t, ok)
	for key, platform := range manifest.Platforms {
		cc := platform.Runtime.CLIComponent
		require.NotNil(t, cc, "strata/%s cannot find a desktop-app install", key)
		// Strata's pointer says which folder is live under a key of its own,
		// and its version key is not that folder's name: a release exists whose
		// version is 9.9.9 while the folder on disk is named for another.
		assert.Equal(t, "folder", cc.FolderField, "strata/%s", key)

		entry, defaultRoot, terminal := "bin/strata", "~/.local/share/strata/components/control/active.json", "~/.local/bin/strata"
		variable := "$STRATA_COMPONENTS_DIR/control/active.json"
		if strings.HasPrefix(key, "windows/") {
			entry = `bin/strata.cmd`
			defaultRoot = `%LOCALAPPDATA%\Strata\components\control\active.json`
			terminal = `%LOCALAPPDATA%\Strata\terminal\current\bin\strata.cmd`
			variable = `%STRATA_COMPONENTS_DIR%\control\active.json`
		}
		assert.Equal(t, entry, cc.Entry, "strata/%s", key)

		require.NotEmpty(t, cc.PointerFiles, "strata/%s", key)
		assert.Equal(t, defaultRoot, cc.PointerFiles[0],
			"strata/%s: the root Strata uses when nothing is configured must be tried first", key)
		assert.Contains(t, cc.PointerFiles, variable,
			"strata/%s: a person who moved Strata's components is found nowhere else", key)
		for _, pointer := range cc.PointerFiles {
			assert.NotRegexp(t, `[0-9]+\.[0-9]+`, pointer,
				"strata/%s pins a component version into %q: that folder is replaced by the next update", key, pointer)
			assert.NotContains(t, pointer, "engine",
				"strata/%s points at the serving engine component, which is not the CLI", key)
		}

		require.NotEmpty(t, platform.Detect, "strata/%s", key)
		assert.Equal(t, terminal, platform.Detect[0],
			"strata/%s: the CLI the person installed themselves must stay the one PAIR runs", key)
	}
}

// TestStrataManifest_DownloadNeverStartsAnInstance pins the installer contract
// PAIR's Download action rests on, which is invisible in the argv's shape:
// Strata's installer treats "install" as "install and run", so left to itself
// it starts the model it just fetched, in the foreground, and opens a browser
// at it. A download that blocks on a server which never ends reports nothing,
// and the instance it leaves serving is one PAIR does not own, answering on the
// engine's default port.
func TestStrataManifest_DownloadNeverStartsAnInstance(t *testing.T) {
	reg := NewRegistry()
	require.NoError(t, reg.LoadFS(bundledManifests, "manifests"))
	manifest, ok := reg.Get("strata")
	require.True(t, ok, "no bundled strata manifest")

	pull, ok := manifest.Actions["pull_model"]
	require.True(t, ok, "the strata manifest declares no pull_model action")
	require.NotEmpty(t, pull.Cmd, "pull_model is not a command action")

	assert.Contains(t, pull.Cmd, "--no-start",
		"a download that also starts the model never finishes reporting and leaves an instance PAIR does not own serving on the engine's default port")
	assert.Contains(t, pull.Cmd, "--no-browser",
		"a download must not open the person's browser")
	// The installer still needs the pair it is fetching, and must take its
	// answers without waiting for a terminal.
	assert.Contains(t, pull.Cmd, "{family}", "pull_model must name the family")
	assert.Contains(t, pull.Cmd, "{model}", "pull_model must name the quantization")
	assert.Contains(t, pull.Cmd, "--yes", "pull_model must not wait on a prompt")
}

// TestStrataManifest_PinsAppHostGatewayProbe pins the app-host block that lets
// PAIR route a GUI-adopted instance through the desktop app's own keyless
// gateway: the argv marker that finds the host process, and the probe that
// proves a candidate port is that host's OpenAI surface (a plain /v1/models
// that answers, not just a listener). Losing either would silently fall back
// to engine-port routing that a keyed GUI instance refuses with 401.
func TestStrataManifest_PinsAppHostGatewayProbe(t *testing.T) {
	reg := NewRegistry()
	require.NoError(t, reg.LoadFS(bundledManifests, "manifests"))
	manifest, ok := reg.Get("strata")
	require.True(t, ok, "no bundled strata manifest")
	for key, platform := range manifest.Platforms {
		t.Run(key, func(t *testing.T) {
			require.NotNil(t, platform.Runtime.AppHost,
				"the desktop app host must be declared so a GUI instance's gateway port is findable")
			assert.Equal(t, "host/server/index.mjs", platform.Runtime.AppHost.ArgvMarker,
				"the marker is the script the Strata desktop app runs; argv matching finds its pid")
			require.NotNil(t, platform.Runtime.AppHost.Probe,
				"the gateway listener is confirmed by probe, never by the port alone")
			assert.Equal(t, "http://127.0.0.1:{port}/v1/models", platform.Runtime.AppHost.Probe.HTTP)
			assert.Equal(t, 200, platform.Runtime.AppHost.Probe.Status)
			require.NotNil(t, platform.Runtime.AppHost.Probe.JSONMatch,
				"the probe must positively identify the OpenAI list shape")
			assert.Equal(t, "object", platform.Runtime.AppHost.Probe.JSONMatch.Field)
			assert.Equal(t, "list", platform.Runtime.AppHost.Probe.JSONMatch.Value)
		})
	}
}

// TestStrataManifest_CachesTheListModelsInventory pins the knob that
// silences the field report of loaded Linux nodes cold-starting the Strata
// CLI every few seconds: this disk inventory changes only on pull/delete,
// so one CLI run per minute plus an immediate re-ask after such an action
// is the whole answer.
func TestStrataManifest_CachesTheListModelsInventory(t *testing.T) {
	reg := NewRegistry()
	require.NoError(t, reg.LoadFS(bundledManifests, "manifests"))
	manifest, ok := reg.Get("strata")
	require.True(t, ok, "no bundled strata manifest")
	require.Equal(t, 60, manifest.Actions["list_models"].CacheTTLSeconds,
		"the downloaded inventory must reuse one CLI run for a minute, not re-spawn per poll")
	assert.Zero(t, manifest.Actions["loaded_models"].CacheTTLSeconds,
		"what the instance serves right now must never be answered from the cache")
}
