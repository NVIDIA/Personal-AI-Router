// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"

	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/noderec"
)

// TestParseEngineInstance pins the PDH "GPU Engine" instance-name format.
// If this ever drifts, aggregateUtilization would silently produce an
// empty map for every adapter and every node would report
// utilization_percent=0. The table covers: the typical shape, the vendor-
// specific "Compute_0" suffix (NVIDIA's way of distinguishing async
// compute queues, which PDH just lets through as part of engtype),
// a few malformed variants we must reject, and the edge case of a
// trailing underscore with no engine type.
func TestParseEngineInstance_ExtractsEngineAndNode(t *testing.T) {
	test := func(name, in, wantLuid, wantType string, wantOK bool) {
		t.Run(name, func(t *testing.T) {
			luid, et, ok := parseEngineInstance(in)
			require.Equal(t, wantOK, ok)
			require.Equal(t, wantLuid, luid)
			require.Equal(t, wantType, et)
		})
	}
	test("typical 3D engine", "pid_1234_luid_0x00000000_0x000054f0_phys_0_eng_0_engtype_3D", "luid_0x00000000_0x000054f0_phys_0", "3d", true)
	test("compute variant", "pid_99_luid_0x00000000_0x0000abcd_phys_0_eng_2_engtype_Compute_0", "luid_0x00000000_0x0000abcd_phys_0", "compute_0", true)
	test("mixed-case hex normalizes to lower", "pid_1_luid_0x00000000_0x000054F0_phys_0_eng_0_engtype_3D", "luid_0x00000000_0x000054f0_phys_0", "3d", true)
	test("missing luid prefix", "pid_1_eng_0_engtype_3D", "", "", false)
	test("missing eng segment", "pid_1_luid_0x0_0x0_phys_0_engtype_3D", "", "", false)
	test("missing engtype marker", "pid_1_luid_0x0_0x0_phys_0_eng_0", "", "", false)
	test("empty engtype value", "pid_1_luid_0x0_0x0_phys_0_eng_0_engtype_", "", "", false)
	test("unrelated garbage", "completely unrelated string", "", "", false)
}

// TestAggregateUtilization exercises Task Manager's three-step algorithm:
// sum by (luid, engtype), clamp to 100, max across engtypes per luid.
// Each test case targets one specific step so a regression in any of
// them produces a pinpointable failure.
func TestAggregateUtilization_CombinesGPUReadings(t *testing.T) {
	cases := []struct {
		name string
		in   map[string]float64
		want map[string]uint32
	}{
		{
			name: "empty input",
			in:   map[string]float64{},
			want: map[string]uint32{},
		},
		{
			name: "single engine single process rounds half-up",
			in: map[string]float64{
				"pid_1_luid_0x0_0x1_phys_0_eng_0_engtype_3D": 42.5,
			},
			want: map[string]uint32{
				"luid_0x0_0x1_phys_0": 43,
			},
		},
		{
			name: "sum across processes on same engine",
			in: map[string]float64{
				"pid_1_luid_0x0_0x1_phys_0_eng_0_engtype_3D": 30,
				"pid_2_luid_0x0_0x1_phys_0_eng_0_engtype_3D": 20,
			},
			want: map[string]uint32{
				"luid_0x0_0x1_phys_0": 50,
			},
		},
		{
			name: "max across engines selects busiest",
			in: map[string]float64{
				"pid_1_luid_0x0_0x1_phys_0_eng_0_engtype_3D":      10,
				"pid_1_luid_0x0_0x1_phys_0_eng_1_engtype_Compute": 80,
				"pid_1_luid_0x0_0x1_phys_0_eng_2_engtype_Copy":    5,
			},
			want: map[string]uint32{
				"luid_0x0_0x1_phys_0": 80,
			},
		},
		{
			name: "sum exceeding 100 is clamped before max",
			in: map[string]float64{
				"pid_1_luid_0x0_0x1_phys_0_eng_0_engtype_3D": 75,
				"pid_2_luid_0x0_0x1_phys_0_eng_0_engtype_3D": 60,
			},
			want: map[string]uint32{
				"luid_0x0_0x1_phys_0": 100,
			},
		},
		{
			name: "multiple GPUs report independently",
			in: map[string]float64{
				"pid_1_luid_0x0_0x1_phys_0_eng_0_engtype_3D": 20,
				"pid_1_luid_0x0_0x2_phys_0_eng_0_engtype_3D": 90,
			},
			want: map[string]uint32{
				"luid_0x0_0x1_phys_0": 20,
				"luid_0x0_0x2_phys_0": 90,
			},
		},
		{
			name: "negatives and unparseable instances are dropped",
			in: map[string]float64{
				"pid_1_luid_0x0_0x1_phys_0_eng_0_engtype_3D": -5,
				"garbage": 99,
				"pid_2_luid_0x0_0x1_phys_0_eng_0_engtype_3D": 10,
			},
			want: map[string]uint32{
				"luid_0x0_0x1_phys_0": 10,
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			require.Equal(t, c.want, aggregateUtilization(c.in), "aggregateUtilization")
		})
	}
}

func TestApplyGPUStats_RetainsLastUsableSample(t *testing.T) {
	sampledAt := time.Unix(1_700_000_000, 0)
	previous := statsSnapshot{
		GPU: map[string]gpuStat{
			"gpu-a": {VRAMUsed: 4 << 30, UtilizationPct: 73},
		},
		GPUSampledAt: sampledAt,
	}
	next := &statsSnapshot{}

	applyGPUStats(previous, next, map[string]gpuStat{
		"gpu-a": {VRAMUsed: 5 << 30},
	}, time.Time{})

	require.Equal(t, previous.GPU, next.GPU, "failed collection replaced last usable GPU sample:")
	require.WithinDuration(t, sampledAt, next.GPUSampledAt, 0, "failed collection moved sample time")
}

