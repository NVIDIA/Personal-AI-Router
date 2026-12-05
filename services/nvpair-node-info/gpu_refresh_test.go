// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestActiveUninventoriedStatsKeys_ReportsOnlyActiveUnknownAdapters(t *testing.T) {
	inventory := []GPUInfo{
		{Name: "GPU 0", statsKey: "luid_0x00000000_0x000054f0_phys_0"},
	}

	t.Run("ignores activity on an inventoried adapter", func(t *testing.T) {
		keys := activeUninventoriedStatsKeys(map[string]gpuStat{
			"luid_0x00000000_0x000054f0_phys_0": {UtilizationPct: 98, UtilizationKnown: true},
		}, inventory)
		assert.Empty(t, keys)
	})

	// An NVIDIA driver update reassigns the adapter's LUID, so PDH starts
	// publishing the running GPU under a key the inventory never named.
	t.Run("reports utilization on an adapter the inventory does not name", func(t *testing.T) {
		keys := activeUninventoriedStatsKeys(map[string]gpuStat{
			"luid_0x00000000_0x000054f0_phys_0": {UtilizationPct: 0, UtilizationKnown: true},
			"luid_0x00000000_0xd4884112_phys_0": {UtilizationPct: 98, UtilizationKnown: true},
		}, inventory)
		assert.Equal(t, []string{"luid_0x00000000_0xd4884112_phys_0"}, keys)
	})

	t.Run("reports memory use on an adapter the inventory does not name", func(t *testing.T) {
		keys := activeUninventoriedStatsKeys(map[string]gpuStat{
			"luid_0x00000000_0xd4884112_phys_0": {VRAMUsed: 8 << 30, VRAMKnown: true},
		}, inventory)
		assert.Equal(t, []string{"luid_0x00000000_0xd4884112_phys_0"}, keys)
	})

	// Windows reports GPU Engine instances for the Microsoft Basic Render
	// Driver, which static detection deliberately skips. Idle readings from it
	// must not look like an unlisted GPU, or detection would rerun forever.
	t.Run("ignores an unlisted adapter reporting only zeros", func(t *testing.T) {
		keys := activeUninventoriedStatsKeys(map[string]gpuStat{
			"luid_0x00000000_0x00013a63_phys_0": {VRAMKnown: true, UtilizationPct: 0, UtilizationKnown: true},
		}, inventory)
		assert.Empty(t, keys)
	})

	// A number the collector does not vouch for is not a reading, so it cannot be
	// evidence of an adapter the inventory is missing. Gating on the value alone
	// would let one collector regression turn into detection every interval.
	t.Run("ignores a value whose provenance flag is not set", func(t *testing.T) {
		keys := activeUninventoriedStatsKeys(map[string]gpuStat{
			"luid_a": {VRAMUsed: 8 << 30},
			"luid_b": {UtilizationPct: 98},
		}, inventory)
		assert.Empty(t, keys)
	})

	t.Run("ignores an adapter with no stats key", func(t *testing.T) {
		keys := activeUninventoriedStatsKeys(map[string]gpuStat{
			"": {UtilizationPct: 50, UtilizationKnown: true},
		}, inventory)
		assert.Empty(t, keys)
	})

	t.Run("reports several unlisted adapters in a stable order", func(t *testing.T) {
		keys := activeUninventoriedStatsKeys(map[string]gpuStat{
			"luid_b": {UtilizationPct: 10, UtilizationKnown: true},
			"luid_a": {VRAMUsed: 1, VRAMKnown: true},
		}, inventory)
		assert.Equal(t, []string{"luid_a", "luid_b"}, keys)
	})
}

func TestGPUInventoryRefresher_RedetectsWhenActivityMovesToAnUnknownAdapter(t *testing.T) {
	start := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	stale := []GPUInfo{{Name: "NVIDIA GeForce RTX 5080", VramBytes: 16 << 30, statsKey: "luid_stale"}}
	refreshed := []GPUInfo{{Name: "NVIDIA GeForce RTX 5080", VramBytes: 16 << 30, statsKey: "luid_moved"}}
	detections := 0
	refresher := newGPUInventoryRefresher(func() []GPUInfo {
		detections++
		return refreshed
	})

	got := refresher.refreshIfDrifted(stale, map[string]gpuStat{
		"luid_moved": {UtilizationPct: 98, UtilizationKnown: true},
	}, start)

	require.Len(t, got, 1)
	assert.Equal(t, "luid_moved", got[0].statsKey, "the inventory must be rekeyed to where the counters are")
	assert.Equal(t, 1, detections, "detection runs")
}

func TestGPUInventoryRefresher_KeepsInventoryWithoutUninventoriedActivity(t *testing.T) {
	detections := 0
	refresher := newGPUInventoryRefresher(func() []GPUInfo {
		detections++
		return []GPUInfo{{Name: "GPU 0", statsKey: "luid_a"}}
	})
	inventory := []GPUInfo{{Name: "GPU 0", statsKey: "luid_a"}}

	got := refresher.refreshIfDrifted(inventory, map[string]gpuStat{
		"luid_a": {UtilizationPct: 98, UtilizationKnown: true},
	}, time.Now())

	assert.Equal(t, inventory, got)
	assert.Equal(t, 0, detections, "no drift means no hardware detection")
}

