// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/noderec"
)

// TestBuildMemoryPools_AppleSiliconYieldsOneUnifiedPool pins the headline case:
// an Apple Silicon GPU shares the host's unified memory, so the response carries
// one pool describing that shared memory — not a fabricated VRAM total reported
// next to system RAM. The pool carries the host figures plus the published GPU
// budget, and the GPU is assigned that pool by position.
func TestBuildMemoryPools_AppleSiliconYieldsOneUnifiedPool(t *testing.T) {
	gpus := []GPUInfo{
		{Name: "Apple M2 Max", poolKind: noderec.MemoryPoolUnified, VramBytes: 60129542144, VramUsedBytes: 48758800384},
	}

	pools, ids := buildMemoryPools(gpus, 68719476736, 46552981504, true, 60129542144)

	require.Len(t, pools, 1, "a unified GPU shares the host memory: exactly one pool")
	assert.Equal(t, noderec.MemoryPool{
		ID:             "host",
		Kind:           noderec.MemoryPoolUnified,
		TotalBytes:     68719476736,
		UsedBytes:      46552981504,
		AvailableBytes: 22166495232,
		GPUBudgetBytes: 60129542144,
	}, pools[0])
	assert.Equal(t, []string{"host"}, ids)
}

// TestBuildMemoryPools_DiscreteGPUKeepsSeparateDeviceAndHostPools pins the
// discrete-GPU case: a GPU with its own VRAM gets a device pool of its own, and
// system RAM stays a separate host pool. Nothing is merged or summed across the
// two, and a device pool never carries a GPU budget.
func TestBuildMemoryPools_DiscreteGPUKeepsSeparateDeviceAndHostPools(t *testing.T) {
	gpus := []GPUInfo{
		{poolKind: noderec.MemoryPoolDevice, VramBytes: 25757220864, VramUsedBytes: 8791484826, vramUsedSampled: true},
	}

	pools, ids := buildMemoryPools(gpus, 68719476736, 21583272346, true, 0)

	require.Len(t, pools, 2, "a discrete GPU keeps its VRAM apart from system RAM")
	assert.Equal(t, noderec.MemoryPool{
		ID:             "device:0",
		Kind:           noderec.MemoryPoolDevice,
		TotalBytes:     25757220864,
		UsedBytes:      8791484826,
		AvailableBytes: 16965736038,
	}, pools[0])
	assert.Equal(t, uint64(0), pools[0].GPUBudgetBytes, "a device pool never carries a budget")
	assert.Equal(t, noderec.MemoryPool{
		ID:             "host",
		Kind:           noderec.MemoryPoolHost,
		TotalBytes:     68719476736,
		UsedBytes:      21583272346,
		AvailableBytes: 47136204390,
	}, pools[1])
	assert.Equal(t, []string{"device:0"}, ids)
}

// TestBuildMemoryPools_PublishedBudgetStaysOffNonUnifiedPools pins that
// gpu_budget_bytes is a unified-pool-only field even when the host publishes
// one: a device-classified GPU keeps its own pool, system RAM stays a plain
// host pool, and neither carries a GPU share.
//
// The nonzero gpuBudget here is the point, and no other device-pool fixture in
// this file substitutes for it: the three pure-device cases
// (DiscreteGPU..., HostRAMUnknown..., TwoDeviceGPUs...) pass budget 0, where
// an ungated assignment is invisible because it sets a zero onto a zero, and
// MixedInventory... passes a nonzero budget but its host pool is unified, so
// the ungated assignment writes the same value the gated one does. This is the
// only fixture combining a device-classified GPU, a published nonzero budget,
// and a plain host pool — a Mac with a discrete adapter and a readable wired
// limit — where the ungated shape would publish a kind "host" pool claiming a
// GPU share on a pool no GPU attaches to.
func TestBuildMemoryPools_PublishedBudgetStaysOffNonUnifiedPools(t *testing.T) {
	gpus := []GPUInfo{
		{poolKind: noderec.MemoryPoolDevice, VramBytes: 25757220864, VramUsedBytes: 8791484826},
	}

	pools, _ := buildMemoryPools(gpus, 68719476736, 21583272346, true, 60129542144)

	require.Len(t, pools, 2, "one device pool, then the plain host pool")
	assert.Equal(t, noderec.MemoryPoolDevice, pools[0].Kind)
	assert.Equal(t, uint64(0), pools[0].GPUBudgetBytes, "a device pool never carries a budget, published or not")
	assert.Equal(t, noderec.MemoryPoolHost, pools[1].Kind, "no unified GPU: the host pool stays plain host memory")
	assert.Equal(t, uint64(0), pools[1].GPUBudgetBytes, "a host pool with no unified GPU carries no GPU share")
}

