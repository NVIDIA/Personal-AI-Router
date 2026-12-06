// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestScanBlockStartMarkers drives the marker scan with a fake liveness
// probe: which marker files gate a start, and which stale, malformed,
// childless, or PID-reused markers must be ignored.
func TestScanBlockStartMarkers(t *testing.T) {
	dir := t.TempDir()
	marker := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
		return path
	}
	livePIDs := func(pids ...int64) markerLiveness {
		set := map[int64]bool{}
		for _, p := range pids {
			set[p] = true
		}
		return func(pid int64, _ int64, _ bool) bool { return set[pid] }
	}

	liveReady := marker("launch-app-1.ready.json", `{"instance_id":"x","pid":4321,"bound_port":18500}`)
	marker("launch-qwen-abc.ready.json", `{"instance_id":"y","pid":98765,"bound_port":17832}`)
	marker("app-1-token.child.json", `{"host_token":"t","phase":"launching"}`) // child not started yet
	liveChild := marker("app-2-token.child.json", `{"host_token":"t","phase":"owned","pid":4322,"ready":"..."}`)
	marker("broken.ready.json", `{"pid": `)
	marker("string.ready.json", `{"pid":"4321"}`)
	filetime := marker("filetime.child.json", `{"pid":4323,"started":133750000000000000}`)
	stringStarted := marker("stringstarted.child.json", `{"pid":4324,"started":"nope"}`)

	cases := []struct {
		name string
		bsf  BlockStartFiles
		live markerLiveness
		want string
	}{
		{
			name: "live pid blocks",
			bsf:  BlockStartFiles{Globs: []string{filepath.Join(dir, "*.ready.json")}, PidField: "pid"},
			live: livePIDs(4321),
			want: liveReady,
		},
		{
			name: "dead pid ignored, never deleted",
			bsf:  BlockStartFiles{Globs: []string{filepath.Join(dir, "*.ready.json")}, PidField: "pid"},
			live: livePIDs(),
			want: "",
		},
		{
			name: "child marker without a pid is a not-yet-started child: ignored here",
			bsf:  BlockStartFiles{Globs: []string{filepath.Join(dir, "*.child.json")}},
			live: livePIDs(1, 2, 3),
			want: "",
		},
		{
			name: "malformed and string-pid markers ignored",
			bsf:  BlockStartFiles{Globs: []string{filepath.Join(dir, "*.json")}},
			live: livePIDs(4321),
			want: liveReady, // broken/string markers must not mask the live one
		},
		{
			name: "creation time past 2^53 reaches the probe exactly",
			bsf:  BlockStartFiles{Globs: []string{filepath.Join(dir, "*.child.json")}, PidField: "pid", StartedField: "started"},
			live: func(pid int64, started int64, have bool) bool {
				return have && started == 133750000000000000 && pid == 4323
			},
			want: filetime,
		},
		{
			name: "non-numeric creation time falls back to existence",
			bsf:  BlockStartFiles{Globs: []string{filepath.Join(dir, "stringstarted.*")}, PidField: "pid", StartedField: "started"},
			live: func(_ int64, _ int64, have bool) bool { return !have },
			want: stringStarted,
		},
		{
			name: "no glob match allows the start",
			bsf:  BlockStartFiles{Globs: []string{filepath.Join(dir, "nothing-*.json")}},
			live: func(int64, int64, bool) bool { return true },
			want: "",
		},
		{
			name: "pid_field defaults to pid, second glob decides",
			bsf:  BlockStartFiles{Globs: []string{filepath.Join(dir, "*.ready.json"), filepath.Join(dir, "*.child.json")}},
			live: livePIDs(4322),
			want: liveChild,
		},
		{
			name: "custom pid_field",
			bsf:  BlockStartFiles{Globs: []string{filepath.Join(dir, "*.child.json")}, PidField: "host_token"},
			live: livePIDs(4322), // host_token is a string: nothing parses, nothing blocks
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, scanBlockStartMarkers(&tc.bsf, tc.live))
		})
	}

	// Every marker file survives untouched; PAIR only reads.
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 8)
}

