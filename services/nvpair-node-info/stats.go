// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"math"
	"strings"
	"time"
)

// gpuStat is the per-adapter dynamic state the service layers on top of the
// static detectGPUs() output. Each *Known flag records whether the underlying
// OS counter actually answered for that field, so a missing reading stays
// distinct from a measured zero. Downstream code drops unknown fields from
// JSON, and consumers must not treat an unknown utilization as an idle GPU:
// the scheduler reads low utilization as evidence that a node is free, so an
// unmeasured GPU reported as idle attracts the cluster's traffic.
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
