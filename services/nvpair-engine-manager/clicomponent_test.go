// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeStrataComponent lays out a component store the way an engine that keeps
// several versions of its own CLI lays it out: a pointer file naming the live
// folder, and that folder holding the tool. An empty entry writes the folder
// without the tool, which is what a half-finished update looks like. The
// pointer's contents are Strata's real shape, including the version key PAIR
// must not use as the folder name.
func writeStrataComponent(t *testing.T, root, pointerRel, folder, entry string) string {
	t.Helper()
	pointer := filepath.Join(root, filepath.FromSlash(pointerRel))
	require.NoError(t, os.MkdirAll(filepath.Dir(pointer), 0o755))
	body := `{"version": "0.1.75.1", "folder": ` + strconv.Quote(folder) + `, "sha256": "` + strings.Repeat("0", 64) + `"}`
	require.NoError(t, os.WriteFile(pointer, []byte(body), 0o644))
	if entry != "" {
		bin := filepath.Join(filepath.Dir(pointer), filepath.FromSlash(folder), filepath.FromSlash(entry))
		require.NoError(t, os.MkdirAll(filepath.Dir(bin), 0o755))
		require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755))
	}
	return pointer
}

func componentSpec(pointers ...string) *CLIComponent {
	return &CLIComponent{
		PointerFiles: pointers,
		FolderField:  "folder",
		Entry:        "bin/strata",
	}
}

// TestResolveCLIComponent_EntersTheFolderTheEngineNames pins the reason the
// mechanism exists: the folder is named for a version that changes with every
// update, so the manifest cannot name it and the engine's own pointer can.
func TestResolveCLIComponent_EntersTheFolderTheEngineNames(t *testing.T) {
	root := t.TempDir()
	pointer := writeStrataComponent(t, root, "control/active.json", "0.1.75.1", "bin/strata")

	cli := resolveCLIComponent(componentSpec(pointer), nil)

	assert.Equal(t, filepath.Join(filepath.Dir(pointer), "0.1.75.1", "bin", "strata"), cli)
}

// TestResolveCLIComponent_UsesTheFirstPointerThatResolves pins that the
// manifest's order is a preference, not a set: the roots are tried in turn and
// the first one holding a whole component decides, so a store the person chose
// ahead of the default one is the one PAIR runs.
func TestResolveCLIComponent_UsesTheFirstPointerThatResolves(t *testing.T) {
	chosen := t.TempDir()
	defaultRoot := t.TempDir()
	first := writeStrataComponent(t, chosen, "control/active.json", "0.1.75.1", "bin/strata")
	second := writeStrataComponent(t, defaultRoot, "control/active.json", "0.1.74.0", "bin/strata")

	assert.Equal(t, filepath.Join(filepath.Dir(first), "0.1.75.1", "bin", "strata"),
		resolveCLIComponent(componentSpec(first, second), nil))
	assert.Equal(t, filepath.Join(filepath.Dir(second), "0.1.74.0", "bin", "strata"),
		resolveCLIComponent(componentSpec(filepath.Join(defaultRoot, "missing", "active.json"), second), nil),
		"a root that is not there is passed over for the one that is")
}

// TestResolveCLIComponent_RefusesAFolderOutsideThePointerFolder pins the one
// dangerous degree of freedom: the resolved path is one PAIR then executes, so
// a pointer may only name a plain folder beside itself. The tool is written
// inside the rejected folder as well, so what fails here is the name and not
// the file.
func TestResolveCLIComponent_RefusesAFolderOutsideThePointerFolder(t *testing.T) {
	for _, folder := range []string{"", ".", "..", "../elsewhere", "0.1.75.1/../../elsewhere", "/abs", "0.1.75 1", " control"} {
		t.Run("folder_"+strconv.Quote(folder), func(t *testing.T) {
			root := t.TempDir()
			pointer := writeStrataComponent(t, root, "control/active.json", folder, "bin/strata")
			require.FileExists(t, filepath.Join(filepath.Dir(pointer), filepath.FromSlash(folder), "bin", "strata"),
				"the tool is written where joining the name naively would look, so only the name can be the reason")

			assert.Empty(t, resolveCLIComponent(componentSpec(pointer), nil))
		})
	}
}