func TestApplyGPUStats_PublishesIdleAndPreSampleFields(t *testing.T) {
	partial := map[string]gpuStat{"gpu-a": {VRAMUsed: 2 << 30}}
	beforeFirstSample := &statsSnapshot{}
	applyGPUStats(statsSnapshot{}, beforeFirstSample, partial, time.Time{})
	require.Equal(t, partial, beforeFirstSample.GPU, "pre-sample fields (%v)", beforeFirstSample)
	require.True(t, beforeFirstSample.GPUSampledAt.IsZero(), "pre-sample fields (%v)", beforeFirstSample)

	sampledAt := time.Unix(1_700_000_000, 123)
	idle := map[string]gpuStat{"gpu-a": {UtilizationPct: 0}}
	usable := &statsSnapshot{}
	applyGPUStats(statsSnapshot{}, usable, idle, sampledAt)
	require.Equal(t, idle, usable.GPU, "idle sample (%v, %v)", usable, sampledAt)
	require.WithinDuration(t, sampledAt, usable.GPUSampledAt, 0, "idle sample (%v)", usable)
}

func TestBuildResponse_ReportsTelemetryAgeAndFreshness(t *testing.T) {
	now := time.Unix(1_700_000_000, 500_000_000)
	test := func(name string, sampledAt time.Time, wantValid bool, wantAge int64) {
		t.Run(name, func(t *testing.T) {
			typed := buildResponseAt(
				[]GPUInfo{{Name: "GPU 0", statsKey: "gpu-a"}},
				nil,
				0, // memTotal: host RAM unknown
				0, // gpuBudget: none published
				statsSnapshot{
					GPU:          map[string]gpuStat{"gpu-a": {UtilizationPct: 0}},
					GPUSampledAt: sampledAt,
				},
				"",
				nil,
				now,
			)
			require.Equal(t, wantValid, typed.TelemetryValid)
			require.Equal(t, wantAge, typed.MSSince)

			body, err := json.Marshal(typed)
			require.NoError(t, err)
			var raw map[string]any
			require.NoError(t, json.Unmarshal(body, &raw), "decode raw response")
			require.Contains(t, raw, "telemetryValid", "telemetryValid missing from response")
			require.Contains(t, raw, "msSince", "msSince missing from response")
		})
	}
	test("no sample", time.Time{}, false, 0)
	test("valid idle sample", now.Add(-137*time.Millisecond), true, 137)
	test("future sample clamps age", now.Add(time.Millisecond), true, 0)
}

// buildResponseDecode is a test helper that marshals through the real
// JSON path so omitempty behavior is part of the assertion — e.g. a
// GPU whose stats are zero must produce a response with the field
// absent, not `"vram_used_bytes":0`; a nil CPUInfo must produce JSON
// with no "cpu" key at all, not `"cpu":null`. gpuBudget is threaded
// through so a test can inject the platform GPU budget explicitly
// instead of depending on the host it runs on.
func buildResponseDecode(t *testing.T, static []GPUInfo, cpu *CPUInfo, memTotal uint64, gpuBudget uint64, snap statsSnapshot) (NodeInfoResponse, map[string]any) {
	t.Helper()
	body, err := json.Marshal(buildResponse(static, cpu, memTotal, gpuBudget, snap, "", nil))
	require.NoError(t, err)
	var typed NodeInfoResponse
	require.NoError(t, json.Unmarshal(body, &typed), "typed decode")
	var raw map[string]any
	require.NoError(t, json.Unmarshal(body, &raw), "raw decode")
	return typed, raw
}

// TestBuildResponseMerge verifies the happy path: matched LUIDs get
// dynamic fields from the stats map, unmatched LUIDs stay zero.
func TestBuildResponse_MergesStaticInventoryAndDynamicGPUReadings(t *testing.T) {
	static := []GPUInfo{
		{Name: "GPU 0", VramBytes: 16 << 30, statsKey: "luid_a"},
		{Name: "GPU 1", VramBytes: 8 << 30, statsKey: "luid_b"},
	}
	snap := statsSnapshot{
		GPU: map[string]gpuStat{
			"luid_a": {VRAMUsed: 4 << 30, UtilizationPct: 27},
			// luid_b intentionally absent — must stay zero.
		},
	}
	typed, _ := buildResponseDecode(t, static, nil, 0, 0, snap)

	require.Len(t, typed.GPUs, 2)
	assert.Equal(t, uint64(4<<30), typed.GPUs[0].VramUsedBytes, "gpu 0 VramUsedBytes")
	assert.Equal(t, uint32(27), typed.GPUs[0].UtilizationPercent, "gpu 0 UtilizationPercent")
	assert.Equal(t, uint64(0), typed.GPUs[1].VramUsedBytes, "gpu 1 VramUsedBytes")
	assert.Equal(t, uint32(0), typed.GPUs[1].UtilizationPercent, "gpu 1 UtilizationPercent")
}

// TestBuildResponseUnifiedMemoryUsesSystemSnapshot verifies that UMA memory
// usage comes from the independently collected system-memory snapshot. It must
// remain available when nvidia-smi produced no dynamic GPU row, and a matching
// row may contribute utilization but must not replace the shared-memory value
// with a dedicated-VRAM counter.
func TestBuildResponseUnifiedMemory_UsesSystemSnapshot(t *testing.T) {
	const sysMemUsed uint64 = 48 << 30
	static := []GPUInfo{{
		Name:                  "NVIDIA GB10",
		VramBytes:             128 << 30,
		statsKey:              "GPU-spark",
		usesSystemMemoryUsage: true,
	}}
	test := func(name string, gpuStats map[string]gpuStat, wantUtil uint32) {
		t.Run(name, func(t *testing.T) {
			snap := statsSnapshot{GPU: gpuStats, MemUsedBytes: sysMemUsed}
			typed, raw := buildResponseDecode(t, static, nil, 0, 0, snap)
			assert.Equal(t, sysMemUsed, typed.GPUs[0].VramUsedBytes)
			assert.Equal(t, wantUtil, typed.GPUs[0].UtilizationPercent)

			gpus, ok := raw["GPUs"].([]any)
			require.True(t, ok, "unexpected GPUs payload")
			require.Len(t, gpus, 1, "unexpected GPUs payload")
			obj, ok := gpus[0].(map[string]any)
			require.True(t, ok, "gpu 0 not an object")
			assert.Contains(t, obj, "vram_used_bytes", "vram_used_bytes should be present for unified memory")
		})
	}
	test("without dynamic nvidia-smi row", nil, 0)
	test("with dynamic utilization row", map[string]gpuStat{"GPU-spark": {VRAMUsed: 1 << 30, UtilizationPct: 42}}, 42)
}

