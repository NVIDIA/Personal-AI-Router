// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package noderec

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestPeakGPUUtilization_UsesOnlyMeasuredAdapters proves the node-wide figure the
// scheduler ranks on comes only from adapters that supplied a reading. The
// scheduler reads low utilization as evidence that a node is free, so folding an
// unmeasured GPU in as zero hands it the cluster's traffic.
func TestPeakGPUUtilization_UsesOnlyMeasuredAdapters(t *testing.T) {
	t.Run("takes the busiest measured adapter", func(t *testing.T) {
		utilization, known := PeakGPUUtilization([]GPUInfo{
			{Name: "GPU 0", UtilizationPercent: 12, UtilizationKnown: true},
			{Name: "GPU 1", UtilizationPercent: 74, UtilizationKnown: true},
		})
		assert.Equal(t, uint32(74), utilization)
		assert.True(t, known)
	})

	// A Windows node whose GPU counters fell out of reach still reports the
	// adapter, with neither reading present.
	t.Run("ignores an adapter that supplied no reading", func(t *testing.T) {
		utilization, known := PeakGPUUtilization([]GPUInfo{
			{Name: "GPU 0", UtilizationPercent: 30, UtilizationKnown: true},
			{Name: "GPU 1"},
		})
		assert.Equal(t, uint32(30), utilization)
		assert.True(t, known)
	})

	// A value carried without provenance is not evidence of anything: an earlier
	// build published readings it had never actually taken.
	t.Run("ignores a reading that does not claim to be measured", func(t *testing.T) {
		utilization, known := PeakGPUUtilization([]GPUInfo{
			{Name: "GPU 0", UtilizationPercent: 30, UtilizationKnown: true},
			{Name: "GPU 1", UtilizationPercent: 99},
		})
		assert.Equal(t, uint32(30), utilization)
		assert.True(t, known)
	})

	t.Run("reports unknown when no adapter supplied a reading", func(t *testing.T) {
		utilization, known := PeakGPUUtilization([]GPUInfo{
			{Name: "GPU 0"},
			{Name: "GPU 1"},
		})
		assert.Equal(t, uint32(0), utilization)
		assert.False(t, known, "nothing was measured, which is not the same as idle")
	})

	t.Run("reports a measured idle GPU as known and zero", func(t *testing.T) {
		utilization, known := PeakGPUUtilization([]GPUInfo{
			{Name: "GPU 0", UtilizationPercent: 0, UtilizationKnown: true},
		})
		assert.Equal(t, uint32(0), utilization)
		assert.True(t, known)
	})

	t.Run("reports unknown for a node with no GPUs", func(t *testing.T) {
		utilization, known := PeakGPUUtilization(nil)
		assert.Equal(t, uint32(0), utilization)
		assert.False(t, known)
	})
}
