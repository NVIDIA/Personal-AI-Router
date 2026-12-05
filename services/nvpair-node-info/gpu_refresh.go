// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// gpuInventoryRefreshInterval is the minimum spacing between hardware
// re-enumerations. It is a backoff, not the trigger: drift is recognized from
// readings the stats collector already publishes, and detection runs only when
// those readings point at an adapter the inventory does not name.
const gpuInventoryRefreshInterval = time.Minute

// gpuInventoryRefreshCheckInterval is how often the watcher compares live GPU
// readings against the inventory. Detection stays behind
// gpuInventoryRefreshInterval, so an adapter that stays unlisted cannot make
// detection run once per check.
const gpuInventoryRefreshCheckInterval = 5 * time.Second

// gpuInventory holds the static GPU inventory that responses are built from.
// Re-running detection replaces it whole, so an adapter's name, its total
// memory, and the key its dynamic readings join on always come from the same
// enumeration. Guarded because HTTP and IPC readers and the refresh watcher run
// concurrently with each other.
type gpuInventory struct {
	mu   sync.RWMutex
	gpus []GPUInfo
}

func newGPUInventory(gpus []GPUInfo) *gpuInventory {
	return &gpuInventory{gpus: gpus}
}

// load returns the current inventory. The result is read-only: every writer
// stores a whole new slice rather than mutating this one.
func (i *gpuInventory) load() []GPUInfo {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.gpus
}

func (i *gpuInventory) store(gpus []GPUInfo) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.gpus = gpus
}

// activeUninventoriedStatsKeys reports the stats keys the collector is reading
// real activity from that the static inventory does not name, sorted for stable
// logs and tests.
//
// This is the signature of a Windows adapter whose identity moved: an NVIDIA
// driver update reassigns the adapter's LUID, so PDH starts publishing the
// running GPU under a new key while the inventory keeps the key read at startup.
// Every join then misses, and the node reports a GPU with no memory use and no
// utilization however busy the card is.
//
// Only non-zero readings count. PDH publishes GPU Engine instances for the
// Microsoft Basic Render Driver, which static detection skips as a software
// adapter, so an unlisted key carrying idle readings is ordinary and must not
// look like an adapter the inventory is missing.
func activeUninventoriedStatsKeys(sampled map[string]gpuStat, inventory []GPUInfo) []string {
	reported := make(map[string]struct{}, len(inventory))
	for _, gpu := range inventory {
		if gpu.statsKey != "" {
			reported[gpu.statsKey] = struct{}{}
		}
	}
	var keys []string
	for key, stat := range sampled {
		if key == "" {
			continue
		}
		if _, ok := reported[key]; ok {
			continue
		}
		if !statHasReading(stat) {
			continue
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// statHasReading reports whether the collector measured something non-zero and
// vouches for it. Both halves matter: an unlisted adapter carrying only zeros is
// ordinary background noise, and a value whose provenance flag is unset is one
// the rest of the chain is not allowed to treat as a measurement, so it cannot
// justify re-enumerating hardware either.
func statHasReading(stat gpuStat) bool {
	return (stat.VRAMKnown && stat.VRAMUsed > 0) ||
		(stat.UtilizationKnown && stat.UtilizationPct > 0)
}

// gpuInventoryRefresher replaces the static GPU inventory when re-running
// hardware detection disagrees with it. It is not safe to re-run detection on a
// timer: the enumeration is the thing that went stale, so the evidence has to
// come from the live readings, and accepting whatever detection returns would
// keep re-running it forever whenever an unlisted adapter stays busy. Detection
// output is accepted only when it is non-empty, differs from the inventory it is
// repairing, and accounts for every reading the collector is actively taking —
// the live counters are the only evidence available about what hardware is
// really present.
type gpuInventoryRefresher struct {
	detect      func() []GPUInfo
	lastAttempt time.Time
}

func newGPUInventoryRefresher(detect func() []GPUInfo) *gpuInventoryRefresher {
	return &gpuInventoryRefresher{detect: detect}
}

// refreshIfDrifted returns the inventory to serve: the one it was given, unless
// re-running detection produced a set of adapters that explains every reading the
// collector is taking.
func (r *gpuInventoryRefresher) refreshIfDrifted(inventory []GPUInfo, sampled map[string]gpuStat, now time.Time) []GPUInfo {
	unlisted := activeUninventoriedStatsKeys(sampled, inventory)
	if len(unlisted) == 0 {
		return inventory
	}
	if !r.lastAttempt.IsZero() && now.Sub(r.lastAttempt) < gpuInventoryRefreshInterval {
		return inventory
	}
	r.lastAttempt = now

	detected := r.detect()
	if len(detected) == 0 {
		slog.Warn("GPU re-detection reported no adapters; keeping the current inventory",
			"unlisted_stats_keys", unlisted)
		return inventory
	}
	// A repaired inventory has to explain the readings that called for the repair.
	// That one rule covers both failure modes: an enumeration returning the
	// inventory it was given leaves the drifted reading unaccounted for, so
	// accepting it would rerun detection forever, and an enumeration returning
	// fewer adapters than the collector is still measuring would drop a live GPU
	// from every response while its counters keep arriving under the key just
	// dropped.
	// A repaired inventory has to explain the readings that called for the repair.
	// That one rule covers both failure modes: an enumeration returning the
	// inventory it was given leaves the drifted reading unaccounted for, so
	// accepting it would rerun detection forever, and an enumeration returning
	// fewer adapters than the collector is still measuring would drop a live GPU
	// from every response while its counters keep arriving under the key just
	// dropped.
	if stillUnexplained := activeUninventoriedStatsKeys(sampled, detected); len(stillUnexplained) > 0 {
		if slices.EqualFunc(inventory, detected, sameGPUIdentity) {
			// Ordinary rather than alarming: an adapter static detection
			// deliberately skips can report activity indefinitely.
			slog.Debug("GPU readings name an unlisted adapter and re-detection agrees with the inventory",
				"unlisted_stats_keys", unlisted)
		} else {
			slog.Warn("GPU re-detection left active readings unexplained; keeping the current inventory",
				"unlisted_stats_keys", unlisted,
				"still_unlisted_stats_keys", stillUnexplained,
				"previous_adapter_count", len(inventory),
				"detected_adapter_count", len(detected))
		}
		return inventory
	}
	slog.Info("refreshed GPU inventory after the operating system reassigned adapter identity",
		"unlisted_stats_keys", unlisted,
		"previous_adapter_count", len(inventory),
		"current_adapter_count", len(detected))
	return detected
}

// sameGPUIdentity compares adapters by everything the response publishes and the
// stats join depends on, so an inventory that differs in no observable way is
// not treated as a repair.
func sameGPUIdentity(a, b GPUInfo) bool {
	return a.Name == b.Name && a.VramBytes == b.VramBytes && a.statsKey == b.statsKey
}

// refreshGPUInventory watches the live GPU readings and republishes the static
// inventory whenever re-running detection repairs it. Detection is what went
// stale, so this never caches its own output: each pass starts from what the
// collector is actually reading. It returns when ctx ends.
func refreshGPUInventory(
	ctx context.Context,
	interval time.Duration,
	inventory *gpuInventory,
	sampled func() map[string]gpuStat,
	refresher *gpuInventoryRefresher,
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			inventory.store(refresher.refreshIfDrifted(inventory.load(), sampled(), time.Now()))
		}
	}
}