// TestBuildMemoryPools_TwoUnifiedGPUsShareOnePoolAndIDsEachGPUOnce pins that
// two unified GPUs describe the same shared memory: they share one host pool,
// but each GPU still gets its own id entry, because response assembly assigns
// pool ids back onto GPUs by position.
func TestBuildMemoryPools_TwoUnifiedGPUsShareOnePoolAndIDsEachGPUOnce(t *testing.T) {
	gpus := []GPUInfo{
		{poolKind: noderec.MemoryPoolUnified},
		{poolKind: noderec.MemoryPoolUnified},
	}

	pools, ids := buildMemoryPools(gpus, 68719476736, 46552981504, true, 60129542144)

	require.Len(t, pools, 1, "both unified GPUs draw on the same shared memory: one pool")
	assert.Equal(t, noderec.MemoryPool{
		ID:             "host",
		Kind:           noderec.MemoryPoolUnified,
		TotalBytes:     68719476736,
		UsedBytes:      46552981504,
		AvailableBytes: 22166495232,
		GPUBudgetBytes: 60129542144,
	}, pools[0])
	assert.Equal(t, []string{"host", "host"}, ids, "each GPU still gets its own id entry, by position")
}

// TestBuildMemoryPools_UnifiedPoolWithoutBudgetOmitsItAndKeepsPool pins the
// degraded case: when the producer publishes no GPU budget, the unified pool
// survives with its kind, and the wire omits gpu_budget_bytes rather than
// reporting an absent budget as a real zero figure.
func TestBuildMemoryPools_UnifiedPoolWithoutBudgetOmitsItAndKeepsPool(t *testing.T) {
	gpus := []GPUInfo{
		{Name: "Apple M2 Max", poolKind: noderec.MemoryPoolUnified, VramBytes: 60129542144, VramUsedBytes: 48758800384},
	}

	pools, _ := buildMemoryPools(gpus, 68719476736, 46552981504, true, 0)

	require.Len(t, pools, 1, "a missing budget does not erase the pool")
	assert.Equal(t, noderec.MemoryPoolUnified, pools[0].Kind)
	assert.Equal(t, uint64(0), pools[0].GPUBudgetBytes)

	body, err := json.Marshal(pools)
	require.NoError(t, err, "marshal pools")
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(body, &decoded), "decode marshaled pools")
	require.Len(t, decoded, 1)
	assert.NotContains(t, decoded[0], "gpu_budget_bytes", "an unset budget must be omitted, not zero-filled")
	assert.Equal(t, "unified", decoded[0]["kind"], "the pool kind survives without a budget")
}

// TestBuildMemoryPools_HostRAMUnknownStillCarriesDevicePool pins that unknown
// host RAM does not erase the discrete GPU's pool: the device pool is still
// reported, and the host pool is returned with a zero total — an absent total
// is a defined state, not a reason to drop the GPU's own memory.
func TestBuildMemoryPools_HostRAMUnknownStillCarriesDevicePool(t *testing.T) {
	gpus := []GPUInfo{
		{poolKind: noderec.MemoryPoolDevice, VramBytes: 25757220864},
	}

	pools, ids := buildMemoryPools(gpus, 0, 0, false, 0)

	require.Len(t, pools, 2, "the device pool survives unknown host RAM")
	assert.Equal(t, noderec.MemoryPool{
		ID:         "device:0",
		Kind:       noderec.MemoryPoolDevice,
		TotalBytes: 25757220864,
	}, pools[0])
	assert.Equal(t, "host", pools[1].ID)
	assert.Equal(t, uint64(0), pools[1].TotalBytes)
	assert.Equal(t, []string{"device:0"}, ids)
}

// TestBuildMemoryPools_UnclassifiedGPUGetsNoPool pins that a GPU the platform
// detectors could not classify names no pool of its own: the response keeps the
// host pool for system RAM, but the GPU is not claimed into a pool it does not
// provably belong to.
func TestBuildMemoryPools_UnclassifiedGPUGetsNoPool(t *testing.T) {
	gpus := []GPUInfo{
		{}, // no poolKind: the platform detectors did not classify this GPU
	}

	pools, ids := buildMemoryPools(gpus, 68719476736, 46552981504, true, 0)

	assert.Equal(t, []string{""}, ids, "an unclassified GPU names no pool")
	require.Len(t, pools, 1, "only the host pool remains")
	assert.Equal(t, noderec.MemoryPool{
		ID:             "host",
		Kind:           noderec.MemoryPoolHost,
		TotalBytes:     68719476736,
		UsedBytes:      46552981504,
		AvailableBytes: 22166495232,
	}, pools[0])
}

