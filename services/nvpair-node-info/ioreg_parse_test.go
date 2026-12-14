// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nvpair-shared/noderec"
)

const ioRegistryGPUFixture = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN"
  "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><array>
<dict>
  <key>IORegistryEntryID</key><integer>42</integer>
  <key>IORegistryEntryName</key><string>AGXAccelerator</string>
  <key>IOObjectClass</key><string>AGXAcceleratorG15X</string>
  <key>model</key><string>Apple M3 Max</string>
  <key>PerformanceStatistics</key><dict>
    <key>Device Utilization %</key><integer>137</integer>
    <key>Alloc system memory</key><integer>8589934592</integer>
    <key>In use system memory</key><integer>4294967296</integer>
  </dict>
</dict>
<dict>
  <key>IORegistryEntryID</key><integer>99</integer>
  <key>IORegistryEntryName</key><string>AMD Radeon Pro</string>
  <key>IOObjectClass</key><string>AMDRadeonX6000</string>
  <key>VRAM,totalMB</key><integer>8192</integer>
  <key>PerformanceStatistics</key><dict>
    <key>Device Utilization %</key><integer>25</integer>
    <key>vramUsedBytes</key><integer>2147483648</integer>
    <key>vramFreeBytes</key><integer>6442450944</integer>
  </dict>
</dict>
</array></plist>`

// TestParseIORegistryGPUs_AppleGPUReportsBudgetAsCapacityAndAllocAsUsage pins
// the macOS capacity fix: an Apple GPU's capacity is the Metal working-set
// budget passed in — never total system RAM — and its usage is the
// "Alloc system memory" commitment, not "In use system memory", which is blind
// to GPU allocations. The fixture's two counters deliberately differ (8 GiB
// allocated vs 4 GiB in use) so reading the wrong one is observable.
func TestParseIORegistryGPUs_AppleGPUReportsBudgetAsCapacityAndAllocAsUsage(t *testing.T) {
	const gpuBudget = uint64(30 << 30)
	records, err := parseIORegistryGPUs([]byte(ioRegistryGPUFixture), gpuBudget)
	require.NoError(t, err, "parseIORegistryGPUs() error")
	require.Len(t, records, 2)

	apple := records[0]
	require.Equal(t, "ioreg:2a", apple.statsKey, "unexpected Apple identity (%v)", apple)
	require.Equal(t, "Apple M3 Max", apple.name, "unexpected Apple identity (%v)", apple)
	require.Equal(t, gpuBudget, apple.vramTotal, "unexpected Apple memory (%v)", apple)
	require.Equal(t, uint64(8<<30), apple.vramUsed, "unexpected Apple memory (%v)", apple)
	require.Equal(t, noderec.MemoryPoolUnified, apple.poolKind, "unexpected Apple pool kind (%v)", apple)
	require.Equal(t, uint32(100), apple.utilizationPct, "Apple utilization")
	require.True(t, apple.utilizationValid, "Apple utilization")

	discrete := records[1]
	require.Equal(t, "ioreg:63", discrete.statsKey, "unexpected discrete identity (%v)", discrete)
	require.Equal(t, "AMD Radeon Pro", discrete.name, "unexpected discrete identity (%v)", discrete)
	require.Equal(t, uint64(8<<30), discrete.vramTotal, "unexpected discrete memory (%v)", discrete)
	require.Equal(t, uint64(2<<30), discrete.vramUsed, "unexpected discrete memory (%v)", discrete)
	require.Equal(t, noderec.MemoryPoolDevice, discrete.poolKind, "unexpected discrete pool kind (%v)", discrete)
	require.Equal(t, uint32(25), discrete.utilizationPct, "discrete utilization")
	require.True(t, discrete.utilizationValid, "discrete utilization")
}

func TestParseIORegistryGPUs_UnifiedGPUWithoutBudgetReportsNoCapacity(t *testing.T) {
	records, err := parseIORegistryGPUs([]byte(ioRegistryGPUFixture), 0)
	require.NoError(t, err, "parseIORegistryGPUs() error")
	require.Len(t, records, 2)

	apple := records[0]
	// An unknown budget means zero capacity, never a fallback to total RAM:
	// that fallback is the defect this change removes. The GPU is still
	// classified unified, so consumers know it shares host memory.
	require.Equal(t, uint64(0), apple.vramTotal, "unknown budget reported a capacity (%v)", apple)
	require.Equal(t, noderec.MemoryPoolUnified, apple.poolKind, "unexpected Apple pool kind (%v)", apple)
}

// TestParseIORegistryGPUs_AppleCommitmentBeyondBudgetIsReportedUnclamped pins
// that capacity and usage are reported as measured, never clamped to each
// other. This is not hypothetical: the wired limit is a purging threshold, not
// a hard cap, and commitment was measured at 57.54 GiB against a 56.0 GiB
// budget without an allocation failure. Clamping here would make an oversubscribed
// host look healthy, and belongs to the renderer instead.
func TestParseIORegistryGPUs_AppleCommitmentBeyondBudgetIsReportedUnclamped(t *testing.T) {
	const fixture = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><array><dict>
  <key>IORegistryEntryID</key><integer>42</integer>
  <key>IOObjectClass</key><string>AGXAcceleratorG15X</string>
  <key>PerformanceStatistics</key><dict>
    <key>Alloc system memory</key><integer>34359738368</integer>
  </dict>
</dict></array></plist>`
	records, err := parseIORegistryGPUs([]byte(fixture), 16<<30)
	require.NoError(t, err, "parseIORegistryGPUs() error")
	require.Len(t, records, 1)
	record := records[0]
	require.Equal(t, uint64(16<<30), record.vramTotal, "unexpected Apple capacity (%v)", record)
	require.Equal(t, uint64(32<<30), record.vramUsed,
		"commitment above capacity must be reported as measured (%v)", record)
	require.Greater(t, record.vramUsed, record.vramTotal,
		"the fixture must actually exercise over-commitment (%v)", record)

	// The same figures must survive into the response, which is where a clamp
	// would most plausibly be introduced.
	static := []GPUInfo{{
		Name: record.name, VramBytes: record.vramTotal,
		VramUsedBytes: record.vramUsed, statsKey: record.statsKey,
		poolKind: record.poolKind,
	}}
	snap := statsSnapshot{GPU: map[string]gpuStat{record.statsKey: {VRAMUsed: record.vramUsed}}}
	typed, raw := buildResponseDecode(t, static, nil, 64<<30, 0, snap)
	require.Len(t, typed.GPUs, 1)
	assert.Equal(t, uint64(32<<30), typed.GPUs[0].VramUsedBytes, "response clamped the commitment")
	assert.Equal(t, uint64(16<<30), typed.GPUs[0].VramBytes, "response clamped the capacity")
	gpus, ok := raw["GPUs"].([]any)
	require.True(t, ok, "raw GPUs array (%v)", raw["GPUs"])
	require.Len(t, gpus, 1)
	gpu, ok := gpus[0].(map[string]any)
	require.True(t, ok, "raw GPU entry (%T)", gpus[0])
	assert.Equal(t, float64(32<<30), gpu["vram_used_bytes"], "wire clamped the commitment")
	assert.Equal(t, float64(16<<30), gpu["vram_bytes"], "wire clamped the capacity")
}

