// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// withWiredLimitMemo drives gpuPoolBudgetBytes from a controlled read and
// restores the package-global memo state afterwards, so no test's fixture can
// leak into another test's result. Order-independence is explicit rather than
// incidental:
//
//   - No test in this package calls t.Parallel, so top-level tests run
//     sequentially and only one test ever touches the memo at a time.
//   - The reset assigns a fresh zero sync.Once instead of copying the existing
//     one — sync.Once carries a mutex, and copying it would poison the very
//     state the helper claims to restore — and zeroes the cached figure.
//   - t.Cleanup restores the previous readWiredLimitMB and the previous cached
//     figure and leaves the Once unconsumed, which is behaviorally equivalent
//     to the pre-test state for every later caller: a fresh Once re-reads
//     through the restored real seam and produces the same figure the cache
//     held. The live-sysctl test below compares against its own fresh read, so
//     it is correct whether it runs before or after these tests.
func withWiredLimitMemo(t *testing.T, read func() (uint32, error)) {
	t.Helper()
	prevRead := readWiredLimitMB
	prevLimit := wiredLimit
	readWiredLimitMB = read
	wiredLimitOnce = sync.Once{}
	wiredLimit = 0
	t.Cleanup(func() {
		readWiredLimitMB = prevRead
		wiredLimit = prevLimit
		wiredLimitOnce = sync.Once{}
	})
}

// TestGPUPoolBudgetBytes_ReadsTheWiredLimit checks the sysctl wiring on a live
// Darwin kernel, which no other test can reach: the MiB-to-bytes conversion is
// pinned in the untagged gpu_budget_test.go, but only this one exercises
// unix.SysctlUint32.
//
// It deliberately pins the *relationship* rather than a number. Asserting this
// machine's 60129542144 would fail on every other Apple Silicon host — an M1
// Air, a 128 GiB M3 Ultra, or a 32 GiB M2 Max all publish a different wired
// limit. The test skips wherever the host publishes no wired limit at all,
// which is why it still proves the same wiring on every physical Apple Silicon
// host it reaches without pinning a number CI could not know in advance.
// Reading the same OID here and requiring equality catches every failure mode
// that matters without knowing the answer in advance: a misspelled OID (the
// helper returns zero, this read does not), a changed conversion, or capacity
// quietly coming from hw.memsize again.
func TestGPUPoolBudgetBytes_ReadsTheWiredLimit(t *testing.T) {
	mb, err := unix.SysctlUint32("iogpu.wired_limit_mb")
	if err != nil || mb == 0 {
		// No Metal driver publishing a wired limit. Intel Macs reach the
		// error case. The virtualized Apple silicon of CI's macos-latest
		// runners reaches the zero case: the paravirtual driver registers
		// the OID, so the read succeeds, but no physical Metal budget backs
		// it. Both mean "budget unknown" — the figure the implementation is
		// pinned to cache and publish — so no live assertion can be made
		// here, and none should.
		t.Skipf("host publishes no usable iogpu.wired_limit_mb (read %d MiB): %v", mb, err)
	}

	budget := gpuPoolBudgetBytes()
	require.Equal(t, parseWiredLimitMB(uint64(mb)), budget,
		"gpuPoolBudgetBytes must return this host's iogpu.wired_limit_mb as bytes")
	require.Less(t, budget, detectMemoryTotal(),
		"the wired limit must leave headroom below total RAM")
}

// TestGPUPoolBudgetBytes_CachesAFailedReadForever pins the degradation rule's
// structural guarantee: the first read's result — including failure — is the
// process-lifetime figure. After the failed first read the seam is switched to
// succeed, and every later call must still return 0: no retry can resurrect
// the figures the both-or-neither rule keeps absent.
func TestGPUPoolBudgetBytes_CachesAFailedReadForever(t *testing.T) {
	calls := 0
	withWiredLimitMemo(t, func() (uint32, error) {
		calls++
		return 0, errors.New("iogpu.wired_limit_mb unavailable")
	})

	require.Zero(t, gpuPoolBudgetBytes(), "a failed first read publishes no budget")

	// The seam now succeeds, but the process-lifetime figure is already cached.
	readWiredLimitMB = func() (uint32, error) { return 57344, nil }

	assert.Zero(t, gpuPoolBudgetBytes(), "a failed first read is cached: no retry mid-process")
	assert.Zero(t, gpuPoolBudgetBytes(), "every later call returns the same cached zero")
	assert.Equal(t, 1, calls, "the failed read must not be retried")
}

// TestGPUPoolBudgetBytes_NeverFallsBackToSystemRAM pins the prohibition spec
// section 12 states: a sysctl read that yields zero — whether it failed or
// published zero — caches zero, never a RAM-derived fallback. The wired limit
// is not a fraction of RAM, so substituting detectMemoryTotal() would publish
// a figure no engine enforces.
func TestGPUPoolBudgetBytes_NeverFallsBackToSystemRAM(t *testing.T) {
	withWiredLimitMemo(t, func() (uint32, error) { return 0, nil })

	assert.Zero(t, gpuPoolBudgetBytes(),
		"a zero wired-limit reading caches zero, not total RAM")
}

// TestGPUPoolBudgetBytes_ReadsTheSysctlExactlyOnce pins the memoization's
// point: one read for the process lifetime, no matter how many consumers ask.
// The concurrency leg runs 64 goroutines x 2000 calls, so the read count — and
// the one figure every caller sees — is decided under real parallelism; a
// sequential-only count would prove nothing about happens-before.
func TestGPUPoolBudgetBytes_ReadsTheSysctlExactlyOnce(t *testing.T) {
	var reads atomic.Uint64
	withWiredLimitMemo(t, func() (uint32, error) {
		reads.Add(1)
		return 57344, nil
	})

	const goroutines = 64
	const callsPerGoroutine = 2000
	results := make([]uint64, goroutines)
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range callsPerGoroutine {
				results[g] = gpuPoolBudgetBytes()
			}
		}()
	}
	wg.Wait()

	assert.Equal(t, uint64(1), reads.Load(),
		"one sysctl read for the whole process, however many callers")
	const wantBudget uint64 = 57344 * 1024 * 1024
	for g, got := range results {
		require.Equal(t, wantBudget, got, "goroutine %d saw a different figure", g)
	}
}

// TestGPUPoolBudgetBytes_ReturnsTheParsedWiredLimit pins the success path
// through the seam: callers get the sysctl MiB figure converted to bytes — the
// same conversion gpu_budget_test.go pins independently.
func TestGPUPoolBudgetBytes_ReturnsTheParsedWiredLimit(t *testing.T) {
	withWiredLimitMemo(t, func() (uint32, error) { return 57344, nil })

	assert.Equal(t, uint64(57344*1024*1024), gpuPoolBudgetBytes(),
		"the memoized figure is the wired limit in MiB converted to bytes")
}
