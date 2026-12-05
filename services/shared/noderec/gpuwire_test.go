// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package noderec

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGPUProvenance_RoundTripsItsWireTags pins the JSON names both ends of the
// chain agree on. A renamed tag decodes as false, a scheduler that sees false
// ranks that node neutral, and nothing errors: a silent rename would flatten a
// busy cluster into neutral pressure with no symptom but the routing change.
func TestGPUProvenance_RoundTripsItsWireTags(t *testing.T) {
	t.Run("reads the flags a reporting node writes", func(t *testing.T) {
		var info NodeInfo
		require.NoError(t, json.Unmarshal([]byte(
			`{"GPUs":[{"name":"GPU","vram_used_bytes":4096,"vram_used_known":true,`+
				`"utilization_percent":0,"utilization_known":true}],"telemetryValid":true,"msSince":12}`,
		), &info))
		require.Len(t, info.GPUs, 1)
		assert.True(t, info.GPUs[0].VramUsedKnown)
		assert.True(t, info.GPUs[0].UtilizationKnown)
		assert.Equal(t, uint32(0), info.GPUs[0].UtilizationPercent, "a measured zero survives")
	})

	t.Run("treats an absent flag as not measured", func(t *testing.T) {
		var info NodeInfo
		require.NoError(t, json.Unmarshal([]byte(
			`{"GPUs":[{"name":"GPU","utilization_percent":0}],"telemetryValid":true}`,
		), &info))
		require.Len(t, info.GPUs, 1)
		assert.False(t, info.GPUs[0].UtilizationKnown,
			"a frame from a peer that predates the field must not claim a reading")
	})

	t.Run("keeps the node-wide flag present in both states", func(t *testing.T) {
		var measured, unmeasured NodeTelemetry
		require.NoError(t, json.Unmarshal([]byte(
			`{"hostUuid":"a","gpuUtilizationPercent":0,"gpuUtilizationKnown":true,`+
				`"telemetryValid":true,"msSince":0}`,
		), &measured))
		require.NoError(t, json.Unmarshal([]byte(
			`{"hostUuid":"a","gpuUtilizationPercent":0,"telemetryValid":true,"msSince":0}`,
		), &unmeasured))
		assert.True(t, measured.GPUUtilizationKnown)
		assert.False(t, unmeasured.GPUUtilizationKnown)

		// Deliberately not omitempty: a frame carrying no reading has to say so,
		// because a reader that only sees gpuUtilizationPercent reads a zero as an
		// idle GPU and prefers that node.
		encoded, err := json.Marshal(unmeasured)
		require.NoError(t, err)
		assert.Contains(t, string(encoded), `"gpuUtilizationKnown":false`,
			"an unmeasured node must announce that rather than leave the field out")
	})
}