// Apple Silicon shares physical memory but ioreg reports the GPU-specific
// in-use memory. It must flow through the normal per-adapter stats path,
// not be replaced with whole-system memory usage.
func TestBuildResponseAppleUnifiedMemory_UsesGPUInUseMemory(t *testing.T) {
	static := []GPUInfo{{
		Name:      "Apple M3 Max",
		VramBytes: 36 << 30,
		statsKey:  "ioreg:2a",
	}}
	snap := statsSnapshot{
		GPU: map[string]gpuStat{
			"ioreg:2a": {VRAMUsed: 8 << 30, UtilizationPct: 73},
		},
		MemUsedBytes: 24 << 30,
	}
	typed, _ := buildResponseDecode(t, static, nil, 0, 0, snap)
	gpu := typed.GPUs[0]
	require.Equal(t, uint64(8<<30), gpu.VramUsedBytes, "unexpected Apple GPU metrics (%v)", gpu)
	require.Equal(t, uint32(73), gpu.UtilizationPercent, "unexpected Apple GPU metrics (%v)", gpu)
}

func TestBuildResponse_RecoversDarwinGPUInventory(t *testing.T) {
	snap := statsSnapshot{
		GPU: map[string]gpuStat{
			"ioreg:2a": {VRAMUsed: 8 << 30, UtilizationPct: 73},
		},
		GPUInventory: []GPUInfo{{
			Name:      "Apple M3 Max",
			VramBytes: 36 << 30,
			statsKey:  "ioreg:2a",
		}},
	}
	typed, _ := buildResponseDecode(t, nil, nil, 0, 0, snap)
	require.Len(t, typed.GPUs, 1, "recovered GPU count")
	gpu := typed.GPUs[0]
	require.Equal(t, "Apple M3 Max", gpu.Name, "unexpected recovered GPU (%v)", gpu)
	require.Equal(t, uint64(36<<30), gpu.VramBytes, "unexpected recovered GPU (%v)", gpu)
	require.Equal(t, uint64(8<<30), gpu.VramUsedBytes, "unexpected recovered GPU (%v)", gpu)
	require.Equal(t, uint32(73), gpu.UtilizationPercent, "unexpected recovered GPU (%v)", gpu)

	static := []GPUInfo{{Name: "Apple M3 Max", statsKey: "ioreg:2a"}}
	merged := mergeGPUInventory(static, snap.GPUInventory)
	require.Len(t, merged, 1, "matching recovered GPU did not enrich in place")
	require.Equal(t, uint64(36<<30), merged[0].VramBytes, "matching recovered GPU did not enrich in place (%v)", merged)
}

// TestBuildResponse_ThreadsPerAdapterVRAMProvenance pins where the per-adapter
// provenance bit comes from: a device GPU takes its snapshot entry's own
// VRAMUsedSampled, and a GPU whose usage is the host figure takes the host
// figure's MemUsedSampled — one figure, one provenance. A GPU absent from the
// snapshot keeps false, so no pool may ever derive headroom from a figure the
// node did not report.
//
// The bit is unexported and json:"-", so it is asserted on the typed response
// before serialization — a JSON round-trip would drop it by design.
func TestBuildResponse_ThreadsPerAdapterVRAMProvenance(t *testing.T) {
	device := []GPUInfo{{
		Name:      "Discrete GPU",
		VramBytes: 24 << 30,
		statsKey:  "gpu-uuid",
		poolKind:  noderec.MemoryPoolDevice,
	}}
	typed := buildResponse(device, nil, 0, 0, statsSnapshot{
		GPU: map[string]gpuStat{"gpu-uuid": {VRAMUsed: 6 << 30, VRAMUsedSampled: true}},
	}, "", nil)
	require.True(t, typed.GPUs[0].vramUsedSampled, "a sampled per-adapter figure must carry its provenance")

	typed = buildResponse(device, nil, 0, 0, statsSnapshot{
		GPU: map[string]gpuStat{"gpu-uuid": {VRAMUsed: 0}},
	}, "", nil)
	require.False(t, typed.GPUs[0].vramUsedSampled, "an unread per-adapter figure must not claim provenance")

	typed = buildResponse(device, nil, 0, 0, statsSnapshot{}, "", nil)
	require.False(t, typed.GPUs[0].vramUsedSampled, "a GPU absent from the snapshot has no provenance to claim")

	// The host figure's GPUs take the host figure's provenance, with or
	// without a snapshot row: their usage is independent of the per-adapter
	// sample, so the row's own bit must never replace the host figure's.
	uma := []GPUInfo{{
		Name:                  "NVIDIA GB10",
		statsKey:              "GPU-spark",
		usesSystemMemoryUsage: true,
		poolKind:              noderec.MemoryPoolUnified,
	}}
	typed = buildResponse(uma, nil, 0, 0, statsSnapshot{
		MemUsedBytes:   12 << 30,
		MemUsedSampled: true,
	}, "", nil)
	require.True(t, typed.GPUs[0].vramUsedSampled, "a sampled host figure gives its GPU provenance")

	typed = buildResponse(uma, nil, 0, 0, statsSnapshot{}, "", nil)
	require.False(t, typed.GPUs[0].vramUsedSampled, "a failed host read must not claim provenance")

	typed = buildResponse(uma, nil, 0, 0, statsSnapshot{
		GPU: map[string]gpuStat{"GPU-spark": {VRAMUsed: 1 << 30, VRAMUsedSampled: true}},
	}, "", nil)
	require.False(t, typed.GPUs[0].vramUsedSampled,
		"a snapshot row's per-adapter bit must not replace the host figure's provenance")
}

