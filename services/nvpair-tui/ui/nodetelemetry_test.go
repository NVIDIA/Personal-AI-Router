// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"strings"
	"testing"

	"nvpair-shared/noderec"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHardwareSummary_ShowsAgeOfValidGPUUtilization(t *testing.T) {
	test := func(name string, age int64, want string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			info := noderec.NodeInfo{
				GPUs:           []noderec.GPUInfo{{Name: "GPU", VramBytes: 1 << 30, UtilizationPercent: 55}},
				TelemetryValid: true, MSSince: age,
			}

			line := strings.Join(hardwareSummary(info), "\n")

			assert.Contains(t, line, want)
			assert.Contains(t, line, "GPU")
			assert.Contains(t, line, "1.0 GiB")
		})
	}
	test("new sample", 0, "55% (0s ago)")
	test("negative age is clamped", -1, "55% (0s ago)")
	test("sample ten minutes old", 600000, "55% (10m ago)")
	test("sample two hours old", 7200000, "55% (2h ago)")
	test("sample two days old", 172800000, "55% (2d ago)")
}

func TestHardwareSummary_OmitsUtilizationWhenNoValidGPUSampleExists(t *testing.T) {
	info := noderec.NodeInfo{
		GPUs:           []noderec.GPUInfo{{Name: "GPU", VramBytes: 1 << 30}},
		TelemetryValid: false,
	}

	line := strings.Join(hardwareSummary(info), "\n")

	assert.Contains(t, line, "--%")
	assert.NotContains(t, line, "0%")
	assert.NotContains(t, line, "ago")
	assert.Contains(t, line, "GPU")
	assert.Contains(t, line, "1.0 GiB")
}

func TestHardwareSummary_HandlesMissingMetrics(t *testing.T) {
	assert.Empty(t, hardwareSummary(noderec.NodeInfo{}))
}

func TestHardwareSummary_MarksUnifiedGPUAndSharedRAM(t *testing.T) {
	// The design's worked example: one pool, reported once. The GPU line says
	// which pool it draws on and the budget the driver publishes for it; the
	// RAM line measures the pool itself. A used / total pair on the GPU line
	// would report the same bytes a second time, as if the GPU held a bucket
	// of its own.
	info := noderec.NodeInfo{
		GPUs: []noderec.GPUInfo{{
			Name: "Apple M2 Max", PoolID: "host",
			// The adapter's own figures deliberately differ from the pool's
			// published budget, so the assertion below pins the limit to the
			// pool: a renderer reading the per-adapter field instead would
			// print a different figure — and a Linux unified adapter
			// publishes no such field at all.
			VramBytes: 68719476736, VramUsedBytes: 48758800384,
		}},
		Memory: &noderec.MemoryInfo{
			TotalBytes: 68719476736, UsedBytes: 46552981504,
			Pools: []noderec.MemoryPool{{
				ID: "host", Kind: noderec.MemoryPoolUnified,
				TotalBytes: 68719476736, UsedBytes: 46552981504,
				GPUBudgetBytes: 60129542144,
			}},
		},
	}

	lines := hardwareSummary(info)
	require.Len(t, lines, 2)

	assert.Equal(t, "  Apple M2 Max                 unified   --%  limit 56.0 GiB", lines[0])
	assert.Contains(t, lines[1], "RAM (shared pool)")
	assert.Contains(t, lines[1], "43.4 GiB / 64.0 GiB")
}

