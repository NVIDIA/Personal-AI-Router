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

	got := refresher.refreshIfDrifted(stale, gpuSample{stats: map[string]gpuStat{
		"luid_moved": {UtilizationPct: 98, UtilizationKnown: true},
	}}, start)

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

	got := refresher.refreshIfDrifted(inventory, gpuSample{stats: map[string]gpuStat{
		"luid_a": {UtilizationPct: 98, UtilizationKnown: true},
	}}, time.Now())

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

	first := refresher.refreshIfDrifted(inventory, gpuSample{stats: map[string]gpuStat{
		"luid_b": {UtilizationPct: 98, UtilizationKnown: true},
	}}, time.Now())
	second := refresher.refreshIfDrifted(first, gpuSample{stats: map[string]gpuStat{
		"luid_b": {UtilizationPct: 98, UtilizationKnown: true},
	}}, time.Now().Add(gpuInventoryRefreshInterval))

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

	got := refresher.refreshIfDrifted(inventory, gpuSample{stats: map[string]gpuStat{
		"luid_5080_moved": {UtilizationPct: 98, UtilizationKnown: true},
		"luid_4090":       {UtilizationPct: 30, UtilizationKnown: true},
	}}, time.Now())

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
	drift := gpuSample{stats: map[string]gpuStat{"luid_b": {UtilizationPct: 98, UtilizationKnown: true}}}
	start := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)

	for elapsed := range 5 {
		refresher.refreshIfDrifted(inventory, drift, start.Add(time.Duration(elapsed)*time.Second))
	}
	assert.Equal(t, 1, detections, "one detection per refresh interval")
}

