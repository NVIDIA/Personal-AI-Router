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

// gpuInventoryRefreshInterval is the floor between two hardware
// re-enumerations. Nothing schedules detection: it runs only when a published
// sample carries activity under an adapter the inventory does not name. What
// this constant bounds is drift that re-enumeration cannot repair, which
// re-triggers detection once per interval for as long as those readings keep
// arriving — the Microsoft Basic Render Driver reports GPU Engine activity
// forever, so without this floor a host would fork a hardware enumerator on
// every one-second sample.
const gpuInventoryRefreshInterval = time.Minute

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
// hardware detection disagrees with it. It never schedules itself: the
// enumeration is the thing that went stale, so the evidence for re-running it
// has to come from the live readings, and accepting whatever detection returns
// would keep re-running it forever whenever an unlisted adapter stays busy.
//
// Detection output is accepted only when it is non-empty and explains strictly
// more of the active readings than the inventory it would replace already does.
type gpuInventoryRefresher struct {
	detect func() []GPUInfo
	// lastAttempt is owned by the single goroutine that runs
	// refreshGPUInventory, the only production caller of refreshIfDrifted. A
	// second caller would need this guarded or moved behind that goroutine, and
	// the current suite would not catch the race.
	lastAttempt time.Time
}

func newGPUInventoryRefresher(detect func() []GPUInfo) *gpuInventoryRefresher {
	return &gpuInventoryRefresher{detect: detect}
}

// refreshIfDrifted returns the inventory to serve: the one it was given, unless
// re-running detection produced a set of adapters that explains more of the
// readings the collector is actively taking than the served set already did.
func (r *gpuInventoryRefresher) refreshIfDrifted(inventory []GPUInfo, sample gpuSample, now time.Time) []GPUInfo {
	// Judge the readings against what the node actually serves rather than the raw
	// inventory. buildResponseAt folds in any adapters the collector enumerated, so
	// on macOS a reading can already be accounted for by a recovered adapter the
	// startup pass missed, and treating that as drift would re-run detection for
	// something the responses already show.
	//
	// Only macOS carries a recovered inventory. Windows and Linux leave the slice
	// nil, so they read the stored inventory directly instead of paying per second
	// for a copy that returns its input; served may alias the stored slice only
	// because everything below reads it and nothing writes it. mergeGPUInventory
	// copies, so a merged result is never the slice buildResponseAt mutates.
	served := inventory
	if len(sample.inventory) > 0 {
		served = mergeGPUInventory(inventory, sample.inventory)
	}
	unlisted := activeUninventoriedStatsKeys(sample.stats, served)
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
	stillUnexplained := activeUninventoriedStatsKeys(sample.stats, detected)
	if !repairExplainsMore(unlisted, stillUnexplained) {
		if slices.EqualFunc(served, detected, sameGPUIdentity) {
			// Ordinary rather than alarming: an adapter static detection
			// deliberately skips can report activity indefinitely.
			slog.Debug("GPU readings name an unlisted adapter and re-detection agrees with the inventory",
				"unlisted_stats_keys", unlisted)
		} else {
			slog.Warn("GPU re-detection did not improve on the current inventory; keeping it",
				"unlisted_stats_keys", unlisted,
				"still_unlisted_stats_keys", stillUnexplained,
				"previous_adapter_count", len(served),
				"detected_adapter_count", len(detected))
		}
		return inventory
	}
	slog.Info("refreshed GPU inventory after the operating system reassigned adapter identity",
		"unlisted_stats_keys", unlisted,
		"still_unlisted_stats_keys", stillUnexplained,
		"previous_adapter_count", len(served),
		"current_adapter_count", len(detected))
	return detected
}

// repairExplainsMore reports whether a re-detected inventory accounts for the
// active readings better than the one it would replace: every reading it still
// misses was already missed before, and it misses at least one reading fewer.
// Comparing progress rather than requiring completeness is what lets a repair
// land at all, because one permanently foreign counter — the Basic Render
// Driver's GPU Engine instance — can never be explained by any enumeration, and
// demanding completeness would veto the drifted GPU beside it for the life of the
// process.
//
// Requiring that the miss list actually shrink still rejects both bad
// enumerations: output identical to the current inventory leaves the miss list
// unchanged, and accepting it would re-run detection forever; an enumeration
// that lost an adapter still being measured turns a previously explained key into
// a new miss. Both inputs come from activeUninventoriedStatsKeys, which returns
// them sorted for stable logs and tests.
func repairExplainsMore(unlisted, stillUnexplained []string) bool {
	if len(stillUnexplained) >= len(unlisted) {
		return false
	}
	for _, key := range stillUnexplained {
		if !slices.Contains(unlisted, key) {
			return false
		}
	}
	return true
}

// sameGPUIdentity compares adapters by everything the response publishes and the
// stats join depends on, so an inventory that differs in no observable way is
// not treated as a repair.
func sameGPUIdentity(a, b GPUInfo) bool {
	return a.Name == b.Name && a.VramBytes == b.VramBytes && a.statsKey == b.statsKey
}

// refreshGPUInventory republishes the static inventory whenever re-running
// detection repairs it. It is driven entirely by the samples the collectors
// publish: it holds no timer, takes no pass, and does no work until a sample
// arrives, so a host whose collector never produces a GPU reading never wakes
// it, and each pass reads the very sample that caused it rather than a fresher
// one someone else pulled.
//
// Detection runs here, never on a collector's goroutine: it asks the operating
// system for hardware, which takes up to its three-second timeout, and blocking
// a collector would stall CPU and memory telemetry along with it. Detection is
// what went stale, so this never caches its own output — every pass starts from
// the readings that arrived. It returns when ctx ends.
//
// On macOS it is inert by construction, and that is deliberate rather than an
// oversight: that collector derives its readings and its inventory from the same
// IORegistry records, so every reading key is already in the served set and drift
// is never reported there. A macOS adapter that the startup enumeration missed is
// recovered by mergeGPUInventory instead. The watcher exists for the platform with
// no second reader — Windows, where the operating system reassigns adapter
// identity under a running process.
func refreshGPUInventory(
	ctx context.Context,
	inventory *gpuInventory,
	samples <-chan gpuSample,
	refresher *gpuInventoryRefresher,
) {
	for {
		select {
		case <-ctx.Done():
			return
		case sampled := <-samples:
			inventory.store(refresher.refreshIfDrifted(inventory.load(), sampled, time.Now()))
		}
	}
}