func TestHardwareSummary_LeavesDeviceGPUUnmarked(t *testing.T) {
	// A discrete-GPU host: the GPU's pool is its own VRAM and the host RAM is a
	// separate pool, so neither line may claim a shared pool.
	info := noderec.NodeInfo{
		GPUs: []noderec.GPUInfo{{
			Name: "RTX 4090", PoolID: "device:0",
			VramBytes: 24 * (1 << 30), VramUsedBytes: 8 * (1 << 30),
		}},
		Memory: &noderec.MemoryInfo{
			TotalBytes: 64 * (1 << 30), UsedBytes: 12 * (1 << 30),
			Pools: []noderec.MemoryPool{
				{ID: "device:0", Kind: noderec.MemoryPoolDevice, TotalBytes: 24 * (1 << 30), UsedBytes: 8 * (1 << 30)},
				{ID: "host", Kind: noderec.MemoryPoolHost, TotalBytes: 64 * (1 << 30), UsedBytes: 12 * (1 << 30)},
			},
		},
	}

	lines := hardwareSummary(info)
	require.Len(t, lines, 2)

	assert.NotContains(t, lines[0], "unified")
	assert.Contains(t, lines[1], "RAM")
	assert.NotContains(t, lines[1], "shared")
}

func TestHardwareSummary_LabelsSharedRAMWhenAnyGPUDrawsOnIt(t *testing.T) {
	// A host with both kinds of pool and the discrete adapter listed first — a
	// GB10 with a discrete card, or an Apple host with an eGPU. The producer marks
	// the host pool unified whenever any GPU draws on it, whatever order they are
	// listed in, so the shared-pool label must not depend on the first row.
	info := noderec.NodeInfo{
		GPUs: []noderec.GPUInfo{
			{
				Name: "RTX 4090", PoolID: "device:0",
				VramBytes: 24 * (1 << 30), VramUsedBytes: 8 * (1 << 30),
			},
			{
				Name: "Apple M4 Max", PoolID: "host",
				VramBytes: 56 * (1 << 30), VramUsedBytes: 12 * (1 << 30),
			},
		},
		Memory: &noderec.MemoryInfo{
			TotalBytes: 64 * (1 << 30), UsedBytes: 20 * (1 << 30),
			Pools: []noderec.MemoryPool{
				{ID: "device:0", Kind: noderec.MemoryPoolDevice, TotalBytes: 24 * (1 << 30), UsedBytes: 8 * (1 << 30)},
				{ID: "host", Kind: noderec.MemoryPoolUnified, TotalBytes: 64 * (1 << 30), UsedBytes: 20 * (1 << 30), GPUBudgetBytes: 56 * (1 << 30)},
			},
		},
	}

	lines := hardwareSummary(info)
	require.Len(t, lines, 3)

	// The device pool is that GPU's own VRAM, so its row stays unmarked and
	// keeps its own byte pair; the unified row carries the marker and the
	// published limit instead, and the RAM row still says the pool it measures
	// is shared.
	assert.NotContains(t, lines[0], "unified")
	assert.Contains(t, lines[0], "8.0 GiB / 24.0 GiB")
	assert.Contains(t, lines[1], "unified")
	assert.Contains(t, lines[1], "limit 56.0 GiB")
	assert.NotContains(t, lines[1], "12.0 GiB / 56.0 GiB")
	assert.Contains(t, lines[2], "RAM (shared pool)")
	assert.Contains(t, lines[2], "20.0 GiB / 64.0 GiB")
}

func TestHardwareSummary_StillPrintsGPUsWhenHostRAMIsAbsent(t *testing.T) {
	// A device-pool-only payload publishes no total_bytes. The RAM gate must
	// skip the line, not print zeros for a measurement the node never made.
	info := noderec.NodeInfo{
		GPUs: []noderec.GPUInfo{{
			Name: "RTX 4090", PoolID: "device:0",
			VramBytes: 24 * (1 << 30), VramUsedBytes: 8 * (1 << 30),
		}},
		Memory: &noderec.MemoryInfo{
			Pools: []noderec.MemoryPool{
				{ID: "device:0", Kind: noderec.MemoryPoolDevice, TotalBytes: 24 * (1 << 30), UsedBytes: 8 * (1 << 30)},
			},
		},
	}

	lines := hardwareSummary(info)
	require.Len(t, lines, 1)
	assert.Contains(t, lines[0], "8.0 GiB / 24.0 GiB")
	assert.NotContains(t, strings.Join(lines, "\n"), "RAM")
}