// TestBuildMemoryPools_CPUOnlyHostReportsOneHostPool pins the CPU-only node:
// with no GPU at all, the response carries exactly one pool of system RAM,
// kind host and with no GPU budget. This is the shape a unified GPU must not
// collapse into, and the shape the node card renders as today's CPU + RAM.
func TestBuildMemoryPools_CPUOnlyHostReportsOneHostPool(t *testing.T) {
	pools, ids := buildMemoryPools(nil, 68719476736, 46552981504, true, 0)

	require.Len(t, pools, 1, "system RAM is the only pool on a host with no GPU")
	assert.Equal(t, noderec.MemoryPool{
		ID:             "host",
		Kind:           noderec.MemoryPoolHost,
		TotalBytes:     68719476736,
		UsedBytes:      46552981504,
		AvailableBytes: 22166495232,
	}, pools[0])
	require.Empty(t, ids, "no GPU means no pool ids to assign")
}

// TestBuildMemoryPools_NoClassifiedGPUAndNoHostRAMReportsNothing pins the only
// case that yields no pools: nothing classified, and host RAM introspection
// failed. Anything else must still report a pool, because an absent figure and
// a figure of zero are different claims on the wire.
func TestBuildMemoryPools_NoClassifiedGPUAndNoHostRAMReportsNothing(t *testing.T) {
	gpus := []GPUInfo{{}, {}}

	pools, ids := buildMemoryPools(gpus, 0, 0, false, 0)

	assert.Empty(t, pools, "nothing classified and no host RAM: there is nothing to report")
	assert.Equal(t, []string{"", ""}, ids, "the id list stays index-aligned with the GPUs")
}

// TestBuildMemoryPools_TwoDeviceGPUsGetDistinctOrdinalIDs pins that two
// discrete GPUs get separate device pools with distinct ordinal ids, so each
// GPU's memory is reported against its own ceiling instead of one shared
// figure.
func TestBuildMemoryPools_TwoDeviceGPUsGetDistinctOrdinalIDs(t *testing.T) {
	gpus := []GPUInfo{
		{poolKind: noderec.MemoryPoolDevice, VramBytes: 25757220864, VramUsedBytes: 8791484826, vramUsedSampled: true},
		{poolKind: noderec.MemoryPoolDevice, VramBytes: 12884901888, VramUsedBytes: 2147483648, vramUsedSampled: true},
	}

	pools, ids := buildMemoryPools(gpus, 0, 0, false, 0)

	assert.Equal(t, []string{"device:0", "device:1"}, ids)
	var devicePools []noderec.MemoryPool
	for _, p := range pools {
		if p.Kind == noderec.MemoryPoolDevice {
			devicePools = append(devicePools, p)
		}
	}
	require.Len(t, devicePools, 2, "each discrete GPU gets its own device pool")
	assert.Equal(t, noderec.MemoryPool{
		ID:             "device:0",
		Kind:           noderec.MemoryPoolDevice,
		TotalBytes:     25757220864,
		UsedBytes:      8791484826,
		AvailableBytes: 16965736038,
	}, devicePools[0])
	assert.Equal(t, noderec.MemoryPool{
		ID:             "device:1",
		Kind:           noderec.MemoryPoolDevice,
		TotalBytes:     12884901888,
		UsedBytes:      2147483648,
		AvailableBytes: 10737418240,
	}, devicePools[1])
}