// TestBuildResponse_RecoveredGPUGetsPoolIDFromClassification pins the pool
// attachment of a GPU only the collector discovered: startup enumeration never
// saw it, mergeGPUInventory appends it, and the published response must attach
// it to the pool its poolKind derives — not to whatever PoolID the recovered
// record happens to carry. Pool ids are response-local labels assigned by
// position after the merge, so the incoming field never survives response
// assembly; the classification is the only source of the attachment.
//
// This is the recovery path GPUInventory exists for (stats.go: a transient
// startup enumeration failure recovers without restarting the service), and
// the merged GPU must come back attached to its pool exactly like a
// statically enumerated one. The incoming PoolID is deliberately a value no
// classification of this GPU produces, so a response that published it would
// name a pool the classification never derived.
func TestBuildResponse_RecoveredGPUGetsPoolIDFromClassification(t *testing.T) {
	snap := statsSnapshot{
		GPU: map[string]gpuStat{
			"ioreg:2a": {VRAMUsed: 8 << 30, UtilizationPct: 73},
		},
		MemUsedBytes: 46552981504,
		GPUInventory: []GPUInfo{{
			Name:      "Apple M2 Max",
			VramBytes: 60129542144,
			statsKey:  "ioreg:2a",
			poolKind:  noderec.MemoryPoolUnified,
			PoolID:    "device:9", // wrong on purpose: must never reach the wire
		}},
	}
	typed, raw := buildResponseDecode(t, nil, nil, 68719476736, 60129542144, snap)

	require.Len(t, typed.GPUs, 1, "the collector-discovered GPU must be recovered into the response")
	assert.Equal(t, "host", typed.GPUs[0].PoolID,
		"the attachment comes from the classification, not the incoming PoolID")

	require.NotNil(t, typed.Memory)
	require.Len(t, typed.Memory.Pools, 1, "the recovered GPU's classification shapes the pool set too")
	pool := typed.Memory.Pools[0]
	assert.Equal(t, "host", pool.ID)
	assert.Equal(t, noderec.MemoryPoolUnified, pool.Kind)

	gpusObj, ok := raw["GPUs"].([]any)
	require.True(t, ok, "GPUs must decode as an array")
	require.Len(t, gpusObj, 1)
	gpuObj, ok := gpusObj[0].(map[string]any)
	require.True(t, ok, "gpu 0 must decode as an object")
	assert.Equal(t, "host", gpuObj["pool_id"],
		"the wire must attach the recovered GPU to the pool its classification derived")

	memoryObj, ok := raw["memory"].(map[string]any)
	require.True(t, ok, "memory must decode as an object")
	poolsObj, ok := memoryObj["pools"].([]any)
	require.True(t, ok, "memory.pools must decode as an array")
	require.Len(t, poolsObj, 1)
	poolObj, ok := poolsObj[0].(map[string]any)
	require.True(t, ok, "pool 0 must decode as an object")
	assert.Equal(t, "host", poolObj["id"])
	assert.Equal(t, "unified", poolObj["kind"])
}

// TestBuildResponseOmitsZero confirms that a GPU with no stats match
// produces JSON without the dynamic fields, not with literal zeros.
// Clients depend on this to distinguish "unknown / unavailable" from
// "actually idle" for vram_used_bytes.
func TestBuildResponse_OmitsZero(t *testing.T) {
	static := []GPUInfo{{Name: "GPU 0", VramBytes: 4 << 30, statsKey: "luid_a"}}
	_, raw := buildResponseDecode(t, static, nil, 0, 0, statsSnapshot{})

	gpus, ok := raw["GPUs"].([]any)
	require.True(t, ok, "unexpected GPUs payload")
	require.Len(t, gpus, 1, "unexpected GPUs payload")
	obj, ok := gpus[0].(map[string]any)
	require.True(t, ok, "gpu 0 not an object")
	assert.NotContains(t, obj, "vram_used_bytes", "vram_used_bytes should be absent when unknown")
	assert.NotContains(t, obj, "utilization_percent", "utilization_percent should be absent when unknown")
}

// TestBuildResponseCPUMemoryMatrix exercises the four combinations of
// cpu/memory presence and absence so the pointer-omitempty behavior is
// pinned down: a nil *CPUInfo or a zero memTotal must drop the entire
// top-level object, not produce an empty shell like `"cpu":{}` or
// `"memory":{"total_bytes":0}`. Clients distinguish "host can't
// introspect this subsystem" from "subsystem reports zero" exactly the
// way they already do for GPU dynamic fields.
func TestBuildResponse_PreservesCPUAndMemoryFieldPresence(t *testing.T) {
	cpu := &CPUInfo{Name: "Intel Core i9-13900K", Cores: 24}
	const memTotal uint64 = 32 << 30
	snap := statsSnapshot{
		GPU:          map[string]gpuStat{},
		CPUUtilPct:   42,
		MemUsedBytes: 10 << 30,
	}

	cases := []struct {
		name         string
		cpu          *CPUInfo
		memTotal     uint64
		snap         statsSnapshot
		wantCPUKey   bool
		wantMemKey   bool
		wantCPUUtil  uint32
		wantCPUName  string
		wantCPUCores uint32
		wantMemTotal uint64
		wantMemUsed  uint64
	}{
		{
			name:         "cpu and memory both present",
			cpu:          cpu,
			memTotal:     memTotal,
			snap:         snap,
			wantCPUKey:   true,
			wantMemKey:   true,
			wantCPUUtil:  42,
			wantCPUName:  cpu.Name,
			wantCPUCores: 24,
			wantMemTotal: memTotal,
			wantMemUsed:  10 << 30,
		},
		{
			name:         "cpu only",
			cpu:          cpu,
			memTotal:     0,
			snap:         statsSnapshot{CPUUtilPct: 42},
			wantCPUKey:   true,
			wantMemKey:   false,
			wantCPUUtil:  42,
			wantCPUName:  cpu.Name,
			wantCPUCores: 24,
		},
		{
			name:         "memory only",
			cpu:          nil,
			memTotal:     memTotal,
			snap:         statsSnapshot{MemUsedBytes: 10 << 30},
			wantCPUKey:   false,
			wantMemKey:   true,
			wantMemTotal: memTotal,
			wantMemUsed:  10 << 30,
		},
		{
			name:       "neither",
			cpu:        nil,
			memTotal:   0,
			snap:       statsSnapshot{},
			wantCPUKey: false,
			wantMemKey: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			typed, raw := buildResponseDecode(t, nil, c.cpu, c.memTotal, 0, c.snap)

			if c.wantCPUKey {
				assert.Contains(t, raw, "cpu")
				require.NotNil(t, typed.CPU, "typed.CPU is nil but cpu key was present in raw JSON")
				assert.Equal(t, c.wantCPUName, typed.CPU.Name, "cpu.Name")
				assert.Equal(t, c.wantCPUCores, typed.CPU.Cores, "cpu.Cores")
				assert.Equal(t, c.wantCPUUtil, typed.CPU.UtilizationPercent, "cpu.UtilizationPercent")
			} else {
				assert.NotContains(t, raw, "cpu")
				assert.Nil(t, typed.CPU)
			}

			if c.wantMemKey {
				assert.Contains(t, raw, "memory")
				require.NotNil(t, typed.Memory, "typed.Memory is nil but memory key was present in raw JSON")
				assert.Equal(t, c.wantMemTotal, typed.Memory.TotalBytes, "memory.TotalBytes")
				assert.Equal(t, c.wantMemUsed, typed.Memory.UsedBytes, "memory.UsedBytes")
			} else {
				assert.NotContains(t, raw, "memory")
				assert.Nil(t, typed.Memory)
			}
		})
	}
}