func TestHardwareSummary_MarksAUnifiedGPUWhoseCapacityIsUnknown(t *testing.T) {
	// The Grace-Blackwell / DGX Spark shape: nvidia-smi answers [N/A] for the
	// adapter's memory total, so the adapter publishes no vram_bytes and the
	// producer publishes no gpu_budget_bytes either — there is no cap on such
	// a platform, and inventing one is worse than omitting it. The marker is
	// the only thing that can say why the line shows no byte figure and no
	// limit.
	info := noderec.NodeInfo{
		GPUs: []noderec.GPUInfo{{Name: "GB300", PoolID: "host"}},
		Memory: &noderec.MemoryInfo{
			TotalBytes: 480 * (1 << 30), UsedBytes: 40 * (1 << 30),
			Pools: []noderec.MemoryPool{
				{ID: "host", Kind: noderec.MemoryPoolUnified, TotalBytes: 480 * (1 << 30), UsedBytes: 40 * (1 << 30)},
			},
		},
	}

	lines := hardwareSummary(info)
	require.Len(t, lines, 2)
	assert.Contains(t, lines[0], "unified")
	assert.NotContains(t, lines[0], "0 B")
	assert.NotContains(t, lines[0], " / ")
	assert.NotContains(t, lines[0], "limit", "no published cap means no limit, not a zero one")
	assert.NotContains(t, lines[0], "GiB", "no byte figure takes the pair's place")
}

func TestHardwareSummary_EndsTheUnifiedGPULineAfterItsUtilizationWhenNoCapIsPublished(t *testing.T) {
	// The same Linux unified shape with a live sample: the line ends after the
	// utilization. Nothing reserves a slot for a limit or a byte pair the
	// response does not carry — a figure the node never published is absent,
	// not blank, and not zero. The device line's "--" for a genuinely missing
	// numerator is a different fact and stays visibly distinct.
	info := noderec.NodeInfo{
		GPUs: []noderec.GPUInfo{{Name: "GB300", PoolID: "host", UtilizationPercent: 12}},
		Memory: &noderec.MemoryInfo{
			TotalBytes: 480 * (1 << 30), UsedBytes: 40 * (1 << 30),
			Pools: []noderec.MemoryPool{
				{ID: "host", Kind: noderec.MemoryPoolUnified, TotalBytes: 480 * (1 << 30), UsedBytes: 40 * (1 << 30)},
			},
		},
		TelemetryValid: true,
	}

	lines := hardwareSummary(info)
	require.Len(t, lines, 2)
	assert.Equal(t, "  GB300                        unified  12% (0s ago)", lines[0])
}