func TestGPUInventoryRefresher_KeepsInventoryWhenDetectionFindsNoGPU(t *testing.T) {
	refresher := newGPUInventoryRefresher(func() []GPUInfo { return nil })
	inventory := []GPUInfo{{Name: "GPU 0", statsKey: "luid_a"}}

	got := refresher.refreshIfDrifted(inventory, gpuSample{stats: map[string]gpuStat{
		"luid_b": {UtilizationPct: 98, UtilizationKnown: true},
	}}, time.Now())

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

// A render driver's GPU Engine instance reports activity on every host and no
// enumeration will ever list it. Requiring re-detection to explain every active
// reading would let that one permanently unexplainable key veto the repair of a
// real drifted GPU sitting beside it, which is the failure this watcher exists to
// fix. Accepting on progress instead lands the repair and leaves the phantom
// alone.
func TestGPUInventoryRefresher_RepairsADriftedAdapterBesideAnUnexplainableOne(t *testing.T) {
	start := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	inventory := []GPUInfo{{Name: "NVIDIA GeForce RTX 5080", VramBytes: 16 << 30, statsKey: "luid_stale"}}
	detections := 0
	refresher := newGPUInventoryRefresher(func() []GPUInfo {
		detections++
		// Detection skips software adapters, so the render driver never appears.
		return []GPUInfo{{Name: "NVIDIA GeForce RTX 5080", VramBytes: 16 << 30, statsKey: "luid_moved"}}
	})
	sampled := gpuSample{stats: map[string]gpuStat{
		"luid_moved": {UtilizationPct: 98, UtilizationKnown: true},
		"luid_render": {
			UtilizationPct:   3,
			UtilizationKnown: true,
		},
	}}

	got := refresher.refreshIfDrifted(inventory, sampled, start)

	require.Len(t, got, 1)
	assert.Equal(t, "luid_moved", got[0].statsKey,
		"a counter no enumeration can explain must not veto rekeying the GPU that moved")

	// The phantom keeps reporting activity, so the next pass triggers again and
	// must leave the repaired inventory in place rather than churn it.
	settled := refresher.refreshIfDrifted(got, sampled, start.Add(gpuInventoryRefreshInterval))
	assert.True(t, &settled[0] == &got[0],
		"once repaired, detection that only re-lists the same adapters must not replace the inventory")
	assert.Equal(t, 2, detections)
}

// macOS recovers an adapter that its startup enumeration missed by folding the
// collector's own re-enumeration into every response. A reading that served set
// already names is therefore not evidence of a stale inventory, and treating it as
// such would fork the hardware enumerator for a GPU the node already reports
// correctly. Windows and Linux never carry a recovered inventory, so this path is
// the raw inventory for them unchanged.
func TestGPUInventoryRefresher_DoesNotRedetectAnAdapterTheServedSetAlreadyNames(t *testing.T) {
	detections := 0
	refresher := newGPUInventoryRefresher(func() []GPUInfo {
		detections++
		return []GPUInfo{{Name: "Apple M4", statsKey: "ioreg:1c03"}}
	})
	// The startup pass enumerated nothing, and the collector has since recovered
	// the adapter from IORegistry.
	var inventory []GPUInfo
	recovered := []GPUInfo{{Name: "Apple M4", VramBytes: 32 << 30, statsKey: "ioreg:1c03"}}

	got := refresher.refreshIfDrifted(inventory, gpuSample{
		stats:     map[string]gpuStat{"ioreg:1c03": {UtilizationPct: 42, UtilizationKnown: true}},
		inventory: recovered,
	}, time.Now())

	assert.Equal(t, inventory, got, "the stored inventory is left alone; the response merge already serves this adapter")
	assert.Equal(t, 0, detections, "a reading the served set names is not drift")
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
	samples := make(chan gpuSample, 1)

	stopped := make(chan struct{})
	go func() {
		refreshGPUInventory(ctx, inventory, samples, refresher)
		close(stopped)
	}()

	samples <- gpuSample{stats: map[string]gpuStat{"luid_moved": {UtilizationPct: 98, UtilizationKnown: true}}}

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

// The watcher's only trigger is a published sample, so an unbroken stream of
// nothing must not cost a hardware enumeration. The real guarantee is structural
// rather than this window: refreshGPUInventory takes no interval and holds no
// timer, so reintroducing a poll would be a signature change that fails every call
// site. What this asserts is that no detection happens in a short idle stretch.
func TestRefreshGPUInventory_DetectsNothingWithoutASample(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	inventory := newGPUInventory([]GPUInfo{{Name: "NVIDIA GeForce RTX 5080", statsKey: "luid_stale"}})
	detections := 0
	refresher := newGPUInventoryRefresher(func() []GPUInfo {
		detections++
		return []GPUInfo{{Name: "NVIDIA GeForce RTX 5080", statsKey: "luid_moved"}}
	})
	// Unbuffered and never written: any detection would have to come from the
	// watcher deciding to look on its own.
	samples := make(chan gpuSample)

	go refreshGPUInventory(ctx, inventory, samples, refresher)

	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, 0, detections, "no sample means no reason to enumerate hardware")
	assert.Equal(t, "luid_stale", inventory.load()[0].statsKey)
	cancel()
}

// A sample that every inventoried adapter accounts for is the ordinary case, and
// it has to stay as cheap as doing nothing.
func TestRefreshGPUInventory_DetectsNothingForASampleThatAgreesWithTheInventory(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	inventory := newGPUInventory([]GPUInfo{{Name: "NVIDIA GeForce RTX 5080", statsKey: "luid_current"}})
	detections := 0
	refresher := newGPUInventoryRefresher(func() []GPUInfo {
		detections++
		return []GPUInfo{{Name: "NVIDIA GeForce RTX 5080", statsKey: "luid_moved"}}
	})
	samples := make(chan gpuSample, 1)

	go refreshGPUInventory(ctx, inventory, samples, refresher)

	for range 5 {
		samples <- gpuSample{stats: map[string]gpuStat{"luid_current": {UtilizationPct: 98, UtilizationKnown: true}}}
	}

	assert.Eventually(t, func() bool {
		return len(samples) == 0
	}, 2*time.Second, 5*time.Millisecond, "the watcher must drain the samples")
	assert.Equal(t, 0, detections, "readings the inventory already names are not drift")
	assert.Equal(t, "luid_current", inventory.load()[0].statsKey)
	cancel()
}