// TestBuildMemoryPools_MixedInventoryKeepsDevicePoolApartFromUnifiedHost pins
// the shape where the ordinal rule and the pool rule both matter: a host with
// both a unified GPU and a discrete one. The discrete GPU keeps its own pool
// and the host pool is still unified, because at least one GPU shares it. The
// device ordinal counts device pools, not positions in the input, so the
// discrete GPU second in the input is still device:0 — written down here rather
// than left to prose.
func TestBuildMemoryPools_MixedInventoryKeepsDevicePoolApartFromUnifiedHost(t *testing.T) {
	gpus := []GPUInfo{
		{Name: "Apple M2 Max", poolKind: noderec.MemoryPoolUnified, VramBytes: 60129542144, VramUsedBytes: 48758800384},
		{Name: "Discrete eGPU", poolKind: noderec.MemoryPoolDevice, VramBytes: 25757220864, VramUsedBytes: 8791484826, vramUsedSampled: true},
	}

	pools, ids := buildMemoryPools(gpus, 68719476736, 46552981504, true, 60129542144)

	require.Len(t, pools, 2, "one device pool, then the unified host pool")
	assert.Equal(t, noderec.MemoryPool{
		ID:             "device:0",
		Kind:           noderec.MemoryPoolDevice,
		TotalBytes:     25757220864,
		UsedBytes:      8791484826,
		AvailableBytes: 16965736038,
	}, pools[0])
	assert.Equal(t, noderec.MemoryPool{
		ID:             hostPoolID,
		Kind:           noderec.MemoryPoolUnified,
		TotalBytes:     68719476736,
		UsedBytes:      46552981504,
		AvailableBytes: 22166495232,
		GPUBudgetBytes: 60129542144,
	}, pools[1], "a discrete GPU alongside does not un-unify the host pool")
	assert.Equal(t, []string{hostPoolID, "device:0"}, ids)

	// Every id a GPU names must exist among the pools, or the response
	// describes an attachment to a pool it never published.
	for i, id := range ids {
		if id == "" {
			continue
		}
		var found bool
		for _, pool := range pools {
			if pool.ID == id {
				found = true
				break
			}
		}
		assert.True(t, found, "GPU %d names pool %q, which the response does not contain", i, id)
	}
}

// TestBuildMemoryPools_UnifiedGPUWithoutHostRAMStillEmitsPool pins that the
// unified case does not need host RAM to be known: the GPU's shared pool is
// still the true description of its memory, with an absent total, rather than
// collapsing to no pools at all.
func TestBuildMemoryPools_UnifiedGPUWithoutHostRAMStillEmitsPool(t *testing.T) {
	gpus := []GPUInfo{
		{Name: "Apple M2 Max", poolKind: noderec.MemoryPoolUnified, VramBytes: 60129542144, VramUsedBytes: 48758800384},
	}

	pools, ids := buildMemoryPools(gpus, 0, 0, false, 60129542144)

	require.Len(t, pools, 1, "unknown host RAM does not erase the shared pool")
	assert.Equal(t, noderec.MemoryPool{
		ID:             hostPoolID,
		Kind:           noderec.MemoryPoolUnified,
		GPUBudgetBytes: 60129542144,
	}, pools[0])
	assert.Equal(t, []string{hostPoolID}, ids)
}

// TestBuildMemoryPools_PublishesHeadroomAsTotalMinusUsed pins the headline
// rule: a pool whose ceiling and sampled usage are both known publishes
// total − used. The fixture is the measured triple from this host —
// 68719476736 total, 37404884992 used — so the arithmetic is a machine's,
// not a guess: 68719476736 − 37404884992 = 31314591744 (29.16 GiB). The wire
// assertion pins the snake_case spelling the bridge consumes.
func TestBuildMemoryPools_PublishesHeadroomAsTotalMinusUsed(t *testing.T) {
	pools, _ := buildMemoryPools(nil, 68719476736, 37404884992, true, 0)

	require.Len(t, pools, 1, "a host with no GPU reports one pool")
	assert.Equal(t, uint64(31314591744), pools[0].AvailableBytes,
		"headroom must be exactly total minus used")

	body, err := json.Marshal(pools)
	require.NoError(t, err, "marshal pools")
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(body, &decoded), "decode marshaled pools")
	require.Len(t, decoded, 1)
	assert.Equal(t, float64(31314591744), decoded[0]["available_bytes"],
		"the headroom must travel on the wire under its snake_case key")
}

// TestBuildMemoryPools_PublishesNoHeadroomForAHostPoolWithUnsampledUsage pins
// review focus #1: a host pool with a known ceiling but unsampled usage
// publishes its total and no headroom — never the ceiling reported as free.
// hostUsed == 0 is deliberate: an unsampled zero must not become "all of it",
// which is exactly the arithmetic the provenance bit exists to refuse.
func TestBuildMemoryPools_PublishesNoHeadroomForAHostPoolWithUnsampledUsage(t *testing.T) {
	pools, _ := buildMemoryPools(nil, 68719476736, 0, false, 0)

	require.Len(t, pools, 1)
	assert.Equal(t, uint64(0), pools[0].AvailableBytes, "unsampled usage must not become headroom")
	assert.Equal(t, uint64(68719476736), pools[0].TotalBytes, "the ceiling is still a real measurement")

	body, err := json.Marshal(pools)
	require.NoError(t, err, "marshal pools")
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(body, &decoded), "decode marshaled pools")
	require.Len(t, decoded, 1)
	assert.NotContains(t, decoded[0], "available_bytes", "an unmeasured headroom must be omitted, not zero-filled")
}