func TestParseIORegistryGPUs_AppleGPUWithoutAllocCounterReportsNoUsage(t *testing.T) {
	const fixture = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><array><dict>
  <key>IORegistryEntryID</key><integer>42</integer>
  <key>IOObjectClass</key><string>AGXAcceleratorG15X</string>
  <key>PerformanceStatistics</key><dict>
    <key>In use system memory</key><integer>4294967296</integer>
  </dict>
</dict></array></plist>`
	records, err := parseIORegistryGPUs([]byte(fixture), 16<<30)
	require.NoError(t, err, "parseIORegistryGPUs() error")
	require.Len(t, records, 1)
	record := records[0]
	// Without "Alloc system memory" there is no commitment to report: usage
	// stays zero so the response omits vram_used_bytes rather than
	// substituting "In use system memory" (the fixture carries 4 GiB of it)
	// or a system figure.
	require.Equal(t, uint64(0), record.vramUsed, "missing alloc counter substituted another figure (%v)", record)
	require.Equal(t, uint64(16<<30), record.vramTotal, "unexpected Apple capacity (%v)", record)

	static := []GPUInfo{{Name: record.name, VramBytes: record.vramTotal, statsKey: record.statsKey}}
	snap := statsSnapshot{GPU: map[string]gpuStat{record.statsKey: {VRAMUsed: record.vramUsed}}}
	typed, raw := buildResponseDecode(t, static, nil, 16<<30, 0, snap)
	require.Len(t, typed.GPUs, 1)
	assert.Equal(t, uint64(0), typed.GPUs[0].VramUsedBytes)
	gpus, ok := raw["GPUs"].([]any)
	require.True(t, ok)
	require.Len(t, gpus, 1)
	gpu, ok := gpus[0].(map[string]any)
	require.True(t, ok)
	assert.NotContains(t, gpu, "vram_used_bytes", "zero usage must omit the field rather than report 0")
}

func TestParseIORegistryGPUs_RecursesAndOmitsMissingMetrics(t *testing.T) {
	const fixture = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><array><dict>
<key>IORegistryEntryChildren</key><array><dict>
  <key>IORegistryEntryID</key><integer>7</integer>
  <key>IOObjectClass</key><string>IntelAccelerator</string>
</dict></array>
</dict></array></plist>`
	records, err := parseIORegistryGPUs([]byte(fixture), 16<<30)
	require.NoError(t, err, "parseIORegistryGPUs() error")
	require.Len(t, records, 1)
	got := records[0]
	require.Equal(t, "IntelAccelerator", got.name, "unexpected fallback identity (%v)", got)
	require.Equal(t, "ioreg:7", got.statsKey, "unexpected fallback identity (%v)", got)
	require.Equal(t, uint64(0), got.vramTotal, "missing metrics should remain zero (%v)", got)
	require.Equal(t, uint64(0), got.vramUsed, "missing metrics should remain zero (%v)", got)
	require.Equal(t, uint32(0), got.utilizationPct, "missing metrics should remain zero (%v)", got)
	require.False(t, got.utilizationValid, "missing metrics should remain zero (%v)", got)
	// The GPU budget passed above never becomes a discrete GPU's capacity, and
	// a GPU with no derived total stays unclassified: claiming a pool it does
	// not provably belong to would be a worse report than an omission.
	require.Equal(t, noderec.MemoryPoolKind(""), got.poolKind, "missing metrics should remain unclassified (%v)", got)
}

