// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// commandModeCLIManifest builds a Strata-shaped manifest whose detect list puts
// PAIR's managed copy first and a user's own install second, while {cli} is
// spelled with the managed path. The pair exists to pin which one runs.
func commandModeCLIManifest(hostKey, managed, userInstall string) *Manifest {
	return &Manifest{
		Engine:          "strata",
		DisplayName:     "Strata",
		ManifestVersion: 1,
		Platforms: map[string]Platform{
			hostKey: {
				Detect: []string{managed, userInstall},
				Runtime: Runtime{
					Mode: "command",
					CLI:  managed,
					Start: [][]string{
						{"{cli}", "launch", "--yes", "--no-tui", "--port", "{port}"},
					},
					Stop: &StopSpec{Cmd: []string{"{cli}", "launch", "--stop"}, GraceS: 1},
					Port: 8123,
					Ready: &Probe{
						HTTP:      "http://127.0.0.1:{port}/health",
						Status:    200,
						TimeoutS:  5,
						JSONMatch: &ProbeJSONMatch{Field: "service", Value: "strata"},
					},
				},
			},
		},
		Actions: map[string]Action{
			"list_models": {Cmd: []string{"{cli}", "models", "list", "--output", "json"}},
			"describe":    {Cmd: []string{"{cli}", "describe", "{name}"}},
		},
	}
}

// TestResolvedCLI_RunsTheInstallDetectionFound pins the rule that a
// command-mode engine is driven through the CLI detection actually found, the
// way a process-mode engine is launched from the binary detection found. The
// manifest's own path is only the answer before anything was detected.
func TestResolvedCLI_RunsTheInstallDetectionFound(t *testing.T) {
	hostKey := runtime.GOOS + "/" + runtime.GOARCH
	dir := t.TempDir()
	managed := filepath.Join(dir, "managed", "strata")
	userInstall := filepath.Join(dir, "user", "strata")
	require.NoError(t, os.MkdirAll(filepath.Dir(userInstall), 0o755))
	require.NoError(t, os.WriteFile(userInstall, []byte(recordScript), 0o755))

	e := newTestExecutor(t, commandModeCLIManifest(hostKey, managed, userInstall))
	st, err := e.state("strata")
	require.NoError(t, err)

	t.Run("nothing detected yet: the manifest's own CLI", func(t *testing.T) {
		assert.Equal(t, managed, st.resolvedCLI(st.plat.Runtime),
			"before a Detect has found an install, the manifest path is all there is")
	})

	found, err := e.Detect("strata")
	require.NoError(t, err)
	require.True(t, found, "the user's install should make the engine installed")

	t.Run("detection found the second path: that copy is the CLI", func(t *testing.T) {
		assert.Equal(t, userInstall, st.resolvedCLI(st.plat.Runtime),
			"detect[0] is missing, so the engine must be driven through the copy that exists")
	})

	t.Run("every assembled command addresses the same copy", func(t *testing.T) {
		launch, err := launchForState(st, 8123, false)
		require.NoError(t, err)
		require.NotEmpty(t, launch.Args, "the start command is assembled from {cli}")
		assert.Equal(t, userInstall, launch.Bin, "start")
		assert.NotContains(t, strings.Join(launch.Args, " "), managed,
			"no argument should still name the install that is not there")
	})
}

// TestCLIActions_RunTheDetectedCLI drives the two paths that exec the CLI - a
// cmd action and the command-mode stop - and records the argv each one ran.
func TestCLIActions_RunTheDetectedCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this recorder is a POSIX shell script; the Windows .cmd mechanics are pinned by TestExecCommandSpawnsBatchFileArgv0")
	}
	hostKey := runtime.GOOS + "/" + runtime.GOARCH
	dir := t.TempDir()
	managed := filepath.Join(dir, "managed", "strata")
	userInstall := filepath.Join(dir, "user", "strata")
	record := filepath.Join(dir, "argv.log")
	require.NoError(t, os.MkdirAll(filepath.Dir(userInstall), 0o755))
	script := strings.Replace(recordScript, "@RECORD@", record, 1)
	require.NoError(t, os.WriteFile(userInstall, []byte(script), 0o755))

	m := commandModeCLIManifest(hostKey, managed, userInstall)
	e := newTestExecutor(t, m)
	st, err := e.state("strata")
	require.NoError(t, err)
	st.lockOperation()
	defer st.unlockOperation()

	found, err := e.Detect("strata")
	require.NoError(t, err)
	require.True(t, found, "the user's install should make the engine installed")

	t.Run("a cmd action runs the detected copy", func(t *testing.T) {
		_, err := e.runCmdAction(t.Context(), st, m.Actions["list_models"], 8123, nil)
		require.NoError(t, err)
		assert.Equal(t, userInstall, firstLoggedArgv(t, record),
			"the action's {cli} must be the install detection found")
	})

	t.Run("params arrive as written", func(t *testing.T) {
		// The variable exists, so this fails loudly if a parameter value is ever
		// env-expanded, and the braces fail if a parameter is passed through the
		// placeholder substitution a second time.
		t.Setenv("NVPAIR_TEST_PARAM_SENTINEL", "/expanded")
		require.NoError(t, os.Remove(record))
		params := json.RawMessage(`{"name":"$NVPAIR_TEST_PARAM_SENTINEL %NVPAIR_TEST_PARAM_SENTINEL% {bin} {cli}",` +
			`"cli":"/evil/cli","bin":"/evil/bin","port":"9"}`)
		_, err := e.runCmdAction(t.Context(), st, m.Actions["describe"], 8123, params)
		require.NoError(t, err)
		line := loggedArgvLine(t, record)
		assert.Equal(t, userInstall, strings.Fields(line)[0],
			"a parameter named cli or bin must not choose the executable: %s", line)
		assert.Contains(t, line, "$NVPAIR_TEST_PARAM_SENTINEL %NVPAIR_TEST_PARAM_SENTINEL% {bin} {cli}",
			"a parameter value must reach the engine exactly as given, not expanded: %s", line)
		assert.NotContains(t, line, "/expanded", "an environment variable was expanded into a parameter value")
	})

	t.Run("stop runs the detected copy", func(t *testing.T) {
		require.NoError(t, os.Remove(record))
		require.NoError(t, e.runCommandStop(st, "strata", st.plat.Runtime, 8123))
		assert.Equal(t, userInstall, firstLoggedArgv(t, record),
			"stop must reach the running install through the same CLI the engine was started with")
	})
}

// recordScript is a stand-in CLI: it appends its argv to @RECORD@ and succeeds.
const recordScript = "#!/bin/sh\necho \"$0 $*\" >> '@RECORD@'\nexit 0\n"

func firstLoggedArgv(t *testing.T, record string) string {
	t.Helper()
	return strings.Fields(loggedArgvLine(t, record))[0]
}

// loggedArgvLine returns what the stand-in CLI was actually executed with, as
// one line: the point of these tests is the argv, so they read the recorder
// rather than trust the assembly.
func loggedArgvLine(t *testing.T, record string) string {
	t.Helper()
	data, err := os.ReadFile(record)
	require.NoError(t, err, "the stand-in CLI did not run")
	return strings.TrimSpace(string(data))
}
