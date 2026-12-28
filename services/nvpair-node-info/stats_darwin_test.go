// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"nvpair-shared/noderec"
)

func TestDarwinCPUUtilization_ComputesUsageBetweenSamples(t *testing.T) {
	valid := func(idle, total float64) darwinCPUTimes {
		return darwinCPUTimes{idle: idle, total: total, valid: true}
	}
	test := func(name string, prev, cur darwinCPUTimes, want uint32) {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, want, darwinCPUUtilization(prev, cur))
		})
	}
	test("busy delta", valid(40, 100), valid(60, 200), 80)
	test("idle delta", valid(40, 100), valid(140, 200), 0)
	test("invalid baseline", darwinCPUTimes{}, valid(60, 200), 0)
	test("counter reset", valid(40, 100), valid(20, 50), 0)
	test("no elapsed ticks", valid(40, 100), valid(40, 100), 0)
}

func TestDarwinMemorySnapshot_ReportsInitialSystemUsage(t *testing.T) {
	snap := initialDarwinMemorySnapshot(func() (uint64, bool) {
		return 12 << 30, true
	})
	require.Equal(t, uint64(12<<30), snap.MemUsedBytes, "MemUsedBytes")
	require.True(t, snap.MemUsedSampled, "MemUsedSampled")

	snap = initialDarwinMemorySnapshot(func() (uint64, bool) {
		return 0, false
	})
	require.Equal(t, uint64(0), snap.MemUsedBytes, "failed read published")
	require.False(t, snap.MemUsedSampled, "failed read published")
}

// The wire publishes MemUsedBytes with omitempty, so a snapshot zero cannot
// distinguish "the host is idle" from "the reader failed" on its own. Headroom
// (total - used) must never be computed from a failed read, so a failed reader
// has to leave the sampled bit false.
func TestStatsCollector_DoesNotClaimMemorySampledWhenTheReaderFailed(t *testing.T) {
	c := &statsCollector{
		prevCPU: darwinCPUTimes{idle: 20, total: 100, valid: true},
		readCPU: func() darwinCPUTimes {
			return darwinCPUTimes{idle: 40, total: 200, valid: true}
		},
		readMemory: func() (uint64, bool) {
			return 0, false
		},
	}
	snap := c.decodeSystemSnapshot()
	require.Equal(t, uint64(0), snap.MemUsedBytes, "failed read (%v)", snap)
	require.False(t, snap.MemUsedSampled, "failed read (%v)", snap)
}

// A measured zero is a reading: an idle host really does have 0 bytes in use,
// and "fully free" is the useful answer downstream. The tick must record that
// reading as sampled rather than dropping it into the failed-read ambiguity.
func TestStatsCollector_RecordsAMeasuredZeroAsSampled(t *testing.T) {
	c := &statsCollector{
		prevCPU: darwinCPUTimes{idle: 20, total: 100, valid: true},
		readCPU: func() darwinCPUTimes {
			return darwinCPUTimes{idle: 40, total: 200, valid: true}
		},
		readMemory: func() (uint64, bool) {
			return 0, true
		},
	}
	snap := c.decodeSystemSnapshot()
	require.Equal(t, uint64(0), snap.MemUsedBytes, "measured zero (%v)", snap)
	require.True(t, snap.MemUsedSampled, "measured zero (%v)", snap)
}

func TestDarwinCollector_PublishesAndStops(t *testing.T) {
	var cpuReads atomic.Uint64
	readCPU := func() darwinCPUTimes {
		n := float64(cpuReads.Add(1))
		return darwinCPUTimes{idle: n * 20, total: n * 100, valid: true}
	}
	var memoryReads atomic.Uint64
	readMemory := func() (uint64, bool) {
		return memoryReads.Add(1) << 30, true
	}
	readGPU := func(context.Context) (darwinGPUReading, error) {
		return darwinGPUReading{
			inventory: []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
			stats: map[string]gpuStat{
				"ioreg:2a": {VRAMUsed: 8 << 30, UtilizationPct: 42},
			},
			utilizationSamples: 1,
		}, nil
	}

	c := newDarwinStatsCollector(readCPU, readMemory, readGPU, 2*time.Millisecond)
	deadline := time.Now().Add(250 * time.Millisecond)
	for (c.Snapshot().CPUUtilPct != 80 ||
		c.Snapshot().GPU["ioreg:2a"].UtilizationPct != 42) &&
		time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	snap := c.Snapshot()
	require.Equal(t, uint32(80), snap.CPUUtilPct)
	require.GreaterOrEqual(t, snap.MemUsedBytes, uint64(2<<30))
	require.Equal(t, uint32(42), snap.GPU["ioreg:2a"].UtilizationPct, "GPU snapshot")
	require.Len(t, snap.GPUInventory, 1, "GPU inventory")
	require.Equal(t, "Apple M3 Max", snap.GPUInventory[0].Name, "GPU inventory")

	c.Stop()
	c.Stop()
}