// TestBuildMemoryPools_PublishesFullHeadroomForAnIdleSampledGPU pins the other
// face of the same zero: a device GPU that really is idle — VramUsedBytes == 0
// from a figure the node actually read — publishes its whole VRAM as headroom.
// Paired with the unsampled case below, same zero, opposite outcome: the
// provenance bit is what tells the two apart.
func TestBuildMemoryPools_PublishesFullHeadroomForAnIdleSampledGPU(t *testing.T) {
	gpus := []GPUInfo{
		{poolKind: noderec.MemoryPoolDevice, VramBytes: 25757220864, vramUsedSampled: true},
	}

	pools, _ := buildMemoryPools(gpus, 68719476736, 21583272346, true, 0)

	require.Len(t, pools, 2, "one device pool, then the host pool")
	assert.Equal(t, uint64(25757220864), pools[0].AvailableBytes,
		"an idle sampled GPU has all of its VRAM free")
}

// TestBuildMemoryPools_PublishesNoHeadroomForADevicePoolWithUnsampledUsage
// pins the Linux [N/A] case end to end: a device GPU whose memory figure the
// node never read — the nvidia-smi row that exists but whose memory.used was
// [N/A] — publishes its ceiling and no headroom. The plausible alternative,
// reading the zero usage as "measured idle", would publish the whole VRAM as
// free: an invented figure, and precisely the defect this branch exists to
// remove.
func TestBuildMemoryPools_PublishesNoHeadroomForADevicePoolWithUnsampledUsage(t *testing.T) {
	gpus := []GPUInfo{
		{poolKind: noderec.MemoryPoolDevice, VramBytes: 25757220864},
	}

	pools, _ := buildMemoryPools(gpus, 68719476736, 21583272346, true, 0)

	require.Len(t, pools, 2, "one device pool, then the host pool")
	assert.Equal(t, uint64(0), pools[0].AvailableBytes, "an unread usage must not become headroom")
	assert.Equal(t, uint64(25757220864), pools[0].TotalBytes, "the ceiling is still published")
}

// TestBuildMemoryPools_OmitsHeadroomForAFullPool pins the one rule that
// sacrifices a true figure: usage at the ceiling publishes no headroom,
// because 0 is omitted on this wire and a pool saturated at exactly zero
// available is indistinguishable from a pool whose usage was never read. The
// cost is accepted and documented in the spec, not hidden: the full pool keeps
// its total and used figures, which say "full" without ambiguity.
func TestBuildMemoryPools_OmitsHeadroomForAFullPool(t *testing.T) {
	pools, _ := buildMemoryPools(nil, 25757220864, 25757220864, true, 0)

	require.Len(t, pools, 1)
	assert.Equal(t, uint64(0), pools[0].AvailableBytes, "a full pool publishes no headroom")
	assert.Equal(t, uint64(25757220864), pools[0].TotalBytes)
	assert.Equal(t, uint64(25757220864), pools[0].UsedBytes)

	body, err := json.Marshal(pools)
	require.NoError(t, err, "marshal pools")
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(body, &decoded), "decode marshaled pools")
	require.Len(t, decoded, 1)
	assert.NotContains(t, decoded[0], "available_bytes", "the zero headroom must be omitted, not zero-filled")
}