// Detection itself is not evidence of drift: a phantom adapter keeps reporting
// activity on every tick, so accepting identical output would rerun detection
// forever.
func TestGPUInventoryRefresher_KeepsInventoryWhenDetectionReturnsTheSameAdapters(t *testing.T) {
	detections := 0
	same := []GPUInfo{{Name: "GPU 0", statsKey: "luid_a"}}
	refresher := newGPUInventoryRefresher(func() []GPUInfo {
		detections++
		return same
	})
	inventory := []GPUInfo{{Name: "GPU 0", statsKey: "luid_a"}}

	first := refresher.refreshIfDrifted(inventory, map[string]gpuStat{
		"luid_b": {UtilizationPct: 98, UtilizationKnown: true},
	}, time.Now())
	second := refresher.refreshIfDrifted(first, map[string]gpuStat{
		"luid_b": {UtilizationPct: 98, UtilizationKnown: true},
	}, time.Now().Add(gpuInventoryRefreshInterval))

	assert.Equal(t, inventory, first)
	assert.Equal(t, inventory, second)
	// Identity, not just equality: the point of ignoring identical detection is that
	// the served inventory is never replaced, so the node keeps the exact slice its
	// responses were built from. An equal-but-new slice every interval is what a
	// phantom adapter would otherwise churn.
	assert.True(t, &first[0] == &inventory[0],
		"identical detection must return the inventory it was given, not a copy")
	assert.Equal(t, 2, detections, "the second attempt is allowed only after the refresh interval")
}

// Detection that finds fewer adapters than the collector is still reading is a
// failed enumeration, not a repaired one. Accepting it would drop a live GPU from
// every response, and the desktop keys a GPU's color and metric history to its
// position, so a flaky enumeration would make a GPU appear and vanish each pass.
func TestGPUInventoryRefresher_KeepsInventoryWhenDetectionLeavesAnActiveAdapterUnexplained(t *testing.T) {
	inventory := []GPUInfo{
		{Name: "NVIDIA GeForce RTX 5080", VramBytes: 16 << 30, statsKey: "luid_5080_stale"},
		{Name: "NVIDIA GeForce RTX 4090", VramBytes: 24 << 30, statsKey: "luid_4090"},
	}
	detections := 0
	refresher := newGPUInventoryRefresher(func() []GPUInfo {
		detections++
		// The driver update moved the 5080, but this pass never enumerated the 4090.
		return []GPUInfo{{Name: "NVIDIA GeForce RTX 5080", VramBytes: 16 << 30, statsKey: "luid_5080_moved"}}
	})

	got := refresher.refreshIfDrifted(inventory, map[string]gpuStat{
		"luid_5080_moved": {UtilizationPct: 98, UtilizationKnown: true},
		"luid_4090":       {UtilizationPct: 30, UtilizationKnown: true},
	}, time.Now())

	assert.Equal(t, inventory, got, "an enumeration that loses a still-reading adapter must not replace the inventory")
	assert.Equal(t, 1, detections, "detection ran once and its result was rejected rather than stored")
}

// The refresh interval is a backoff on detection, not the trigger, so a
// persistently active phantom cannot spin the enumerator once per tick.
func TestGPUInventoryRefresher_ThrottlesDetectionWhileDriftPersists(t *testing.T) {
	detections := 0
	refresher := newGPUInventoryRefresher(func() []GPUInfo {
		detections++
		return []GPUInfo{{Name: "GPU 0", statsKey: "luid_a"}}
	})
	inventory := []GPUInfo{{Name: "GPU 0", statsKey: "luid_a"}}
	drift := map[string]gpuStat{"luid_b": {UtilizationPct: 98, UtilizationKnown: true}}
	start := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

	for elapsed := range 5 {
		refresher.refreshIfDrifted(inventory, drift, start.Add(time.Duration(elapsed)*time.Second))
	}
	assert.Equal(t, 1, detections, "one detection per refresh interval")
}

func TestGPUInventoryRefresher_KeepsInventoryWhenDetectionFindsNoGPU(t *testing.T) {
	refresher := newGPUInventoryRefresher(func() []GPUInfo { return nil })
	inventory := []GPUInfo{{Name: "GPU 0", statsKey: "luid_a"}}

	got := refresher.refreshIfDrifted(inventory, map[string]gpuStat{
		"luid_b": {UtilizationPct: 98, UtilizationKnown: true},
	}, time.Now())

	assert.Equal(t, inventory, got, "an empty enumeration must not erase a reported GPU")
}

func TestGPUInventory_ServesTheReplacementInventory(t *testing.T) {
	inventory := newGPUInventory([]GPUInfo{{Name: "GPU 0", statsKey: "luid_stale"}})
	require.Equal(t, "luid_stale", inventory.load()[0].statsKey)

	inventory.store([]GPUInfo{{Name: "GPU 0", statsKey: "luid_moved"}})
	replacement := inventory.load()
	require.Len(t, replacement, 1)
	assert.Equal(t, "luid_moved", replacement[0].statsKey)
}

// The stale inventory only hurts because it is what the node keeps serving, so
// the watcher has to reach the served copy and not just notice the drift.
func TestRefreshGPUInventory_ReplacesTheServedInventoryWhenDrifted(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	inventory := newGPUInventory([]GPUInfo{{Name: "NVIDIA GeForce RTX 5080", statsKey: "luid_stale"}})
	refresher := newGPUInventoryRefresher(func() []GPUInfo {
		return []GPUInfo{{Name: "NVIDIA GeForce RTX 5080", statsKey: "luid_moved"}}
	})
	sampled := func() map[string]gpuStat {
		return map[string]gpuStat{"luid_moved": {UtilizationPct: 98, UtilizationKnown: true}}
	}

	stopped := make(chan struct{})
	go func() {
		refreshGPUInventory(ctx, time.Millisecond, inventory, sampled, refresher)
		close(stopped)
	}()

	assert.Eventually(t, func() bool {
		return inventory.load()[0].statsKey == "luid_moved"
	}, 2*time.Second, 5*time.Millisecond, "the watcher must publish the inventory the counters agree with")

	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("the watcher did not stop with its context")
	}
}