// TestPresentOnDenial pins the parity rule with Strata's winproc.pid_alive:
// when OpenProcess is refused (a protected process exists but cannot be
// opened), a creation time recorded before the last boot proves the number
// was recycled by a fresh system process, and the marker must not block
// forever. Anything unknown stays conservatively present.
func TestPresentOnDenial(t *testing.T) {
	const boot = int64(1_337_000_000_000_000_000)
	cases := []struct {
		name        string
		started     int64
		haveStarted bool
		boot        int64
		haveBoot    bool
		want        bool
	}{
		{"no recorded creation time: cannot disprove", 0, false, boot, true, true},
		{"boot time unknown: cannot disprove", boot - 10_000_000_000, true, 0, false, true},
		{"recorded before boot (slack inclusive): cannot have survived", boot - 600_000_001, true, boot, true, false},
		{"within the boot slack of a minute: clock adjustment, keep", boot - 30_000_000, true, boot, true, true},
		{"recorded after boot: can be the live one", boot + 1, true, boot, true, true},
		{"zero started value is no time at all", 0, true, boot, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, presentOnDenial(tc.started, tc.haveStarted, tc.boot, tc.haveBoot))
		})
	}
}

func TestValidateBlockStartFiles(t *testing.T) {
	p := Platform{Runtime: Runtime{
		Mode:            "command",
		Start:           [][]string{{"strata", "launch"}},
		BlockStartFiles: &BlockStartFiles{Globs: nil},
	}}
	// Empty globs stay legal: a user override replaces the list with [] to
	// switch the block off, same as the adopt_port_files sibling.
	require.NoError(t, p.validate("windows/amd64"))
	p.Runtime.BlockStartFiles.Globs = []string{""}
	require.ErrorContains(t, p.validate("windows/amd64"), "cannot be blank")
	p.Runtime.BlockStartFiles.Globs = []string{`%LOCALAPPDATA%\Strata\runtime\*.child.json`}
	p.Runtime.BlockStartFiles.StartedField = "proc.started"
	require.ErrorContains(t, p.validate("windows/amd64"), "plain object key")
	p.Runtime.BlockStartFiles.StartedField = ""
	require.NoError(t, p.validate("windows/amd64"))
	// A malformed pattern would make every filepath.Glob skip it silently,
	// switching the block off without a word.
	p.Runtime.BlockStartFiles.Globs = []string{"~/state/[unterminated.ready.json"}
	require.ErrorContains(t, p.validate("linux/amd64"), "not a valid glob pattern")
}

// TestScanBlockStartMarkers_ReadsPastTheSixtyFourthMarker keeps the guard's
// bound above what an engine with a full history of launches produces. Glob
// returns names sorted, so a bound that cuts the list drops an arbitrary tail:
// a Strata that is really serving, named late in the alphabet, would go unseen
// and PAIR would start a second serve beside it.
func TestScanBlockStartMarkers_ReadsPastTheSixtyFourthMarker(t *testing.T) {
	dir := t.TempDir()
	for i := range 69 {
		path := filepath.Join(dir, fmt.Sprintf("launch-%02d.ready.json", i))
		require.NoError(t, os.WriteFile(path, []byte(`{"instance_id":"stale","pid":98765}`), 0o600))
	}
	live := filepath.Join(dir, "launch-69.ready.json")
	require.NoError(t, os.WriteFile(live, []byte(`{"instance_id":"serving","pid":4321}`), 0o600))

	got := scanBlockStartMarkers(
		&BlockStartFiles{Globs: []string{filepath.Join(dir, "*.ready.json")}, PidField: "pid"},
		func(pid int64, _ int64, _ bool) bool { return pid == 4321 },
	)

	assert.Equal(t, live, got, "the serving instance is found wherever its marker sorts")
}
