// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"sync"

	"golang.org/x/sys/unix"
)

// wiredLimitOnce and wiredLimit cache the process-lifetime result of the
// sysctl read, including a failed read. sync.Once.Do runs the read exactly
// once and every call after it returns the cached figure without touching the
// sysctl, so the three consumers — detectGPUs' startup capacity read, main's
// startup budget, and the collector's per-sample path that sizes a recovered
// unified GPU's vram_bytes — all see one figure for the lifetime of the
// process.
//
// A zero result is cached on purpose. A figure that flips between "unknown"
// and "known" partway through a process is the discontinuity this memoization
// exists to remove: the degradation rule is both-or-neither — a missing wired
// limit means no gpu_budget_bytes on the host pool and no vram_bytes on a
// unified GPU — and caching the failure makes that rule structural rather
// than a hope that no later read fails differently. If the first read fails,
// no response this process publishes ever carries either figure; if it
// succeeds, no transient failure later erases them.
var (
	wiredLimitOnce sync.Once
	wiredLimit     uint64

	// readWiredLimitMB holds the sysctl read behind a package-level var so the
	// darwin-tagged tests can drive the memoized path — a first read that
	// fails, exactly one read across many concurrent callers, and the success
	// parse — without a live iogpu OID. The caching semantics are unchanged:
	// the read still runs exactly once inside wiredLimitOnce, and a failed
	// read's zero is cached like any other result.
	readWiredLimitMB = func() (uint32, error) { return unix.SysctlUint32("iogpu.wired_limit_mb") }
)

// gpuPoolBudgetBytes returns the Metal working-set budget in bytes, read from
// the iogpu.wired_limit_mb sysctl. The value is byte-identical to
// MTLDevice.recommendedMaxWorkingSetSize, which is why the unprivileged sysctl
// is trusted as the engine's capacity figure. It is not a fixed fraction of
// RAM — 57344 MiB is 87.5 % of the 64 GiB measured here — so it must never be
// derived from hw.memsize. Only the _mb form exists (an int32 readable
// without privilege); iogpu.wired_limit_bytes does not.
//
// Returns 0 when the sysctl is unavailable, meaning "budget unknown": unified
// GPUs then report zero capacity rather than a RAM-derived fallback. The read
// is memoized (see wiredLimitOnce), so the collector's per-sample calls are
// free and cannot disagree with the startup figure. No logging lives here:
// the operator-facing warning for a missing limit belongs to detectGPUs,
// which reports it once at startup enumeration.
//
// The conversion lives in the untagged gpu_budget.go so its pin runs in CI;
// only the sysctl read is Darwin-only, and the one test that reads the live
// OID skips hosts whose Metal driver publishes no wired limit — including the
// virtualized Apple silicon of CI's macOS runners.
func gpuPoolBudgetBytes() uint64 {
	wiredLimitOnce.Do(func() {
		mb, err := readWiredLimitMB()
		if err != nil {
			// The zero stays cached: a failed read is the process-lifetime
			// figure, not a state to retry out from under.
			return
		}
		wiredLimit = parseWiredLimitMB(uint64(mb))
	})
	return wiredLimit
}