func TestParseIORegistryGPUs_PreservesDedicatedCounterPresence(t *testing.T) {
	const fixture = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><array>
<dict>
  <key>IORegistryEntryID</key><integer>8</integer>
  <key>IORegistryEntryName</key><string>Free Only</string>
  <key>PerformanceStatistics</key><dict>
    <key>vramFreeBytes</key><integer>6442450944</integer>
    <key>Alloc system memory</key><integer>1073741824</integer>
  </dict>
</dict>
<dict>
  <key>IORegistryEntryID</key><integer>9</integer>
  <key>IORegistryEntryName</key><string>Idle Dedicated</string>
  <key>PerformanceStatistics</key><dict>
    <key>Device Utilization %</key><integer>0</integer>
    <key>vramUsedBytes</key><integer>0</integer>
    <key>vramFreeBytes</key><integer>8589934592</integer>
    <key>Alloc system memory</key><integer>2147483648</integer>
  </dict>
</dict>
<dict>
  <key>IORegistryEntryID</key><integer>10</integer>
  <key>IORegistryEntryName</key><string>AMD Alias Counters</string>
  <key>PerformanceStatistics</key><dict>
    <key>GPU Activity(%)</key><integer>67</integer>
    <key>inUseVidMemoryBytes</key><integer>3221225472</integer>
    <key>vramFreeBytes</key><integer>5368709120</integer>
  </dict>
</dict>
</array></plist>`
	records, err := parseIORegistryGPUs([]byte(fixture), 0)
	require.NoError(t, err, "parseIORegistryGPUs() error")
	require.Len(t, records, 3)
	require.Equal(t, uint64(0), records[0].vramTotal, "free-only counters inferred false capacity")
	require.Equal(t, uint64(1<<30), records[0].vramUsed, "free-only counters inferred false capacity")
	require.False(t, records[0].utilizationValid, "missing utilization reported valid")
	require.Equal(t, uint64(8<<30), records[1].vramTotal, "explicit zero used counter was not preserved")
	require.Equal(t, uint64(0), records[1].vramUsed, "explicit zero used counter was not preserved")
	require.Equal(t, uint32(0), records[1].utilizationPct, "explicit zero used counter was not preserved")
	require.True(t, records[1].utilizationValid, "explicit zero used counter was not preserved")
	require.Equal(t, uint64(8<<30), records[2].vramTotal, "alias counters were not normalized")
	require.Equal(t, uint64(3<<30), records[2].vramUsed, "alias counters were not normalized")
	require.Equal(t, uint32(67), records[2].utilizationPct, "alias counters were not normalized")
	require.True(t, records[2].utilizationValid, "alias counters were not normalized")
}

func TestParseIORegistryGPUs_RejectsMalformedPlist(t *testing.T) {
	_, err := parseIORegistryGPUs([]byte("<plist>"), 0)
	require.Error(t, err, "malformed plist returned nil error")
}

// TestParseIORegistryGPUs_MarksVRAMUsageSampledOnlyWhenACounterWasPresent
// pins the per-adapter provenance the pool headroom is gated on. The flag
// follows the presence of a counter in the plist, never its value: an
// explicit zero in vramUsedBytes is a reading, a missing counter is not. The
// "Alloc system memory" substitute for a discrete GPU without a dedicated
// counter stays unsampled — it is a different accounting domain than the
// adapter's own VRAM, so no headroom may ride on it.
func TestParseIORegistryGPUs_MarksVRAMUsageSampledOnlyWhenACounterWasPresent(t *testing.T) {
	const fixture = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><array>
<dict>
  <key>IORegistryEntryID</key><integer>1</integer>
  <key>IORegistryEntryName</key><string>Idle Dedicated</string>
  <key>VRAM,totalMB</key><integer>8192</integer>
  <key>PerformanceStatistics</key><dict>
    <key>vramUsedBytes</key><integer>0</integer>
  </dict>
</dict>
<dict>
  <key>IORegistryEntryID</key><integer>2</integer>
  <key>IORegistryEntryName</key><string>Alias Dedicated</string>
  <key>VRAM,totalMB</key><integer>8192</integer>
  <key>PerformanceStatistics</key><dict>
    <key>inUseVidMemoryBytes</key><integer>3221225472</integer>
  </dict>
</dict>
<dict>
  <key>IORegistryEntryID</key><integer>3</integer>
  <key>IORegistryEntryName</key><string>Alloc Substitute</string>
  <key>VRAM,totalMB</key><integer>8192</integer>
  <key>PerformanceStatistics</key><dict>
    <key>Alloc system memory</key><integer>1073741824</integer>
  </dict>
</dict>
<dict>
  <key>IORegistryEntryID</key><integer>4</integer>
  <key>IOObjectClass</key><string>AGXAcceleratorG15X</string>
  <key>model</key><string>Apple M3 Max</string>
  <key>PerformanceStatistics</key><dict>
    <key>Alloc system memory</key><integer>8589934592</integer>
  </dict>
</dict>
<dict>
  <key>IORegistryEntryID</key><integer>5</integer>
  <key>IOObjectClass</key><string>AGXAcceleratorG15X</string>
  <key>model</key><string>Apple M3 Max Idle</string>
  <key>PerformanceStatistics</key><dict>
    <key>In use system memory</key><integer>4294967296</integer>
  </dict>
</dict>
</array></plist>`
	records, err := parseIORegistryGPUs([]byte(fixture), 16<<30)
	require.NoError(t, err, "parseIORegistryGPUs() error")
	require.Len(t, records, 5)

	// A present counter whose value is zero is a reading, not an absence.
	require.True(t, records[0].vramUsedSampled, "explicit zero vramUsedBytes must be sampled (%v)", records[0])
	// The AMD alias counter is the same dedicated figure under another name.
	require.True(t, records[1].vramUsedSampled, "inUseVidMemoryBytes must be sampled (%v)", records[1])
	// The substitute fills the figure but proves nothing about the adapter's
	// own VRAM counter.
	require.False(t, records[2].vramUsedSampled, "Alloc substitute must not claim VRAM provenance (%v)", records[2])
	require.Equal(t, uint64(1<<30), records[2].vramUsed, "the substitute figure is still reported (%v)", records[2])
	// An Apple GPU's usage figure is the Alloc ledger itself; present means read.
	require.True(t, records[3].vramUsedSampled, "present Alloc ledger must be sampled (%v)", records[3])
	// An absent ledger leaves usage zero and claims no provenance.
	require.False(t, records[4].vramUsedSampled, "missing Alloc ledger must not be sampled (%v)", records[4])
	require.Equal(t, uint64(0), records[4].vramUsed, "missing ledger must not substitute another figure (%v)", records[4])
}
