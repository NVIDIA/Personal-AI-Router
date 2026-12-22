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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	require.True(t, snap.MemUsedKnown, "a successful read is a measured reading")

	snap = initialDarwinMemorySnapshot(func() (uint64, bool) {
		return 0, false
	})
	require.Equal(t, uint64(0), snap.MemUsedBytes, "failed read published")
	require.False(t, snap.MemUsedKnown, "a failed read is unknown, not zero bytes in use")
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
				stats:              map[string]gpuStat{"ioreg:2a": {UtilizationPct: 77, UtilizationKnown: true}},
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
	// Each reading is shaped the way the IORegistry reader builds one: a field
	// carries its provenance flag only when a counter answered for it, and
	// utilizationSamples counts the adapters whose utilization did.
	readings := []darwinGPUReading{
		{
			inventory: []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
			stats:     map[string]gpuStat{"ioreg:2a": {VRAMUsed: 2 << 30, VRAMKnown: true}},
		},
		{
			inventory: []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
			stats: map[string]gpuStat{
				"ioreg:2a": {VRAMUsed: 3 << 30, VRAMKnown: true, UtilizationPct: 0, UtilizationKnown: true},
			},
			utilizationSamples: 1,
		},
		{
			inventory: []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}},
			stats:     map[string]gpuStat{"ioreg:2a": {VRAMUsed: 4 << 30, VRAMKnown: true}},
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

// TestDynamicGPUReading_MarksFieldProvenance proves the Darwin collector carries
// ioreg's per-field validity into the snapshot the response joins against, so a
// Mac missing one counter is not read by the scheduler as an idle GPU.
func TestDynamicGPUReading_MarksFieldProvenance(t *testing.T) {
	fixture := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><array>
<dict>
  <key>IORegistryEntryID</key><integer>42</integer>
  <key>IOObjectClass</key><string>AGXAcceleratorG15X</string>
  <key>PerformanceStatistics</key><dict>
    <key>Device Utilization %</key><integer>30</integer>
    <key>In use system memory</key><integer>4294967296</integer>
  </dict>
</dict>
<dict>
  <key>IORegistryEntryID</key><integer>43</integer>
  <key>IOObjectClass</key><string>AGXAcceleratorG15X</string>
  <key>PerformanceStatistics</key><dict/>
</dict>
</array></plist>`

	reading, err := dynamicGPUReadingFromIORegistry([]byte(fixture), 16<<30)
	require.NoError(t, err, "dynamicGPUReadingFromIORegistry() error")
	require.Len(t, reading.stats, 2)

	measured := reading.stats["ioreg:2a"]
	assert.True(t, measured.VRAMKnown, "ioreg supplied the in-use counter")
	assert.Equal(t, uint64(4<<30), measured.VRAMUsed)
	assert.True(t, measured.UtilizationKnown, "ioreg supplied the utilization counter")
	assert.Equal(t, uint32(30), measured.UtilizationPct)

	unmeasured := reading.stats["ioreg:2b"]
	assert.False(t, unmeasured.VRAMKnown, "ioreg supplied no in-use counter")
	assert.False(t, unmeasured.UtilizationKnown, "ioreg supplied no utilization counter")
}

func TestDynamicGPUReading_ExtractsIORegistryMetrics(t *testing.T) {
	reading, err := dynamicGPUReadingFromIORegistry([]byte(ioRegistryGPUFixture), 36<<30)
	require.NoError(t, err, "dynamicGPUReadingFromIORegistry() error")
	apple := reading.stats["ioreg:2a"]
	require.Equal(t, uint64(4<<30), apple.VRAMUsed, "unexpected Apple stats (%v)", apple)
	require.Equal(t, uint32(100), apple.UtilizationPct, "unexpected Apple stats (%v)", apple)
	discrete := reading.stats["ioreg:63"]
	require.Equal(t, uint64(2<<30), discrete.VRAMUsed, "unexpected discrete stats (%v)", discrete)
	require.Equal(t, uint32(25), discrete.UtilizationPct, "unexpected discrete stats (%v)", discrete)
	require.Equal(t, uint64(36<<30), reading.inventory[0].VramBytes, "unexpected Apple inventory")
	require.Equal(t, 2, reading.utilizationSamples, "utilization samples")
}
