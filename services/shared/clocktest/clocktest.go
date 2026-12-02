// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package clocktest gives tests the resolution of the clock they measure
// intervals with, so a lower bound on elapsed time holds on every platform.
// Import it only from _test.go files.
package clocktest

import (
	"runtime"
	"time"
)

// Tick is the coarsest step of the monotonic clock behind time.Now and
// time.Since. On Windows Go reads that clock from the system interrupt time,
// which advances once per timer tick (15.6 ms by default), so an interval
// measured across a sleep of d can read as little as d minus one tick.
// Elsewhere the clock is fine-grained and Tick is zero.
func Tick() time.Duration {
	if runtime.GOOS == "windows" {
		return 16 * time.Millisecond
	}
	return 0
}