// TestBuildResponse_EmitsPoolsNestedUnderMemory pins the Apple unified shape on
// the wire: a classified unified GPU makes buildResponseAt derive pools from
// the merged inventory, hang them under memory, attach the GPU to the host
// pool by id, and carry the published GPU budget on the unified pool. The
// fixture is the measured 64 GiB M2 Max shape — hw.memsize 68719476736, wired
// limit 57344 MiB = 60129542144, GPU in-use 48758800384, system used
// 46552981504 — injected explicitly through the gpuBudget parameter.
//
// The injection is the point. The budget used to be read from a hidden global
// inside buildResponseAt, so this assertion could only execute on a host that
// publishes a wired limit; CI, where the platform publishes no budget, silently
// skipped the exact rule the test exists to pin. With the figure threaded like
// memTotal, the budget-present assertion runs on every host, and the
// omitted-budget counterpart is pinned deterministically by
// TestBuildResponse_UnifiedPoolOmitsBudgetWhenHostPublishesNone. The
// MiB-to-bytes conversion itself stays pinned in gpu_budget_test.go.
//
// The capacity degradation rule's two halves have their own named tests:
// TestBuildResponse_UnifiedGPUCapacityEqualsPublishedPoolBudget holds the
// "both, equal" side — a unified GPU's vram_bytes and the unified pool's
// gpu_budget_bytes are the same figure twice on the wire (on darwin that
// assignment is structural: ioreg_parse.go sets record.vramTotal = gpuBudget)
// — and
// TestBuildResponse_UnifiedGPUWithoutBudgetOmitsBothCapacityAndPoolBudget
// holds the "neither" side. The wire assertions below still check both figures
// on this shape; the dedicated test is what names the rule.
func TestBuildResponse_EmitsPoolsNestedUnderMemory(t *testing.T) {
	static := []GPUInfo{{
		Name:          "Apple M2 Max",
		VramBytes:     60129542144,
		VramUsedBytes: 48758800384,
		statsKey:      "ioreg:2a",
		poolKind:      noderec.MemoryPoolUnified,
	}}
	snap := statsSnapshot{MemUsedBytes: 46552981504}
	typed, raw := buildResponseDecode(t, static, nil, 68719476736, 60129542144, snap)

	require.Len(t, typed.GPUs, 1)
	assert.Equal(t, "host", typed.GPUs[0].PoolID, "the unified GPU must name the host pool")

	require.NotNil(t, typed.Memory)
	assert.Equal(t, uint64(68719476736), typed.Memory.TotalBytes, "host RAM is known here, so total_bytes is reported")
	require.Len(t, typed.Memory.Pools, 1, "a unified GPU draws on the host pool and creates no pool of its own")
	pool := typed.Memory.Pools[0]
	assert.Equal(t, "host", pool.ID)
	assert.Equal(t, noderec.MemoryPoolUnified, pool.Kind)
	assert.Equal(t, uint64(46552981504), pool.UsedBytes)
	assert.Equal(t, uint64(60129542144), pool.GPUBudgetBytes, "the unified pool carries the published wired limit")

	gpusObj, ok := raw["GPUs"].([]any)
	require.True(t, ok, "GPUs must decode as an array")
	require.Len(t, gpusObj, 1)
	gpuObj, ok := gpusObj[0].(map[string]any)
	require.True(t, ok, "gpu 0 must decode as an object")
	assert.Equal(t, "host", gpuObj["pool_id"], "the wire must carry the pool attachment")
	assert.Equal(t, float64(60129542144), gpuObj["vram_bytes"],
		"the unified GPU publishes the same capacity figure the pool carries as its budget")

	memoryObj, ok := raw["memory"].(map[string]any)
	require.True(t, ok, "memory must decode as an object")
	poolsObj, ok := memoryObj["pools"].([]any)
	require.True(t, ok, "memory.pools must decode as an array")
	require.Len(t, poolsObj, 1)
	poolObj, ok := poolsObj[0].(map[string]any)
	require.True(t, ok, "pool 0 must decode as an object")
	assert.Equal(t, "host", poolObj["id"])
	assert.Equal(t, "unified", poolObj["kind"])
	assert.Equal(t, float64(68719476736), poolObj["total_bytes"])
	assert.Equal(t, float64(60129542144), poolObj["gpu_budget_bytes"], "the published budget must travel on the wire")
}

