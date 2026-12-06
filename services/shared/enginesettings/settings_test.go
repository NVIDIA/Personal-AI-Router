// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package enginesettings

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// oneReport is what the engine manager answers for a Strata the person started
// themselves: adopted, not editable, and carrying the engine's own record of
// the instance it adopted.
const oneReport = `{
  "nodeId": "n1", "engine": "strata", "revision": 4, "appliedRevision": 4, "sequence": 9,
  "epoch": "e1", "settings": {"serverPort": 17832, "proxyPort": 17830, "launchText": "launch --port 17832"},
  "effectiveServerPort": 18500, "effectiveProxyPort": 17830, "running": true, "adopted": true,
  "external": {"preset": "app-1", "host": "127.0.0.1", "port": 18500, "model": "model-x",
               "launch_args": ["--model", "m", "--port", "18500"], "readyFile": "/state/app-1.ready.json"},
  "editable": false, "reason": "Stop this engine in its own application before changing settings.",
  "format": "pair-arguments-v1", "phase": "idle"
}`

func decodeReport(t *testing.T, report string) Snapshot {
	t.Helper()
	var snapshot Snapshot
	require.NoError(t, json.Unmarshal([]byte(report), &snapshot), "decode report")
	return snapshot
}

// TestSnapshotEqual_ReadsTwoDecodesOfOneReplyAsUnchanged proves the comparison a
// notifying reader has to use. Go's == compares the pointer that carries the
// adopted instance, so two decodes of the same bytes are never ==, and a reader
// that asks that question publishes on every refresh forever.
func TestSnapshotEqual_ReadsTwoDecodesOfOneReplyAsUnchanged(t *testing.T) {
	first, second := decodeReport(t, oneReport), decodeReport(t, oneReport)
	require.NotNil(t, first.External, "the report must carry an adopted instance")
	require.NotNil(t, second.External)

	assert.True(t, first.Equal(second), "two decodes of one reply report the same state")
	assert.False(t, first == second,
		"== compares the external-instance pointer; that is the trap Equal exists to avoid")
}

// TestSnapshotEqual_ReportsEveryDifference keeps Equal from becoming a loose
// comparison that hides a real change. Each case rewrites one value in the
// report, including a single argument inside the launch the engine recorded.
func TestSnapshotEqual_ReportsEveryDifference(t *testing.T) {
	cases := []struct {
		name         string
		was, changed string
	}{
		{"the served model changes", `"model": "model-x"`, `"model": "other-model"`},
		{"the instance's port changes", `"port": 18500`, `"port": 18501`},
		{"the recorded launch arguments change", `"launch_args": ["--model", "m", "--port", "18500"]`,
			`"launch_args": ["--model", "m"]`},
		{"the recorded launch arguments are dropped", `"launch_args": ["--model", "m", "--port", "18500"]`,
			`"launch_args": []`},
		{"the engine no longer names a preset", `"preset": "app-1", `, ``},
		{"the sequence advances", `"sequence": 9`, `"sequence": 10`},
		{"the reason changes", `"reason": "Stop this engine in its own application before changing settings."`,
			`"reason": "Settings are being applied."`},
		{"the phase changes", `"phase": "idle"`, `"phase": "applying"`},
		{"the settings revision changes", `"revision": 4`, `"revision": 5`},
		{"the engine is no longer adopted", `"adopted": true`, `"adopted": false`},
	}
	base := decodeReport(t, oneReport)
	for _, one := range cases {
		t.Run(one.name, func(t *testing.T) {
			report := strings.Replace(oneReport, one.was, one.changed, 1)
			require.NotEqual(t, oneReport, report, "the case must actually change the report: %s", one.was)
			assert.False(t, base.Equal(decodeReport(t, report)),
				"a report differing only in %q must read as changed", one.was)
		})
	}
}

// TestSnapshotEqual_ReportsAnInstanceAppearingOrVanishing is the nil direction of
// the same question: an adopted instance that stops being reported, and one
// that starts being reported, are both changes a reader must publish.
func TestSnapshotEqual_ReportsAnInstanceAppearingOrVanishing(t *testing.T) {
	withInstance := decodeReport(t, oneReport)
	withoutInstance := withInstance
	withoutInstance.External = nil

	assert.False(t, withInstance.Equal(withoutInstance), "an instance that stops being reported is a change")
	assert.False(t, withoutInstance.Equal(withInstance), "an instance that starts being reported is a change")
}
