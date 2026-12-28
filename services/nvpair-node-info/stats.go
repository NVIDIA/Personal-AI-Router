// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"math"
	"strings"
	"time"
)

// gpuStat is the per-adapter dynamic state the service layers on top of the
// static detectGPUs() output. Each *Known flag records whether the underlying OS
// counter actually answered for that field, so a missing reading stays distinct
// from a measured zero and downstream code drops unknown fields from JSON. The
// routing consequence of that distinction is stated once, under "Edge case —
// unmatched adapter" in spec.md.
type gpuStat struct {
	VRAMUsed         uint64
	VRAMKnown        bool
	UtilizationPct   uint32
	UtilizationKnown bool
}

// statsSnapshot is the dynamic bundle the HTTP handler reads without locking.
// Darwin combines independently published system and GPU samples so a slow
// ioreg call cannot delay CPU or memory telemetry.
// GPUInventory is normally nil. The Darwin collector populates it from its
// retrying ioreg sample so a transient startup enumeration failure can recover
// without restarting the service.
//
// Unsupported collectors publish a zero-valued snapshot — GPU is a nil map
// (omitempty semantics for downstream lookups come from the per-GPU omitempty
// tags, not from an empty-map check here), CPUUtilPct is 0, MemUsedBytes is 0.
// buildResponse treats each subsystem's zero-value as "unknown" and drops the
// corresponding field per the normal omitempty rules.
type statsSnapshot struct {
	GPU          map[string]gpuStat
	GPUInventory []GPUInfo
	// GPUSampledAt is the collection time of the latest usable GPU
	// utilization sample. A zero value means no usable sample has ever been
	// collected. Failed collection attempts retain the previous timestamp so
	// consumers can distinguish stale telemetry from freshly sampled data.
	GPUSampledAt time.Time
	CPUUtilPct   uint32
	MemUsedBytes uint64
	// MemUsedKnown records whether the OS supplied the system-memory reading.
	// Unified-memory GPUs take vram_used_bytes from it, so their VRAM provenance
	// follows this flag rather than the per-adapter one.
	MemUsedKnown bool
}

// applyGPUStats publishes a usable GPU sample or preserves the last usable
// sample after a failed collection. Before the first usable sample, callers may
// still publish partial dynamic fields (for example VRAM usage) with a zero
// sampledAt; those fields remain display-only until utilization becomes valid.
func applyGPUStats(previous statsSnapshot, next *statsSnapshot, sampled map[string]gpuStat, sampledAt time.Time) {
	if sampledAt.IsZero() && !previous.GPUSampledAt.IsZero() {
		next.GPU = previous.GPU
		next.GPUSampledAt = previous.GPUSampledAt
		return
	}
	next.GPU = sampled
	next.GPUSampledAt = sampledAt
}

// gpuSample is one published per-adapter reading set, together with any GPU
// inventory the collector enumerated in the same pass. GPUInventory is nil on
// every platform but macOS, whose collector re-enumerates IORegistry per pass so
// a failed startup enumeration can recover. It matters to the reader because
// buildResponseAt folds it into every response: a reading the served set already
// names is not evidence that the static inventory went stale.
type gpuSample struct {
	stats     map[string]gpuStat
	inventory []GPUInfo
}

// gpuSamplePublisher is the event side of the GPU sample stream every platform
// collector shares. Its only consumer is the inventory watcher, which needs each
// sample as it lands so that it reacts to a reading that arrived rather than
// asking on a schedule.
//
// The buffer holds one sample on purpose: a publish that had to wait for a slow
// watcher would delay the collector, whose same tick carries CPU and memory
// telemetry. It is a single-slot latest-value channel, the same shape as
// enginesettings.Hub, so a reader that falls behind is handed the newest reading
// instead of a backlog it no longer wants.
type gpuSamplePublisher struct {
	samples chan gpuSample
}

func newGPUSamplePublisher() gpuSamplePublisher {
	return gpuSamplePublisher{samples: make(chan gpuSample, 1)}
}