// TestResolveCLIComponent_ResolvesNothingWhileTheEngineWritesTheFolder covers
// the moment an update is in flight: the pointer already names the new folder,
// and the tool is not in it yet. Resolving to no CLI reports the engine as not
// installed, which is the truth for those seconds; resolving to the folder
// anyway would make every later command fail on a missing file.
func TestResolveCLIComponent_ResolvesNothingWhileTheEngineWritesTheFolder(t *testing.T) {
	root := t.TempDir()
	pointer := writeStrataComponent(t, root, "control/active.json", "0.1.75.1", "")

	assert.Empty(t, resolveCLIComponent(componentSpec(pointer), nil))
}

// TestResolveCLIComponent_ResolvesNothingFromAnUnusablePointer pins the files
// that are not pointers: a pointer is written in place, so PAIR must treat
// anything it cannot read as no answer rather than as a broken install.
func TestResolveCLIComponent_ResolvesNothingFromAnUnusablePointer(t *testing.T) {
	for name, body := range map[string]string{
		"half-written":        `{"version": "0.1.75.1", "fold`,
		"not_an_object":       `["0.1.75.1"]`,
		"no_folder_key":       `{"version": "0.1.75.1"}`,
		"folder_not_a_string": `{"folder": 75}`,
		"empty":               ``,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			// Lay out a whole component first, then replace its pointer: these
			// cases must fail on the file, not on a missing tool.
			pointer := writeStrataComponent(t, root, "control/active.json", "0.1.75.1", "bin/strata")
			require.NoError(t, os.WriteFile(pointer, []byte(body), 0o644))
			require.FileExists(t, filepath.Join(filepath.Dir(pointer), "0.1.75.1", "bin", "strata"))

			assert.Empty(t, resolveCLIComponent(componentSpec(pointer), nil))
		})
	}
}

// TestResolveCLIComponent_SkipsARootTheEnvironmentDoesNotSet pins the roots a
// manifest lists for one engine: the one whose variable the person did not set
// is passed over, not expanded into a path rooted at the filesystem root.
func TestResolveCLIComponent_SkipsARootTheEnvironmentDoesNotSet(t *testing.T) {
	const variable = "NVPAIR_TEST_COMPONENTS_DIR"
	pointerRel := "control/active.json"

	// A manifest names a root in the environment syntax its operating system
	// reads, and expandProbeGlob honors only the running system's: %VAR% on
	// Windows, $VAR elsewhere, and each is literal text on the other. Spelled for
	// the wrong host, both cases below pass for a rule this host never exercised.
	declaredPointer := "$" + variable + "/" + pointerRel
	if runtime.GOOS == "windows" {
		declaredPointer = "%" + variable + "%\\" + filepath.FromSlash(pointerRel)
	}

	t.Run("root the person did not set resolves nothing", func(t *testing.T) {
		t.Setenv(variable, "")
		assert.Empty(t, resolveCLIComponent(componentSpec(declaredPointer), nil),
			"an unset root must not become a path rooted at the filesystem root")
	})

	t.Run("root set resolves the component under it", func(t *testing.T) {
		root := t.TempDir()
		pointer := writeStrataComponent(t, root, pointerRel, "0.1.75.1", "bin/strata")
		t.Setenv(variable, root)

		assert.Equal(t, filepath.Join(filepath.Dir(pointer), "0.1.75.1", "bin", "strata"),
			resolveCLIComponent(componentSpec(declaredPointer), nil))
	})
}

// componentEngineState builds the state detection reads: a command-mode engine
// whose declared detect path is the terminal install, which this host may or
// may not have.
func componentEngineState(t *testing.T, detect []string, cc *CLIComponent) *engineState {
	t.Helper()
	return &engineState{
		installDir: t.TempDir(),
		plat: &Platform{
			Detect:  detect,
			Runtime: Runtime{Mode: "command", CLI: filepath.Join(t.TempDir(), "strata"), CLIComponent: cc},
		},
	}
}

