// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strconv"

	"nvpair-shared/noderec"
)

// hostPoolID is the id of the pool that describes system RAM. It is used both
// for the pool itself and for every unified GPU attached to it, so there is one
// spelling for the pair to agree on. It is a response-local label, not an
// identity: it means "the host pool of this response".
const hostPoolID = "host"

// poolAvailableBytes derives one pool's published headroom: total − used when
// the ceiling and a sampled usage are both known. Zero means "publish
// nothing": a pool with an unknown ceiling, a usage the node never read, or
// usage at or above the ceiling all omit the field rather than report a
// figure a router could act on. The zero cases are deliberate — an unsampled
// usage must never become headroom, and a pool saturated at exactly zero
// available cannot be told apart from an unknown one on this wire
// (omitempty drops the zero). That last cost is accepted and documented in
// the spec rather than hidden.
func poolAvailableBytes(totalBytes, usedBytes uint64, usedSampled bool) uint64 {
	if totalBytes == 0 || !usedSampled || usedBytes >= totalBytes {
		return 0
	}
	return totalBytes - usedBytes
}

// buildMemoryPools derives the response's memory pools from the classified GPU
// inventory plus the host memory figures. The second result is one pool id per
// input GPU, index-aligned with gpus; an empty string means the GPU names no
// pool, so response assembly can assign ids back onto GPUs by position.
//
// Pool ids are response-local labels: never a join key across responses, never
// a metric-history key, and never a member of an equality comparison.
//
// A unified pool's UsedBytes is the host pressure figure and is deliberately
// not adjusted for GPU commitment. The spec's measurement — GPU commitment
// 45.37 GiB while system used was 43.39 GiB — shows the two are different
// measures of one pool rather than buckets of it, so any arithmetic combining
// them would be operating on a number macOS is concurrently moving.
//
// Headroom (AvailableBytes) follows the same rule shape for every pool:
// poolAvailableBytes over the pool's own two figures, gated on whether the
// usage figure was actually sampled — hostUsedSampled for the host/unified
// pool, the per-adapter bit for a device pool.
func buildMemoryPools(gpus []GPUInfo, hostTotal, hostUsed uint64, hostUsedSampled bool, gpuBudget uint64) ([]noderec.MemoryPool, []string) {
	ids := make([]string, len(gpus))
	pools := make([]noderec.MemoryPool, 0, len(gpus)+1)

	hasDevice := false
	hasUnified := false
	deviceOrdinal := 0
	for i, gpu := range gpus {
		switch gpu.poolKind {
		case noderec.MemoryPoolDevice:
			// A discrete GPU's VRAM is its own pool: nothing else draws on it,
			// so it is never merged into the host pool.
			hasDevice = true
			id := "device:" + strconv.Itoa(deviceOrdinal)
			pools = append(pools, noderec.MemoryPool{
				ID:             id,
				Kind:           noderec.MemoryPoolDevice,
				TotalBytes:     gpu.VramBytes,
				UsedBytes:      gpu.VramUsedBytes,
				AvailableBytes: poolAvailableBytes(gpu.VramBytes, gpu.VramUsedBytes, gpu.vramUsedSampled),
			})
			ids[i] = id
			deviceOrdinal++
		case noderec.MemoryPoolUnified:
			// A unified GPU draws on the host pool, so it names that pool
			// directly. hostPoolID is the single spelling shared with the pool
			// appended below: the two must agree, or the response would name a
			// GPU as attached to a pool the response does not contain.
			hasUnified = true
			ids[i] = hostPoolID
		default:
			// Unclassified — or a kind no detector assigns a GPU, such as
			// MemoryPoolHost. The GPU names no pool: claiming one it does not
			// provably belong to would be a worse report than an omission.
			ids[i] = ""
		}
	}

	// No GPU claims a pool and host RAM is unknown: there is nothing to report.
	if !hasDevice && hostTotal == 0 && !hasUnified {
		return nil, ids
	}

	// The host pool describes system RAM. It is unified exactly when at least
	// one GPU draws on it; otherwise it is plain host memory.
	kind := noderec.MemoryPoolHost
	if hasUnified {
		kind = noderec.MemoryPoolUnified
	}
	host := noderec.MemoryPool{
		ID:             hostPoolID,
		Kind:           kind,
		TotalBytes:     hostTotal,
		UsedBytes:      hostUsed,
		AvailableBytes: poolAvailableBytes(hostTotal, hostUsed, hostUsedSampled),
	}
	if kind == noderec.MemoryPoolUnified {
		// The budget is the share of the unified pool GPUs may draw. It is only
		// ever set on a unified pool, and zero means the producer published
		// none, which the wire omits.
		host.GPUBudgetBytes = gpuBudget
	}
	pools = append(pools, host)
	return pools, ids
}

// poolKindForDesc classifies a DXGI adapter by its dedicated video memory:
// an adapter with dedicated VRAM is a discrete GPU, so it gets a device pool;
// an adapter reporting zero dedicated memory stays unclassified and claims no
// pool. It never returns MemoryPoolUnified. Zero does not prove independence —
// DedicatedVideoMemory counts memory not shared with the CPU, so an integrated
// GPU that reserves none legitimately reports it — but Windows publishes no
// figure for the share of RAM a GPU may draw (gpuPoolBudgetBytes is zero off
// darwin). A unified claim would therefore offer a pool sized by all of system
// RAM with no bound on the GPU's share, while WDDM caps that surface below RAM:
// a false figure, not an unproven one, and worse for any router acting on it.
// Software adapters (DXGI_ADAPTER_FLAG_SOFTWARE) are already skipped by the
// caller before it consults this.
func poolKindForDesc(dedicatedVideoMemory uint64) noderec.MemoryPoolKind {
	if dedicatedVideoMemory > 0 {
		return noderec.MemoryPoolDevice
	}
	return noderec.MemoryPoolKind("")
}