func TestHardwareSummary_ForwardsHostPoolHeadroomOnTheRAMLine(t *testing.T) {
	// The clause forwards the host pool's published available_bytes — found by
	// id, never by kind or position — and the producer decides the subtraction
	// behind it, so the TUI must not recompute it. The pool's headroom figure
	// deliberately differs from the top-level total − used, so a renderer that
	// derived the clause from the RAM pair, or read any pool but the one named
	// "host", would print a different figure and fail here.
	test := func(name string, info noderec.NodeInfo) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			lines := hardwareSummary(info)
			require.Len(t, lines, len(info.GPUs)+1)

			ram := lines[len(lines)-1]
			assert.Contains(t, ram, "34.0 GiB / 64.0 GiB")
			assert.Contains(t, ram, "25.0 GiB free for a model")
		})
	}
	test("unified host pool", noderec.NodeInfo{
		GPUs: []noderec.GPUInfo{{Name: "Apple M4 Max", PoolID: "host"}},
		Memory: &noderec.MemoryInfo{
			TotalBytes: 64 * (1 << 30), UsedBytes: 34 * (1 << 30),
			Pools: []noderec.MemoryPool{{
				ID: "host", Kind: noderec.MemoryPoolUnified,
				TotalBytes: 64 * (1 << 30), UsedBytes: 34 * (1 << 30),
				AvailableBytes: 25 * (1 << 30),
			}},
		},
	})
	test("plain host pool beside a device pool", noderec.NodeInfo{
		GPUs: []noderec.GPUInfo{{
			Name: "RTX 4090", PoolID: "device:0",
			VramBytes: 24 * (1 << 30), VramUsedBytes: 8 * (1 << 30),
		}},
		Memory: &noderec.MemoryInfo{
			TotalBytes: 64 * (1 << 30), UsedBytes: 34 * (1 << 30),
			Pools: []noderec.MemoryPool{
				{ID: "device:0", Kind: noderec.MemoryPoolDevice, TotalBytes: 24 * (1 << 30), UsedBytes: 8 * (1 << 30), AvailableBytes: 16 * (1 << 30)},
				{ID: "host", Kind: noderec.MemoryPoolHost, TotalBytes: 64 * (1 << 30), UsedBytes: 34 * (1 << 30), AvailableBytes: 25 * (1 << 30)},
			},
		},
	})
}

func TestHardwareSummary_OmitsTheHeadroomClauseTheWireCannotDistinguish(t *testing.T) {
	// available_bytes is omitempty on the wire, so a pool saturated at zero and
	// a pool whose usage was never read arrive as the same bytes — and a
	// response may carry no host pool at all. Both omit the clause: printing
	// "0 B free" would assert an emptiness nobody measured, the same documented
	// cost usedFigure carries.
	test := func(name string, pools []noderec.MemoryPool) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			info := noderec.NodeInfo{
				Memory: &noderec.MemoryInfo{
					TotalBytes: 64 * (1 << 30), UsedBytes: 34 * (1 << 30),
					Pools: pools,
				},
			}

			lines := hardwareSummary(info)
			require.Len(t, lines, 1)
			assert.Contains(t, lines[0], "34.0 GiB / 64.0 GiB")
			assert.NotContains(t, lines[0], "free")
		})
	}
	test("host pool publishes no headroom", []noderec.MemoryPool{
		{ID: "host", Kind: noderec.MemoryPoolHost, TotalBytes: 64 * (1 << 30), UsedBytes: 34 * (1 << 30)},
	})
	test("no host pool at all", []noderec.MemoryPool{
		{ID: "device:0", Kind: noderec.MemoryPoolDevice, TotalBytes: 24 * (1 << 30), UsedBytes: 8 * (1 << 30), AvailableBytes: 16 * (1 << 30)},
	})
}

func TestHardwareSummary_PrintsDashWhenTheMemoryFigureIsAbsent(t *testing.T) {
	// A published ceiling with no usage figure. The wire cannot do better:
	// vram_used_bytes and memory.used_bytes are both omitempty, so the two
	// shapes below are indistinguishable from a device that really measured
	// zero. Printing "0 B" would assert an emptiness nobody measured.
	test := func(name string, info noderec.NodeInfo, want string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			lines := hardwareSummary(info)
			require.Len(t, lines, 1)

			assert.Contains(t, lines[0], want, "the capacity must stay visible")
			assert.NotContains(t, lines[0], "0 B", "an absent figure must not read as a measured zero")
		})
	}
	test("gpu ceiling published, usage figure absent", noderec.NodeInfo{
		GPUs: []noderec.GPUInfo{{Name: "RTX 4090", VramBytes: 24 * (1 << 30)}},
	}, "-- / 24.0 GiB")
	test("ram ceiling published, usage figure absent", noderec.NodeInfo{
		Memory: &noderec.MemoryInfo{TotalBytes: 64 * (1 << 30)},
	}, "-- / 64.0 GiB")
}

