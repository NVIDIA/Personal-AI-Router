// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package noderec

// PeakGPUUtilization returns the busiest measured adapter on a node, and whether
// any adapter measured at all.
//
// Adapters that supplied no reading are skipped rather than counted as idle. What
// folding them into a zero would cost is stated once, under "Edge case — unmatched
// adapter" in nvpair-node-info/spec.md.
//
// Every worker that reduces per-adapter readings to one node-wide number uses
// this, so a node cannot be busy to one consumer and idle to another.
func PeakGPUUtilization(gpus []GPUInfo) (uint32, bool) {
	var peak uint32
	var measured bool
	for _, gpu := range gpus {
		if !gpu.UtilizationKnown {
			continue
		}
		if !measured || gpu.UtilizationPercent > peak {
			peak = gpu.UtilizationPercent
			measured = true
		}
	}
	return peak, measured
}
