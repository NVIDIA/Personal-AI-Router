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

// probeGlobRef is the manifest spelling of a state root a user may or may not
// have set: Strata's runtime markers live under $XDG_STATE_HOME/strata/runtime
// when XDG_STATE_HOME exists and under ~/.local/state/strata/runtime when it
// does not, so both are declared and only one is real on any given machine.
func probeGlobRef() (pattern, name string) {
	if runtime.GOOS == "windows" {
		return `%NVPAIR_TEST_STATE_ROOT%\runtime\*.ready.json`, "NVPAIR_TEST_STATE_ROOT"
	}
	return "$NVPAIR_TEST_STATE_ROOT/runtime/*.ready.json", "NVPAIR_TEST_STATE_ROOT"
}

// TestExpandProbeGlob_AbsentVariableSkipsTheGlob pins that a glob addressed at a
// variable the user did not set is not tried at all. Expanding it anyway would
// leave a pattern rooted at the filesystem root, and a scan of / (or the current
// drive root) on every status probe is not what a state-file probe means.
func TestExpandProbeGlob_AbsentVariableSkipsTheGlob(t *testing.T) {
	pattern, name := probeGlobRef()
	require.Empty(t, os.Getenv(name), "this test needs the variable absent")

	expanded, ok := expandProbeGlob(pattern)

	assert.False(t, ok, "a glob naming an absent variable must be skipped")
	assert.Empty(t, expanded, "a skipped glob has no path to probe")
}

// TestExpandProbeGlob_SetVariableIsUsed proves the same glob works when the user
// did set the variable: an XDG_STATE_HOME user's instances stay visible.
func TestExpandProbeGlob_SetVariableIsUsed(t *testing.T) {
	root := t.TempDir()
	t.Setenv("NVPAIR_TEST_STATE_ROOT", root)
	runtimeDir := filepath.Join(root, "runtime")
	require.NoError(t, os.MkdirAll(runtimeDir, 0o755))
	marker := filepath.Join(runtimeDir, "launch-demo-0123456789abcdef0123456789abcdef.ready.json")
	require.NoError(t, os.WriteFile(marker, []byte(`{"bound_port": 8123}`), 0o644))

	pattern, _ := probeGlobRef()
	expanded, ok := expandProbeGlob(pattern)
	require.True(t, ok, "the variable is set, so the glob describes a real location")

	matches, err := filepath.Glob(expanded)
	require.NoError(t, err)
	assert.Equal(t, []string{marker}, matches,
		"the marker under the user's own state root is found")
}

// TestExpandProbeGlob_PlainPathStillExpands guards the case every manifest glob
// has: no variable at all, a leading ~ for the home directory.
func TestExpandProbeGlob_PlainPathStillExpands(t *testing.T) {
	expanded, ok := expandProbeGlob("~/.local/state/strata/runtime/*.ready.json")
	require.True(t, ok, "a glob with no variable is always worth probing")

	home, err := os.UserHomeDir()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".local/state/strata/runtime/*.ready.json"), expanded)
}