func TestDarwinCollector_KeepsMemoryOnCPUFailure(t *testing.T) {
	c := &statsCollector{
		prevCPU: darwinCPUTimes{idle: 20, total: 100, valid: true},
		readCPU: func() darwinCPUTimes {
			return darwinCPUTimes{}
		},
		readMemory: func() (uint64, bool) {
			return 8 << 30, true
		},
	}
	snap := c.decodeSystemSnapshot()
	require.Equal(t, uint32(0), snap.CPUUtilPct, "unexpected partial snapshot (%v)", snap)
	require.Equal(t, uint64(8<<30), snap.MemUsedBytes, "unexpected partial snapshot (%v)", snap)
}

func TestDarwinCollector_RetriesGPUAfterFailure(t *testing.T) {
	var calls atomic.Uint64
	c := &statsCollector{
		prevCPU: darwinCPUTimes{idle: 20, total: 100, valid: true},
		readCPU: func() darwinCPUTimes {
			return darwinCPUTimes{idle: 40, total: 200, valid: true}
		},
		readMemory: func() (uint64, bool) {
			return 8 << 30, true
		},
		readGPU: func(context.Context) (darwinGPUReading, error) {
			if calls.Add(1) == 1 {
				return darwinGPUReading{}, errors.New("temporary ioreg failure")
			}
			return darwinGPUReading{
				inventory:          []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
				stats:              map[string]gpuStat{"ioreg:2a": {UtilizationPct: 77}},
				utilizationSamples: 1,
			}, nil
		},
	}
	c.latest.Store(&statsSnapshot{})

	c.collectGPU(context.Background())
	require.Empty(t, c.Snapshot().GPU, "failed GPU read published")
	c.collectGPU(context.Background())
	require.Equal(t, uint32(77), c.Snapshot().GPU["ioreg:2a"].UtilizationPct, "retry utilization")
}

func TestDarwinCollector_RequiresUtilizationSample(t *testing.T) {
	readings := []darwinGPUReading{
		{
			inventory: []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
			stats:     map[string]gpuStat{"ioreg:2a": {VRAMUsed: 2 << 30}},
		},
		{
			inventory:          []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
			stats:              map[string]gpuStat{"ioreg:2a": {VRAMUsed: 3 << 30, UtilizationPct: 0}},
			utilizationSamples: 1,
		},
		{
			inventory: []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
			stats:     map[string]gpuStat{"ioreg:2a": {VRAMUsed: 4 << 30}},
		},
	}
	call := 0
	c := &statsCollector{
		readGPU: func(context.Context) (darwinGPUReading, error) {
			reading := readings[call]
			call++
			return reading, nil
		},
	}
	c.latest.Store(&statsSnapshot{})

	c.collectGPU(context.Background())
	partial := c.Snapshot()
	require.Equal(t, uint64(2<<30), partial.GPU["ioreg:2a"].VRAMUsed, "pre-utilization reading (%v)", partial)
	require.True(t, partial.GPUSampledAt.IsZero(), "pre-utilization reading (%v)", partial)

	c.collectGPU(context.Background())
	idle := c.Snapshot()
	require.Equal(t, uint64(3<<30), idle.GPU["ioreg:2a"].VRAMUsed, "valid idle reading (%v)", idle)
	require.Equal(t, uint32(0), idle.GPU["ioreg:2a"].UtilizationPct, "valid idle reading (%v)", idle)
	require.False(t, idle.GPUSampledAt.IsZero(), "valid idle reading (%v)", idle)

	c.collectGPU(context.Background())
	retained := c.Snapshot()
	require.Equal(t, uint64(3<<30), retained.GPU["ioreg:2a"].VRAMUsed, "missing utilization replaced last valid reading: (%v, %v)", retained, idle)
	require.WithinDuration(t, idle.GPUSampledAt, retained.GPUSampledAt, 0, "missing utilization replaced last valid reading: (%v, %v)", retained, idle)
}

