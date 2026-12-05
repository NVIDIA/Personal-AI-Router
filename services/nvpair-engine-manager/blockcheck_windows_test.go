// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// TestMarkerProcessLiveWindows pins the handle-query liveness on the real
// Win32 API: this test process is alive, a wrong creation time means the
// PID number was reused, and no API call here signals another process.
func TestMarkerProcessLiveWindows(t *testing.T) {
	require.True(t, markerProcessLive(int64(os.Getpid()), 0, false))
	require.True(t, markerProcessLive(int64(os.Getpid()), 0, true)) // no recorded value to compare
	require.False(t, markerProcessLive(int64(os.Getpid()), 1, true))
	require.False(t, markerProcessLive(0, 0, false))
	require.False(t, markerProcessLive(1<<24, 0, false)) // above the system PID range

	// A zero creation time must mean "nothing to compare" in both branches of
	// the query, not just the one the marker's owner happens to reach: an owner
	// mid-start writes the marker before it can record a creation time, and a
	// marker that blocked some starts and allowed others depending on whether
	// the handle could be opened would be worse than either answer alone.
	boot, haveBoot := systemBootTime()
	require.True(t, haveBoot)
	require.True(t, presentOnDenial(0, true, boot, true),
		"the access-denied branch must read a zero creation time as the handle branch does")
}

// TestSystemBootTimePlausible checks the boot-time derivation (now minus
// uptime) lands in a sane window; the denial branch trusts it to spot
// PID numbers recycled across a reboot.
func TestSystemBootTimePlausible(t *testing.T) {
	boot, ok := systemBootTime()
	require.True(t, ok)
	var now windows.Filetime
	windows.GetSystemTimePreciseAsFileTime(&now)
	current := int64(now.HighDateTime)<<32 | int64(now.LowDateTime)
	const ticksPerDay = 24 * 3600 * 10_000_000
	require.LessOrEqual(t, boot, current)
	require.Greater(t, boot, current-400*ticksPerDay)
	// The marker's own creation time (same FILETIME clock) predates boot by
	// more than the slack; the denial decision must call it gone.
	require.False(t, presentOnDenial(boot-2*ticksPerDay, true, boot, true))
}