// publishGPUSample announces the GPU sample a collector has just stored. Call it
// after the atomic store, so a watcher that wakes immediately reads a published
// sample. A pass that carried no GPU reading is not a change to anything, so it is
// not announced and a host with no GPU never wakes the watcher. Emptiness rather
// than nilness is what that pass looks like: the collectors build a fresh empty
// map per tick, so a nil check would never fire on Linux and rarely on Windows.
//
// A full slot is replaced rather than left alone, keeping the newest reading for
// the watcher. Both sends are non-blocking, so a collector built without
// newGPUSamplePublisher and its nil channel is harmless rather than fatal.
func (p *gpuSamplePublisher) publishGPUSample(sample gpuSample) {
	if len(sample.stats) == 0 {
		return
	}
	select {
	case <-p.samples:
	default:
	}
	select {
	case p.samples <- sample:
	default:
	}
}

// gpuSamples returns the stream of published GPU samples. Each reading set and
// inventory is the one the collector published and is immutable after
// publication — every collector allocates fresh per pass rather than mutating the
// previous one — so a receiver may read them from another goroutine.
func (p *gpuSamplePublisher) gpuSamples() <-chan gpuSample {
	return p.samples
}

// parseEngineInstance pulls the adapter-LUID key and the engine-type tag
// out of a PDH "GPU Engine" counter instance name, which looks like:
//
//	pid_1234_luid_0x00000000_0x000054f0_phys_0_eng_0_engtype_3D
//
// We need the LUID portion to join against luidKey() (which is how the
// DXGI-enumerated adapters identify themselves) and the engine-type to
// bucket utilization before the across-engine max. The returned luidKey
// is lowercase to match the normalization the VRAM counter reader does
// on its side, so both counter streams key into the same adapter map.
//
// Lives in a platform-neutral file (no build tag) so it's unit-testable
// on any host — the string format is stable across Windows versions and
// doesn't touch the PDH API itself.
func parseEngineInstance(s string) (luidKey, engtype string, ok bool) {
	s = strings.ToLower(s)
	luidIdx := strings.Index(s, "luid_")
	if luidIdx < 0 {
		return "", "", false
	}
	rest := s[luidIdx:]
	luidKey, _, ok = strings.Cut(rest, "_eng_")
	if !ok {
		return "", "", false
	}
	const typeMarker = "_engtype_"
	_, engtype, ok = strings.Cut(rest, typeMarker)
	if !ok {
		return "", "", false
	}
	if engtype == "" {
		return "", "", false
	}
	return luidKey, engtype, true
}

// gpuStatsFromCounters joins the per-adapter counter streams into dynamic GPU
// state, recording which stream supplied each field so that an unanswered
// counter stays unknown rather than reading as a measured zero. Keys must
// already be normalized to the form GPUInfo.statsKey uses.
func gpuStatsFromCounters(vram map[string]uint64, utilization map[string]uint32) map[string]gpuStat {
	out := make(map[string]gpuStat, len(vram)+len(utilization))
	for key, used := range vram {
		out[key] = gpuStat{VRAMUsed: used, VRAMKnown: true}
	}
	for key, pct := range utilization {
		stat := out[key]
		stat.UtilizationPct = pct
		stat.UtilizationKnown = true
		out[key] = stat
	}
	return out
}

// aggregateUtilization implements Task Manager's "overall GPU %" calc:
//
//  1. Sum per-process percentages within each (luid, engine-type) bucket.
//     Two apps each running the 3D engine at 30 % really is 60 % engine
//     load; the PDH counter is per-process-time, so summing is correct.
//  2. Clamp each bucket to 100. Sampling jitter can occasionally push a
//     bucket slightly over, and we don't want to surface >100 % to users.
//  3. Take the max across engine types for each luid. The number users
//     recognize as "the GPU is busy" is the busiest engine on that adapter,
//     not the average — a compute-bound ML job with an idle 3D engine is
//     still a fully-busy GPU.
//
// Result is rounded to whole percent. Sub-percent precision is below the
// visual resolution of any reasonable UI and would only generate noisy
// node/updated events from the change-detection plumbing downstream.
func aggregateUtilization(items map[string]float64) map[string]uint32 {
	byEngine := map[string]map[string]float64{}
	for instance, v := range items {
		luid, engtype, ok := parseEngineInstance(instance)
		if !ok || v < 0 {
			continue
		}
		m := byEngine[luid]
		if m == nil {
			m = map[string]float64{}
			byEngine[luid] = m
		}
		m[engtype] += v
	}
	out := make(map[string]uint32, len(byEngine))
	for luid, m := range byEngine {
		var maxPct float64
		for _, p := range m {
			if p > 100 {
				p = 100
			}
			if p > maxPct {
				maxPct = p
			}
		}
		out[luid] = uint32(math.Round(maxPct))
	}
	return out
}