// TestBuildResponse_UnifiedPoolOmitsBudgetWhenHostPublishesNone pins the
// "sysctl unreadable" fallback on the wire: a unified pool survives with its
// kind, id, and host figures, and gpu_budget_bytes is absent from the decoded
// pool object — not zero-filled. Because the budget is now a threaded
// parameter rather than a host read, this case is deterministic on every host
// and executes in CI, where the budget-present figure comes from the fixture
// instead of the machine.
//
// The plausible alternative — asserting a typed zero — passes whether the key
// is absent or present-and-zero, so the decoded-map assertion is the one that
// pins the wire rule.
func TestBuildResponse_UnifiedPoolOmitsBudgetWhenHostPublishesNone(t *testing.T) {
	static := []GPUInfo{{
		Name:          "Apple M2 Max",
		VramBytes:     60129542144,
		VramUsedBytes: 48758800384,
		statsKey:      "ioreg:2a",
		poolKind:      noderec.MemoryPoolUnified,
	}}
	snap := statsSnapshot{MemUsedBytes: 46552981504}
	typed, raw := buildResponseDecode(t, static, nil, 68719476736, 0, snap)

	require.NotNil(t, typed.Memory, "the unified pool survives an unpublished budget")
	require.Len(t, typed.Memory.Pools, 1)
	pool := typed.Memory.Pools[0]
	assert.Equal(t, "host", pool.ID)
	assert.Equal(t, noderec.MemoryPoolUnified, pool.Kind)
	assert.Equal(t, uint64(68719476736), pool.TotalBytes)
	assert.Equal(t, uint64(46552981504), pool.UsedBytes)

	memoryObj, ok := raw["memory"].(map[string]any)
	require.True(t, ok, "memory must decode as an object")
	poolsObj, ok := memoryObj["pools"].([]any)
	require.True(t, ok, "memory.pools must decode as an array")
	require.Len(t, poolsObj, 1)
	poolObj, ok := poolsObj[0].(map[string]any)
	require.True(t, ok, "pool 0 must decode as an object")
	assert.Equal(t, "unified", poolObj["kind"])
	assert.NotContains(t, poolObj, "gpu_budget_bytes", "an unpublished budget must be omitted, never zero")
}

// TestBuildResponse_UnifiedGPUWithoutBudgetOmitsBothCapacityAndPoolBudget pins
// the "neither" side of the capacity degradation rule: when the platform
// published no wired limit (gpuBudget 0 — the darwin shape whose first and
// only memoized sysctl read failed), a unified GPU carries no capacity of its
// own and the response omits both dependent figures together — vram_bytes on
// the GPU and gpu_budget_bytes on the pool. Publishing one without the other
// is exactly the discontinuity the process-lifetime memoized read removes.
//
// The plausible alternative — asserting typed zeros — passes whether the keys
// are absent or zero-filled, so both assertions live on the decoded map, and
// the pool must still exist and stay unified: losing the capacity figures
// degrades the pool, it does not delete it.
func TestBuildResponse_UnifiedGPUWithoutBudgetOmitsBothCapacityAndPoolBudget(t *testing.T) {
	static := []GPUInfo{{
		Name:          "Apple M2 Max",
		VramBytes:     0, // no wired limit at startup, so no capacity to publish
		VramUsedBytes: 48758800384,
		statsKey:      "ioreg:2a",
		poolKind:      noderec.MemoryPoolUnified,
	}}
	snap := statsSnapshot{MemUsedBytes: 46552981504}
	typed, raw := buildResponseDecode(t, static, nil, 68719476736, 0, snap)

	require.Len(t, typed.GPUs, 1)
	gpusObj, ok := raw["GPUs"].([]any)
	require.True(t, ok, "GPUs must decode as an array")
	require.Len(t, gpusObj, 1)
	gpuObj, ok := gpusObj[0].(map[string]any)
	require.True(t, ok, "gpu 0 must decode as an object")
	assert.NotContains(t, gpuObj, "vram_bytes", "no published wired limit means no capacity figure on the GPU")

	require.NotNil(t, typed.Memory)
	require.Len(t, typed.Memory.Pools, 1, "the shared pool survives without a budget")
	pool := typed.Memory.Pools[0]
	assert.Equal(t, noderec.MemoryPoolUnified, pool.Kind, "the pool stays unified without a budget")
	memoryObj, ok := raw["memory"].(map[string]any)
	require.True(t, ok, "memory must decode as an object")
	poolsObj, ok := memoryObj["pools"].([]any)
	require.True(t, ok, "memory.pools must decode as an array")
	require.Len(t, poolsObj, 1)
	poolObj, ok := poolsObj[0].(map[string]any)
	require.True(t, ok, "pool 0 must decode as an object")
	assert.NotContains(t, poolObj, "gpu_budget_bytes", "no published wired limit means no budget on the pool either")
}

// TestBuildResponse_UnifiedGPUCapacityEqualsPublishedPoolBudget pins the
// "both, equal" side of the capacity degradation rule by name: when the
// platform publishes a wired limit, the unified GPU's vram_bytes and the
// unified pool's gpu_budget_bytes are the same number on the wire — asserted
// on the decoded map, presence first, then equality of the two decoded values.
// On darwin the equality is structural: ioreg_parse.go sets
// record.vramTotal = gpuBudget, and buildResponseAt threads the same gpuBudget
// into the pool. A response where the two figures diverge would give a router
// two different ceilings for one pool.
//
// The fixture is the measured 64 GiB M2 Max shape injected explicitly through
// the gpuBudget parameter, so the equality holds on every host.
func TestBuildResponse_UnifiedGPUCapacityEqualsPublishedPoolBudget(t *testing.T) {
	static := []GPUInfo{{
		Name:          "Apple M2 Max",
		VramBytes:     60129542144,
		VramUsedBytes: 48758800384,
		statsKey:      "ioreg:2a",
		poolKind:      noderec.MemoryPoolUnified,
	}}
	snap := statsSnapshot{MemUsedBytes: 46552981504}
	const budget uint64 = 60129542144
	typed, raw := buildResponseDecode(t, static, nil, 68719476736, budget, snap)

	require.Len(t, typed.GPUs, 1)
	require.NotNil(t, typed.Memory)
	require.Len(t, typed.Memory.Pools, 1)

	gpusObj, ok := raw["GPUs"].([]any)
	require.True(t, ok, "GPUs must decode as an array")
	require.Len(t, gpusObj, 1)
	gpuObj, ok := gpusObj[0].(map[string]any)
	require.True(t, ok, "gpu 0 must decode as an object")

	memoryObj, ok := raw["memory"].(map[string]any)
	require.True(t, ok, "memory must decode as an object")
	poolsObj, ok := memoryObj["pools"].([]any)
	require.True(t, ok, "memory.pools must decode as an array")
	require.Len(t, poolsObj, 1)
	poolObj, ok := poolsObj[0].(map[string]any)
	require.True(t, ok, "pool 0 must decode as an object")

	// Presence first: an equality assertion on two absent keys passes
	// vacuously.
	assert.Equal(t, float64(budget), gpuObj["vram_bytes"],
		"the unified GPU publishes the wired limit as its capacity")
	assert.Equal(t, float64(budget), poolObj["gpu_budget_bytes"],
		"the unified pool carries the same wired limit as its budget")
	assert.Equal(t, gpuObj["vram_bytes"], poolObj["gpu_budget_bytes"],
		"one pool, one ceiling: the GPU's capacity and the pool's budget are the same wire figure")
}