func TestDarwinCollector_PublishesSystemStatsWhileGPUBlocks(t *testing.T) {
	started := make(chan struct{})
	readGPU := func(ctx context.Context) (darwinGPUReading, error) {
		close(started)
		<-ctx.Done()
		return darwinGPUReading{}, ctx.Err()
	}
	var cpuReads atomic.Uint64
	c := newDarwinStatsCollector(
		func() darwinCPUTimes {
			n := float64(cpuReads.Add(1))
			return darwinCPUTimes{idle: n * 20, total: n * 100, valid: true}
		},
		func() (uint64, bool) { return 8 << 30, true },
		readGPU,
		2*time.Millisecond,
	)
	<-started

	deadline := time.Now().Add(250 * time.Millisecond)
	for c.Snapshot().CPUUtilPct != 80 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	require.Equal(t, uint32(80), c.Snapshot().CPUUtilPct, "CPUUtilPct")

	stopped := make(chan struct{})
	go func() {
		c.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(250 * time.Millisecond):
		require.FailNow(t, "Stop did not cancel blocked GPU reader")
	}
}

func TestDynamicGPUReading_ExtractsIORegistryMetrics(t *testing.T) {
	const gpuBudget = uint64(30 << 30)
	reading, err := dynamicGPUReadingFromIORegistry([]byte(ioRegistryGPUFixture), gpuBudget)
	require.NoError(t, err, "dynamicGPUReadingFromIORegistry() error")
	apple := reading.stats["ioreg:2a"]
	// Usage is the "Alloc system memory" commitment (8 GiB in the fixture),
	// not "In use system memory" (4 GiB).
	require.Equal(t, uint64(8<<30), apple.VRAMUsed, "unexpected Apple stats (%v)", apple)
	require.Equal(t, uint32(100), apple.UtilizationPct, "unexpected Apple stats (%v)", apple)
	require.True(t, apple.VRAMUsedSampled, "the fixture's Alloc ledger was read (%v)", apple)
	discrete := reading.stats["ioreg:63"]
	require.Equal(t, uint64(2<<30), discrete.VRAMUsed, "unexpected discrete stats (%v)", discrete)
	require.Equal(t, uint32(25), discrete.UtilizationPct, "unexpected discrete stats (%v)", discrete)
	require.True(t, discrete.VRAMUsedSampled, "the fixture's vramUsedBytes counter was read (%v)", discrete)
	// This inventory is what recovers a failed startup enumeration: it must
	// carry the budget as capacity and the pool classification, or the
	// recovered GPUs come back unclassified with no memory pools derived.
	require.Equal(t, gpuBudget, reading.inventory[0].VramBytes, "unexpected Apple inventory")
	require.Equal(t, noderec.MemoryPoolUnified, reading.inventory[0].poolKind, "unexpected Apple inventory")
	require.Equal(t, uint64(8<<30), reading.inventory[1].VramBytes, "unexpected discrete inventory")
	require.Equal(t, noderec.MemoryPoolDevice, reading.inventory[1].poolKind, "unexpected discrete inventory")
	require.Equal(t, 2, reading.utilizationSamples, "utilization samples")
}

// TestReadDarwinGPUStats_SizesRecoveredUnifiedGPUFromTheMemoizedBudget pins
// the collector's call site: the per-sample GPU read must size a recovered
// unified GPU's capacity from the memoized gpuPoolBudgetBytes figure, never a
// literal zero. Passing zero here is the flip the memoization exists to
// prevent: startup GPUs keep the wired-limit capacity while every recovered
// GPU reports none, and one process publishes both figures.
//
// Live by necessity: the call site's argument is only observable by running
// readDarwinGPUStats, which shells out to ioreg. Like
// TestGPUPoolBudgetBytes_ReadsTheWiredLimit it degrades to a skip where the
// read fails or the host has no Apple GPU, and — like every darwin-tagged
// test — it runs on macOS hosts only, never in CI.
func TestReadDarwinGPUStats_SizesRecoveredUnifiedGPUFromTheMemoizedBudget(t *testing.T) {
	withWiredLimitMemo(t, func() (uint32, error) { return 57344, nil })

	reading, err := readDarwinGPUStats(context.Background())
	if err != nil {
		t.Skipf("ioreg unavailable on this host: %v", err)
	}
	var unified *GPUInfo
	for i := range reading.inventory {
		if reading.inventory[i].poolKind == noderec.MemoryPoolUnified {
			unified = &reading.inventory[i]
			break
		}
	}
	if unified == nil {
		t.Skip("host IORegistry publishes no Apple unified GPU")
	}
	require.Equal(t, uint64(57344*1024*1024), unified.VramBytes,
		"the recovered inventory must carry the memoized budget, not zero")
}