// TestBuildMemoryPools_PublishesNoHeadroomWhenUsageExceedsTheCeiling pins the
// guard's non-equal face: usage strictly above the ceiling publishes no
// headroom either. The case is reachable, not theoretical — the pool's ceiling
// is ghw's physical total while the used figure is derived against the OS's
// usable total (MemTotal / ullTotalPhys), and the two operands do not share a
// basis: ghw's own source notes hosts reporting 24 GB of RAM while MemTotal
// indicates only ~23 GB, and Linux's syslog-text fallback can return a
// small-but-positive physical total that sits under the used figure. Without
// the guard the subtraction wraps uint64 — the host fixture's
// 4294967296 − 12884901888 becomes 18446744065119617024, ~1.8×10^19 bytes —
// and publishes it as free for a model. Both pool kinds carry the same rule,
// so both are pinned here, on the wire as well as in the struct.
func TestBuildMemoryPools_PublishesNoHeadroomWhenUsageExceedsTheCeiling(t *testing.T) {
	gpus := []GPUInfo{
		{poolKind: noderec.MemoryPoolDevice, VramBytes: 2147483648, VramUsedBytes: 4294967296, vramUsedSampled: true},
	}

	pools, _ := buildMemoryPools(gpus, 4294967296, 12884901888, true, 0)

	require.Len(t, pools, 2, "one device pool, then the host pool")
	assert.Equal(t, uint64(0), pools[0].AvailableBytes, "device usage over the ceiling must not wrap into headroom")
	assert.Equal(t, uint64(0), pools[1].AvailableBytes, "host usage over the ceiling must not wrap into headroom")
	// The ceiling and usage are still the pool's own published figures; only
	// the derived headroom is withheld.
	assert.Equal(t, uint64(2147483648), pools[0].TotalBytes)
	assert.Equal(t, uint64(4294967296), pools[0].UsedBytes)
	assert.Equal(t, uint64(4294967296), pools[1].TotalBytes)
	assert.Equal(t, uint64(12884901888), pools[1].UsedBytes)

	body, err := json.Marshal(pools)
	require.NoError(t, err, "marshal pools")
	var decoded []map[string]any
	require.NoError(t, json.Unmarshal(body, &decoded), "decode marshaled pools")
	require.Len(t, decoded, 2)
	assert.NotContains(t, decoded[0], "available_bytes", "the device pool's wrapped headroom must not reach the wire")
	assert.NotContains(t, decoded[1], "available_bytes", "the host pool's wrapped headroom must not reach the wire")
}

// TestPoolKindForDesc_DedicatedMemoryIsADevicePool pins the positive case of
// the Windows classifier: a DXGI adapter with dedicated video memory is a
// discrete GPU, so its VRAM is reported as its own device pool.
func TestPoolKindForDesc_DedicatedMemoryIsADevicePool(t *testing.T) {
	assert.Equal(t, noderec.MemoryPoolDevice, poolKindForDesc(25757220864),
		"an adapter with dedicated VRAM is a device pool")
}

// TestPoolKindForDesc_NoDedicatedMemoryClaimsNoPool pins the negative case,
// and the reason it is not the obvious one: an adapter reporting zero
// dedicated video memory stays unclassified and claims no pool. Windows
// publishes no unified-memory signal — SharedSystemMemory is nonzero on every
// WDDM adapter, so it cannot separate shared-surface adapters from discrete
// ones — so "no dedicated memory" must never become MemoryPoolUnified. A
// future router acting on a unified label would be told the node shares its
// RAM on a platform that cannot prove it.
func TestPoolKindForDesc_NoDedicatedMemoryClaimsNoPool(t *testing.T) {
	assert.Equal(t, noderec.MemoryPoolKind(""), poolKindForDesc(0),
		"zero dedicated memory means the detector cannot prove a pool")
	// Assert the negative explicitly: a future edit that "fixes" the zero
	// case by returning unified is the specific regression this pins down.
	require.NotEqual(t, noderec.MemoryPoolUnified, poolKindForDesc(0),
		"Windows has no unified-memory signal and must never claim one")
}

// TestPoolKindForDesc_NeverReturnsUnified pins the whole rule shape across
// the value space, not two points: no DedicatedVideoMemory figure ever yields
// MemoryPoolUnified, and every nonzero figure yields MemoryPoolDevice.
func TestPoolKindForDesc_NeverReturnsUnified(t *testing.T) {
	tests := []struct {
		name      string
		dedicated uint64
		want      noderec.MemoryPoolKind
	}{
		{name: "zero dedicated memory is unclassified", dedicated: 0, want: noderec.MemoryPoolKind("")},
		{name: "one byte is still dedicated memory", dedicated: 1, want: noderec.MemoryPoolDevice},
		{name: "one mebibyte is still dedicated memory", dedicated: 1 << 20, want: noderec.MemoryPoolDevice},
		{name: "24 gibibytes of VRAM is a device pool", dedicated: 25757220864, want: noderec.MemoryPoolDevice},
		{name: "max uint64 is still dedicated memory", dedicated: math.MaxUint64, want: noderec.MemoryPoolDevice},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := poolKindForDesc(tt.dedicated)
			assert.Equal(t, tt.want, got)
			require.NotEqual(t, noderec.MemoryPoolUnified, got,
				"no dedicated-memory value may classify as unified")
		})
	}
}