// TestBuildResponse_EmitsMemoryForDevicePoolWhenHostRAMUnknown pins the
// absence-not-zero rule at the memory level: when host RAM could not be
// introspected (memTotal 0) but a classified device GPU exists, the memory
// object is still published — a device pool's capacity is real information —
// carrying pools and the sampled used_bytes while total_bytes stays absent.
//
// The plausible alternative — asserting typed.Memory.TotalBytes == 0 — passes
// whether the key is absent or present-and-zero, so it pins nothing; the only
// assertion that distinguishes the two facts lives on the decoded raw map. The
// opposite alternative — dropping the whole memory object because RAM is
// unknown — would erase the device pool's real capacity along with the
// unknowable figure.
func TestBuildResponse_EmitsMemoryForDevicePoolWhenHostRAMUnknown(t *testing.T) {
	static := []GPUInfo{{
		Name:          "Discrete GPU",
		VramBytes:     24 << 30,
		VramUsedBytes: 6 << 30,
		statsKey:      "gpu-uuid",
		poolKind:      noderec.MemoryPoolDevice,
	}}
	snap := statsSnapshot{MemUsedBytes: 10 << 30}
	typed, raw := buildResponseDecode(t, static, nil, 0, 0, snap)

	require.NotNil(t, typed.Memory, "a device pool exists, so memory must be published even though host RAM is unknown")
	require.Len(t, typed.Memory.Pools, 2, "the device pool plus the host pool with its unknown total")
	assert.Equal(t, "device:0", typed.GPUs[0].PoolID, "the device GPU names its own pool")

	memoryObj, ok := raw["memory"].(map[string]any)
	require.True(t, ok, "memory must decode as an object")
	assert.Contains(t, memoryObj, "pools", "the derived pools must travel on the wire")
	assert.Contains(t, memoryObj, "used_bytes", "the sampled host usage is still a real measurement")
	assert.NotContains(t, memoryObj, "total_bytes", "host RAM is unknown: total_bytes must be absent, never zero")
}

// TestBuildResponse_DeviceOnlyNodeCarriesNoGPUBudgetOnAnyPool pins that
// gpu_budget_bytes reaches only a unified pool: a node whose single GPU is
// device-classified, on a host that does publish a wired limit (the fixture
// injects a nonzero budget), has no gpu_budget_bytes key anywhere in
// memory.pools — neither on the device pool nor on the plain host pool. The
// reachable wrong shape is a Mac with a discrete adapter and a readable sysctl
// publishing a kind "host" pool that claims a GPU share on a pool no GPU
// attaches to.
//
// The fixture's nonzero budget is the point: most response tests here pass
// budget 0, where a mutation that assigns the budget to every pool regardless
// of kind is invisible because it sets a zero onto a zero, and the two that
// pass a nonzero budget — TestBuildResponse_EmitsPoolsNestedUnderMemory and
// TestBuildResponse_ReportsOverBudgetCommitmentUnclamped — both carry a
// unified GPU, so their host pool is unified and legitimately carries that
// budget either way. This is the only fixture with a device-classified-only
// GPU and a published nonzero budget — a Mac with a discrete adapter and a
// readable sysctl — which is exactly the reachable wrong shape. The plausible
// alternative — asserting only the device pool's budget absence — would miss
// the mutation's actual landing spot, the host pool, so the scan covers every
// pool on the decoded map.
func TestBuildResponse_DeviceOnlyNodeCarriesNoGPUBudgetOnAnyPool(t *testing.T) {
	static := []GPUInfo{{
		Name:          "Discrete GPU",
		VramBytes:     24 << 30,
		VramUsedBytes: 6 << 30,
		statsKey:      "gpu-uuid",
		poolKind:      noderec.MemoryPoolDevice,
	}}
	snap := statsSnapshot{MemUsedBytes: 10 << 30}
	typed, raw := buildResponseDecode(t, static, nil, 68719476736, 60129542144, snap)

	require.NotNil(t, typed.Memory)
	require.Len(t, typed.Memory.Pools, 2, "device pool plus the plain host pool")
	for _, pool := range typed.Memory.Pools {
		require.NotEqual(t, noderec.MemoryPoolUnified, pool.Kind, "no unified GPU: no pool may claim the shared kind")
		assert.Zero(t, pool.GPUBudgetBytes, "pool %q must not carry a GPU budget", pool.ID)
	}

	memoryObj, ok := raw["memory"].(map[string]any)
	require.True(t, ok, "memory must decode as an object")
	poolsObj, ok := memoryObj["pools"].([]any)
	require.True(t, ok, "memory.pools must decode as an array")
	require.Len(t, poolsObj, 2)
	for i, entry := range poolsObj {
		poolObj, ok := entry.(map[string]any)
		require.True(t, ok, "pool %d must decode as an object", i)
		assert.NotContains(t, poolObj, "gpu_budget_bytes", "no pool on a device-only node may publish a GPU budget")
	}
}