func TestHardwareSummary_StillPrintsBytesWhenTheMemoryFigureIsReported(t *testing.T) {
	// The other half of the rule: a figure that is there keeps printing bytes.
	// Only the zero-with-a-ceiling shape becomes a dash.
	test := func(name string, info noderec.NodeInfo, want string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			lines := hardwareSummary(info)
			require.Len(t, lines, 1)

			assert.Contains(t, lines[0], want)
			assert.NotContains(t, lines[0], "-- /")
		})
	}
	test("gpu usage reported", noderec.NodeInfo{
		GPUs: []noderec.GPUInfo{{
			Name: "RTX 4090", VramBytes: 24 * (1 << 30), VramUsedBytes: 8 * (1 << 30),
		}},
	}, "8.0 GiB / 24.0 GiB")
	test("ram usage reported", noderec.NodeInfo{
		Memory: &noderec.MemoryInfo{TotalBytes: 64 * (1 << 30), UsedBytes: 12 * (1 << 30)},
	}, "12.0 GiB / 64.0 GiB")
}

func TestHardwareSummary_LeavesAPoolIDWithNoMatchingPoolUnmarked(t *testing.T) {
	// A pool id that matches nothing is version skew or a dropped field: report
	// it as unknown rather than guessing a kind. The GPU's own bytes still print.
	info := noderec.NodeInfo{
		GPUs: []noderec.GPUInfo{{
			Name: "RTX 4090", PoolID: "device:9",
			VramBytes: 24 * (1 << 30), VramUsedBytes: 8 * (1 << 30),
		}},
		Memory: &noderec.MemoryInfo{
			TotalBytes: 64 * (1 << 30), UsedBytes: 12 * (1 << 30),
			Pools: []noderec.MemoryPool{
				{ID: "host", Kind: noderec.MemoryPoolHost, TotalBytes: 64 * (1 << 30), UsedBytes: 12 * (1 << 30)},
			},
		},
	}

	lines := hardwareSummary(info)
	require.Len(t, lines, 2)
	assert.NotContains(t, lines[0], "unified")
	assert.Contains(t, lines[0], "8.0 GiB / 24.0 GiB")
}

func TestHardwareSummary_DoesNotPanicOnAGPUPoolIDWithNoMemoryObject(t *testing.T) {
	// A peer that does not follow the contract: our own producer cannot send this
	// shape, because pools travel inside the memory object and a GPU only gets a
	// pool id once a pool was derived for it. A hand-built response can, and the
	// lookup would dereference a nil *MemoryInfo. A panic inside View() takes the
	// whole program down, and hardware reaches this screen from authenticated
	// peers and public previews alike.
	info := noderec.NodeInfo{
		GPUs: []noderec.GPUInfo{{
			Name: "RTX 4090", PoolID: "host",
			VramBytes: 24 * (1 << 30), VramUsedBytes: 8 * (1 << 30),
		}},
	}

	var lines []string
	require.NotPanics(t, func() { lines = hardwareSummary(info) })

	require.Len(t, lines, 1)
	assert.NotContains(t, lines[0], "unified", "a pool that was never published cannot be named")
	assert.Contains(t, lines[0], "8.0 GiB / 24.0 GiB", "the GPU's own bytes are still reported")
}

func TestHumanBytes_FormatsByteCounts(t *testing.T) {
	test := func(name string, in uint64, want string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, want, humanBytes(in))
		})
	}
	test("zero bytes", 0, "0 B")
	test("bytes below one KiB", 512, "512 B")
	test("one KiB", 1024, "1.0 KiB")
	test("one GiB", 1<<30, "1.0 GiB")
	test("eight GiB", 8*(1<<30), "8.0 GiB")
	test("thirty-two GiB", 32*(1<<30), "32.0 GiB")
	test("three digits omit the decimal", 128*(1<<30), "128 GiB")
	test("four TiB", 4*(1<<40), "4.0 TiB")
}