// TestDetectPath_FindsTheEngineThroughItsComponentPointer is the bug this
// fixes: a desktop-app install has no terminal CLI to detect, so without the
// pointer the engine reads as not installed and its running instance is never
// even looked for.
func TestDetectPath_FindsTheEngineThroughItsComponentPointer(t *testing.T) {
	root := t.TempDir()
	pointer := writeStrataComponent(t, root, "control/active.json", "0.1.75.1", "bin/strata")
	want := filepath.Join(filepath.Dir(pointer), "0.1.75.1", "bin", "strata")

	st := componentEngineState(t, []string{filepath.Join(root, "terminal", "current", "bin", "strata")},
		componentSpec(pointer))

	installed, binPath := detectPath(st)
	require.True(t, installed, "an engine whose own record names a working CLI is installed")
	assert.Equal(t, want, binPath, "and that is the copy every later command runs")
}

// TestDetectPath_RunsTheInstallDetectionFoundRatherThanTheComponent keeps the
// component copy a fallback: a person who installed the terminal CLI themselves
// is served by it, even though a newer component sits in the app's store.
func TestDetectPath_RunsTheInstallDetectionFoundRatherThanTheComponent(t *testing.T) {
	root := t.TempDir()
	terminal := filepath.Join(root, "terminal", "current", "bin", "strata")
	require.NoError(t, os.MkdirAll(filepath.Dir(terminal), 0o755))
	require.NoError(t, os.WriteFile(terminal, []byte("#!/bin/sh\n"), 0o755))
	pointer := writeStrataComponent(t, root, "control/active.json", "0.1.75.1", "bin/strata")

	st := componentEngineState(t, []string{terminal}, componentSpec(pointer))

	installed, binPath := detectPath(st)
	require.True(t, installed)
	assert.Equal(t, terminal, binPath)
}

// TestCLIComponent_DeclaredShapeIsCheckedAtLoad pins that a half-declared
// component cannot be loaded: FolderField selects the folder PAIR executes
// inside, so a manifest that omits it is not asking for a default.
func TestCLIComponent_DeclaredShapeIsCheckedAtLoad(t *testing.T) {
	key := runtime.GOOS + "/" + runtime.GOARCH
	declare := func(runtimeSpec Runtime) *Platform { return &Platform{Runtime: runtimeSpec} }
	command := func(cc *CLIComponent) Runtime {
		return Runtime{
			Mode:         "command",
			CLI:          "/usr/local/bin/strata",
			Start:        [][]string{{"{cli}", "launch", "--port", "{port}"}},
			CLIComponent: cc,
		}
	}

	err := declare(Runtime{Bin: "strata", CLIComponent: componentSpec("store/control/active.json")}).validate(key)
	require.ErrorContains(t, err, `needs runtime.mode "command" with a cli`,
		"the resolved path is what {cli} becomes, so it only means something in command mode")

	err = declare(command(&CLIComponent{PointerFiles: []string{"store/control/active.json"}, Entry: "bin/strata"})).validate(key)
	require.ErrorContains(t, err, "needs both folder_field and entry")

	err = declare(command(&CLIComponent{PointerFiles: []string{"store/control/active.json"}, FolderField: "folder"})).validate(key)
	require.ErrorContains(t, err, "needs both folder_field and entry")

	err = declare(command(&CLIComponent{
		PointerFiles: []string{"store/control/active.json", " "}, FolderField: "folder", Entry: "bin/strata",
	})).validate(key)
	require.ErrorContains(t, err, "pointer_files cannot be blank")

	// No pointers at all is legal like the siblings: a user override
	// deep-merges and disables the resolution by replacing the list with [].
	require.NoError(t, declare(command(&CLIComponent{FolderField: "folder", Entry: "bin/strata"})).validate(key))
	require.NoError(t, declare(command(componentSpec("store/control/active.json"))).validate(key))
}