// TestBuildResponse_DevicePoolUsageComesFromTheDynamicSample pins that pools
// are built after the per-GPU dynamic usage fill: a device GPU whose static
// record carries no usage publishes its sampled VRAMUsed on the device pool's
// used_bytes, equal to the GPU's own vram_used_bytes. If the pool block ever
// moved above the fill, the pool's used_bytes would fall back to the static
// figure — usually zero, hence omitted — while the GPU still reported the live
// sample, and the two would disagree in one response on exactly the headroom
// figure a router reads.
//
// The plausible alternative — building the fixture's usage on the static
// literal — passes under the reordering, which is why usage arrives only
// through snap.GPU and the static record carries none.
func TestBuildResponse_DevicePoolUsageComesFromTheDynamicSample(t *testing.T) {
	static := []GPUInfo{{
		Name:      "Discrete GPU",
		VramBytes: 24 << 30,
		// VramUsedBytes deliberately absent: usage arrives only dynamically.
		statsKey: "gpu-uuid",
		poolKind: noderec.MemoryPoolDevice,
	}}
	const sampled uint64 = 7 << 30
	snap := statsSnapshot{
		GPU:          map[string]gpuStat{"gpu-uuid": {VRAMUsed: sampled}},
		MemUsedBytes: 10 << 30,
	}
	typed, raw := buildResponseDecode(t, static, nil, 0, 0, snap)

	require.Len(t, typed.GPUs, 1)
	assert.Equal(t, sampled, typed.GPUs[0].VramUsedBytes, "the dynamic sample must reach the GPU record")
	require.NotNil(t, typed.Memory)
	var devicePool *noderec.MemoryPool
	for i := range typed.Memory.Pools {
		if typed.Memory.Pools[i].Kind == noderec.MemoryPoolDevice {
			devicePool = &typed.Memory.Pools[i]
		}
	}
	require.NotNil(t, devicePool, "the device pool must exist")
	assert.Equal(t, sampled, devicePool.UsedBytes,
		"the pool's usage must come from the dynamic sample, not the static record")

	gpusObj, ok := raw["GPUs"].([]any)
	require.True(t, ok, "GPUs must decode as an array")
	require.Len(t, gpusObj, 1)
	gpuObj, ok := gpusObj[0].(map[string]any)
	require.True(t, ok, "gpu 0 must decode as an object")
	assert.Equal(t, float64(sampled), gpuObj["vram_used_bytes"])

	memoryObj, ok := raw["memory"].(map[string]any)
	require.True(t, ok, "memory must decode as an object")
	poolsObj, ok := memoryObj["pools"].([]any)
	require.True(t, ok, "memory.pools must decode as an array")
	var wireDevicePool map[string]any
	for _, entry := range poolsObj {
		poolObj, ok := entry.(map[string]any)
		require.True(t, ok, "a pool must decode as an object")
		if poolObj["kind"] == "device" {
			wireDevicePool = poolObj
		}
	}
	require.NotNil(t, wireDevicePool, "the wire must carry the device pool")
	assert.Equal(t, float64(sampled), wireDevicePool["used_bytes"],
		"the pool's used_bytes on the wire must equal the sampled figure")
}

// TestBuildResponse_OmitsMemoryEntirelyWhenNoPoolsAndNoRAM pins the other side
// of the gate: host RAM unknown and no classified GPU means no pool can be
// derived, and the memory object must be absent entirely — not an empty shell
// and not an object carrying an empty pools array. The fixture's GPU exists
// but is unclassified, so it claims no pool.
//
// The plausible alternatives — emitting "memory":{}, emitting a memory object
// with zero pools, or giving the unclassified GPU an empty-string pool_id —
// would each tell a client a measurement exists when none was taken, which is
// the exact blur of zero and unknown this wire refuses.
func TestBuildResponse_OmitsMemoryEntirelyWhenNoPoolsAndNoRAM(t *testing.T) {
	static := []GPUInfo{{
		Name:      "Unclassified GPU",
		VramBytes: 8 << 30,
		statsKey:  "gpu-x",
	}}
	typed, raw := buildResponseDecode(t, static, nil, 0, 0, statsSnapshot{})

	assert.NotContains(t, raw, "memory", "no RAM figure and no derivable pool: memory must be absent")
	assert.Nil(t, typed.Memory)
	require.Len(t, typed.GPUs, 1)
	assert.Empty(t, typed.GPUs[0].PoolID, "an unclassified GPU names no pool")

	gpusObj, ok := raw["GPUs"].([]any)
	require.True(t, ok, "GPUs must decode as an array")
	require.Len(t, gpusObj, 1)
	gpuObj, ok := gpusObj[0].(map[string]any)
	require.True(t, ok, "gpu 0 must decode as an object")
	assert.NotContains(t, gpuObj, "pool_id", "an unattached GPU must not carry an empty pool_id")
}

// TestBuildResponse_ReportsOverBudgetCommitmentUnclamped pins that an
// over-budget GPU commitment travels on the wire unmodified. The fixture is
// the measured M2 Max case: GPU commitment 61689942426 (57.54 GiB) against
// the 60129542144 (56.0 GiB) wired budget — legal, because the wired limit
// is a purging threshold, not a hard cap. Both figures are injected through
// the fixture (gpuBudget 60129542144), so the over-budget premise holds on
// every host, not only on the machine whose sysctl happens to match.
//
// Which number is which: GPUs[0].vram_used_bytes (61689942426) is the GPU's
// own commitment on the shared pool; the host pool's used_bytes is
// snap.MemUsedBytes (46552981504), the independently sampled host pressure —
// pools.go records that these are two measures of one pool, not buckets of
// it, and that the pool's figure is deliberately not adjusted for GPU
// commitment. The plausible alternatives — clamping the commitment to the
// budget, or overwriting the pool's used_bytes with the GPU figure — would
// launder numbers a renderer needs raw; clamping is the renderer's job.
func TestBuildResponse_ReportsOverBudgetCommitmentUnclamped(t *testing.T) {
	static := []GPUInfo{{
		Name:          "Apple M2 Max",
		VramBytes:     60129542144,
		VramUsedBytes: 61689942426,
		statsKey:      "ioreg:2a",
		poolKind:      noderec.MemoryPoolUnified,
	}}
	const hostUsed uint64 = 46552981504
	snap := statsSnapshot{MemUsedBytes: hostUsed}
	typed, _ := buildResponseDecode(t, static, nil, 68719476736, 60129542144, snap)

	require.Len(t, typed.GPUs, 1)
	assert.Equal(t, uint64(61689942426), typed.GPUs[0].VramUsedBytes,
		"the commitment must travel exactly; clamping is the renderer's job")

	require.NotNil(t, typed.Memory)
	require.Len(t, typed.Memory.Pools, 1, "the unified GPU draws on the host pool; no second pool")
	assert.Equal(t, hostUsed, typed.Memory.Pools[0].UsedBytes,
		"the host pool carries the host pressure figure, not the GPU commitment")
}
