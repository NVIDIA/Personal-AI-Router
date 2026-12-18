// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestParseWiredLimitMB_ConvertsMibToBytes pins the exact capacity a unified GPU
// publishes. 57344 MiB is the wired limit measured on an M2 Max with 64 GiB of
// RAM, and in bytes it equals MTLDevice.recommendedMaxWorkingSetSize exactly —
// the reason the unprivileged sysctl is trusted instead of the Metal API.
//
// The reason capacity is read rather than computed is recorded in
// gpu_budget_darwin.go: 57344 MiB is 87.5 % of this machine's 65536 MiB, not a
// round 75 %, so a figure derived from hw.memsize would be wrong. Asserting that
// here would only compare two constants, since the MiB-to-bytes factor cancels
// out of the ratio; it is a property of the sysctl, not of this function.
//
// This test is deliberately untagged so it runs in CI, where Go tests execute on
// ubuntu-latest only.
func TestParseWiredLimitMB_ConvertsMibToBytes(t *testing.T) {
	require.Equal(t, uint64(60129542144), parseWiredLimitMB(57344))
	require.Equal(t, uint64(0), parseWiredLimitMB(0))
}
