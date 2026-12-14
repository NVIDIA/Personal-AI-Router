// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest'
import type { SystemTopology } from '@/shared/types/hardware'
import type { NodeMetricsHistory } from '@/ui/stores/metrics.store'
import { CHART_COLORS } from '@/ui/constants/colors'
import {
    buildHardwareMemoryMeters,
    buildRoutingMemoryMeters
} from '@/ui/utils/memory-meters'
import { buildRadialChartMetrics } from '@/ui/utils/build-radial-chart-metrics'
import { getGpuColor, getVramColor } from '@/ui/utils/colors'

function systemTopology(overrides: Partial<SystemTopology> = {}): SystemTopology {
    return {
        cpu: { model: 'Test CPU', cores: 8, threads: 8 },
        gpus: [],
        ram: 0,
        pools: [],
        storage: [],
        ...overrides
    }
}

function nodeHistory(overrides: Partial<NodeMetricsHistory> = {}): NodeMetricsHistory {
    return {
        gpuUtilization: [],
        gpuVramUsage: [],
        gpuVramUsedBytes: [],
        // The frame clock. The bridge always supplies CPU utilization as a
        // number, so every history the store holds carries a cpuUtilization
        // point per accepted frame; a fixture with memory points and no clock
        // describes a shape the store never produces. The default is one
        // accepted frame at ts 1_000; tests about staleness override it.
        cpuUtilization: [{ timestamp: 1_000, value: 0 }],
        memoryUsage: [],
        memoryUsedBytes: [],
        memoryAvailableBytes: [],
        ...overrides
    }
}

// Fixtures follow the measured producer vocabulary pinned in
// node-hardware-snapshots.test.ts: the unified host pool carries the wired
// Metal limit (57344 MiB = 60129542144) as its GPU budget, and the Apple
// producer mirrors that budget into the unified GPU's published vram figure.
describe('buildRoutingMemoryMeters', () => {
    const appleTopology = systemTopology({
        gpus: [{ id: 'gpu-0', name: 'Apple M2 Max', vramTotal: 60129542144, poolId: 'host' }],
        ram: 68719476736,
        pools: [
            {
                id: 'host',
                kind: 'unified',
                totalBytes: 68719476736,
                usedBytes: 46552981504,
                availableBytes: undefined,
                gpuBudgetBytes: 60129542144
            }
        ]
    })

    // The Apple-silicon shape with the pool's headroom published as a decoy:
    // the producer fills `available_bytes` per pool but nothing may fall back to
    // it, and the gap to the series' 12 GiB lets a test prove which source a
    // figure came from — the refusal test below proves the pool's copy never is.
    const appleTopologyWithHeadroom = systemTopology({
        gpus: [{ id: 'gpu-0', name: 'Apple M2 Max', vramTotal: 60129542144, poolId: 'host' }],
        ram: 68719476736,
        pools: [
            {
                id: 'host',
                kind: 'unified',
                totalBytes: 68719476736,
                usedBytes: 46552981504,
                availableBytes: 23622320128,
                gpuBudgetBytes: 60129542144
            }
        ]
    })

    // A device-pooled host: one discrete adapter with its own pool, plus the
    // host pool. The rules that used to be exercised on a unified GPU's
    // meter — measured zero, empty series, stale series, recovery, over-
    // ceiling — live on the meters that still exist, so these fixtures drive
    // them there.
    const deviceHostTopology = systemTopology({
        gpus: [
            {
                id: 'gpu-0',
                name: 'Discrete GPU',
                vramTotal: 25757220864,
                poolId: 'device:0'
            }
        ],
        ram: 34359738368,
        pools: [
            {
                id: 'device:0',
                kind: 'device',
                totalBytes: 25757220864,
                usedBytes: 8589934592,
                availableBytes: undefined,
                gpuBudgetBytes: 0
            },
            {
                id: 'host',
                kind: 'host',
                totalBytes: 34359738368,
                usedBytes: 17179869184,
                availableBytes: undefined,
                gpuBudgetBytes: 0
            }
        ]
    })

    it('builds a GPU meter for a unified adapter, ceilinged by the published budget', () => {
        // The reversal of the earlier no-meter rule (spec
        // 2026-12-13-two-memory-rings-design.md): the adapter's figure is not
        // GPU occupancy, but it is what the GPU holds against the pool, and
        // the ring built from it measures exactly that. The ceiling is the
        // budget the producer published — the 56 GiB wired limit, mirrored
        // into `gpuBudgetBytes` — not the pool total: the budget is the cap
        // the `GPU limit` line beside the host row already prints.
        //
        // Asserted against BOTH builders because both feed surfaces that look
        // meters up by `gpuId`: the routing builder feeds the rings and the
        // legend, the hardware builder the expanded panel.
        const store = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 48758800384 }] }],
            memoryUsedBytes: [{ timestamp: 1_000, value: 46552981504 }]
        })

        for (const meters of [
            buildRoutingMemoryMeters(appleTopology, store),
            buildHardwareMemoryMeters(appleTopology, store)
        ]) {
            expect(meters.map(meter => meter.id)).toEqual(['gpu-0:memory', 'host'])
            expect(meters.find(meter => meter.gpuId === 'gpu-0')).toMatchObject({
                label: 'GPU',
                unified: true,
                gpuId: 'gpu-0',
                // The published budget, not the 64 GiB pool total.
                ceilingBytes: 60129542144,
                usedBytes: 48758800384
            })
        }
    })

    it('ceils a Linux unified adapter by the pool total when no GPU cap is published', () => {
        // The Linux unified shape: the producer publishes no `vram_bytes` for
        // the adapter (gpu.vramTotal 0) and no GPU budget, so the adapter's
        // own ceiling gate does not apply — the pool's total is the only
        // published capacity and the ceiling. On this platform the figure is
        // the host's used figure (nvpair-node-info main.go: one figure, one
        // provenance), and it meters like any other current figure.
        const linuxUnified = systemTopology({
            gpus: [{ id: 'gpu-0', name: 'NVIDIA GB10', vramTotal: 0, poolId: 'host' }],
            ram: 68719476736,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 68719476736,
                    usedBytes: 36507222016,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const store = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 36507222016 }] }]
        })

        // The full literal, not a trio of member checks: a GPU meter carries
        // no headroom and no budget line, so every member the builder returns
        // member fails this assertion instead of slipping past member-by-
        // member checks.
        expect(
            buildRoutingMemoryMeters(linuxUnified, store).find(meter => meter.gpuId === 'gpu-0')
        ).toEqual({
            id: 'gpu-0:memory',
            label: 'GPU',
            usedBytes: 36507222016,
            ceilingBytes: 68719476736,
            unified: true,
            gpuId: 'gpu-0'
        })
    })

    it('takes the unified ceiling from the pool when the adapter figure disagrees', () => {
        // The decoy that breaks the mirror: every other unified fixture
        // mirrors the adapter's `vramTotal` onto the pool's published budget,
        // so a builder reading either figure passes. Here the adapter carries
        // a stale 8 GiB figure beside the pool's published 56 GiB budget, and
        // the ceiling must come from the pool — the published kind decides
        // the source, never a byte figure that happens to agree. The label
        // follows the kind too: 'GPU', not 'VRAM'.
        const skewed = systemTopology({
            gpus: [{ id: 'gpu-0', name: 'Apple M2 Max', vramTotal: 8589934592, poolId: 'host' }],
            ram: 68719476736,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 68719476736,
                    usedBytes: 46552981504,
                    availableBytes: undefined,
                    gpuBudgetBytes: 60129542144
                }
            ]
        })
        const store = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 48758800384 }] }]
        })

        expect(
            buildRoutingMemoryMeters(skewed, store).find(meter => meter.gpuId === 'gpu-0')
        ).toEqual({
            id: 'gpu-0:memory',
            label: 'GPU',
            usedBytes: 48758800384,
            ceilingBytes: 60129542144,
            unified: true,
            gpuId: 'gpu-0'
        })
    })

    it('builds no GPU meter for a unified adapter whose pool publishes no ceiling at all', () => {
        // Both published figures zero — no GPU budget and no pool total: the
        // ceiling rule ends in absence. The figure is measured and current,
        // so the missing ceiling is the only reason the meter is absent; a
        // meter here would ceiling at 0 and print a `0 GB` denominator the
        // node never published.
        const noCeiling = systemTopology({
            gpus: [{ id: 'gpu-0', name: 'Unified GPU', vramTotal: 0, poolId: 'host' }],
            ram: 0,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 0,
                    usedBytes: 36507222016,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const store = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 36507222016 }] }],
            memoryUsedBytes: [{ timestamp: 1_000, value: 36507222016 }]
        })

        const meters = buildRoutingMemoryMeters(noCeiling, store)

        expect(meters.find(meter => meter.gpuId === 'gpu-0')).toBeUndefined()
        // The host meter is absent for its own reason — no published ceiling
        // anywhere — not because the GPU meter took its slot: no meter here
        // prints a zero ceiling.
        expect(meters).toEqual([])
    })

    it('gives two unified adapters on one pool two GPU meters and one host meter', () => {
        // Skew shape, not hardware this design expects: a unified-memory host
        // has exactly one GPU drawing on system memory, and a second adapter
        // in such a machine is discrete with its own VRAM. A payload claiming
        // two unified adapters still produces an honest picture — one meter
        // per figure: each adapter meters against the pool's one published
        // budget, and the pool itself meters exactly once.
        const twoGpus = systemTopology({
            gpus: [
                { id: 'gpu-0', name: 'Unified A', vramTotal: 60129542144, poolId: 'host' },
                { id: 'gpu-1', name: 'Unified B', vramTotal: 60129542144, poolId: 'host' }
            ],
            ram: 68719476736,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 68719476736,
                    usedBytes: 46552981504,
                    // The pool's published headroom, published here as a
                    // decoy: the desktop prints no capacity figure, so no
                    // meter may grow a member from it — the full-literal
                    // assertions below are what hold that.
                    availableBytes: 23622320128,
                    gpuBudgetBytes: 60129542144
                }
            ]
        })
        // Both ledgers measured and current, and the pool publishing its
        // headroom in the topology and the series: neither reaches a meter.
        const bothMeasured = nodeHistory({
            gpuVramUsedBytes: [
                { id: 'gpu-0', data: [{ timestamp: 1_000, value: 30064771072 }] },
                { id: 'gpu-1', data: [{ timestamp: 1_000, value: 30064771072 }] }
            ],
            memoryAvailableBytes: [{ timestamp: 1_000, value: 12884901888 }]
        })

        const meters = buildRoutingMemoryMeters(twoGpus, bothMeasured)

        expect(meters.filter(meter => meter.gpuId).map(meter => meter.gpuId)).toEqual([
            'gpu-0',
            'gpu-1'
        ])
        expect(meters.filter(meter => meter.id === 'host')).toHaveLength(1)
        // Both GPU meters ceiling at the pool's one published budget: same
        // pool, same cap, nothing nested inside anything else.
        expect(meters.filter(meter => meter.gpuId).map(meter => meter.ceilingBytes)).toEqual([
            60129542144, 60129542144
        ])
        // Neither the pool's published headroom nor its per-frame series
        // reaches any meter: the exact-shape pins own that.
        expect(meters.find(meter => meter.id === 'host')).toEqual({
            id: 'host',
            label: 'Memory',
            usedBytes: 46552981504,
            ceilingBytes: 68719476736,
            unified: true
        })
    })

    it('keeps the VRAM meter for a discrete adapter on a mixed host', () => {
        // The mixed host: one unified adapter drawing on the host pool, one
        // discrete adapter with its own VRAM. The unified adapter meters
        // against the pool's published budget as a GPU meter and the discrete
        // adapter keeps its own VRAM meter. The host pool is still measured
        // exactly once by the host meter: nothing here measures it twice.
        const mixed = systemTopology({
            gpus: [
                { id: 'gpu-0', name: 'Unified A', vramTotal: 60129542144, poolId: 'host' },
                { id: 'gpu-1', name: 'Discrete GPU', vramTotal: 25757220864, poolId: 'device:0' }
            ],
            ram: 68719476736,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 68719476736,
                    usedBytes: 46552981504,
                    availableBytes: undefined,
                    gpuBudgetBytes: 60129542144
                },
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 25757220864,
                    usedBytes: 8589934592,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        // Both ledgers measured and current: both adapters meter.
        const store = nodeHistory({
            gpuVramUsedBytes: [
                { id: 'gpu-0', data: [{ timestamp: 1_000, value: 48758800384 }] },
                { id: 'gpu-1', data: [{ timestamp: 1_000, value: 8589934592 }] }
            ],
            memoryUsedBytes: [{ timestamp: 1_000, value: 46552981504 }]
        })

        const meters = buildRoutingMemoryMeters(mixed, store)

        // The discrete adapter's meter keeps the VRAM label and its own
        // ceiling; the unified adapter's meter carries the GPU label against
        // the pool's published budget; the pool's host meter appears exactly
        // once.
        expect(meters.map(meter => meter.id)).toEqual(['gpu-0:memory', 'gpu-1:memory', 'host'])
        expect(meters.find(meter => meter.id === 'gpu-0:memory')?.label).toBe('GPU')
        expect(meters.find(meter => meter.id === 'gpu-1:memory')?.label).toBe('VRAM')
        expect(meters.filter(meter => meter.id === 'host')).toHaveLength(1)
    })

    it('renders a measured zero as 0 B rather than dropping the meter', () => {
        // The distinction the numerator rule turns on: a series present with
        // a latest value of 0 is a real reading — an idle adapter — and stays
        // a measurement. Only a missing or empty series is absence. The
        // fixture is a device adapter: a unified-pool adapter builds no meter
        // at all, so the rule is exercised where meters still exist.
        const idle = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 0 }] }]
        })

        const meters = buildRoutingMemoryMeters(deviceHostTopology, idle)

        expect(meters.find(meter => meter.id === 'gpu-0:memory')?.usedBytes).toBe(0)
    })

    it('omits a GPU meter whose byte series is empty', () => {
        // A definition reset can prune the byte series while the topology
        // entry remains: an empty series is absence, not a committed zero,
        // and the row must print "no data reported" instead of `0 B / 56 GB`.
        const pruned = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [] }]
        })

        const meters = buildRoutingMemoryMeters(deviceHostTopology, pruned)

        expect(meters.map(meter => meter.id)).toEqual(['host'])
    })

    it('labels a discrete adapter VRAM and keeps its own ceiling', () => {
        const discrete = systemTopology({
            gpus: [
                {
                    id: 'gpu-0',
                    name: 'Discrete GPU',
                    vramTotal: 25757220864,
                    poolId: 'device:0'
                }
            ],
            ram: 34359738368,
            pools: [
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 25757220864,
                    usedBytes: 8589934592,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'host',
                    kind: 'host',
                    totalBytes: 34359738368,
                    usedBytes: 17179869184,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        // The GPU meter needs a measured series to exist at all; this test is
        // about the label and the ceiling the adapter keeps for itself.
        const store = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 8589934592 }] }]
        })

        expect(buildRoutingMemoryMeters(discrete, store)).toEqual([
            {
                id: 'gpu-0:memory',
                label: 'VRAM',
                usedBytes: 8589934592,
                ceilingBytes: 25757220864,
                unified: false,
                gpuId: 'gpu-0'
            },
            {
                id: 'host',
                label: 'Memory',
                usedBytes: 17179869184,
                ceilingBytes: 34359738368,
                unified: false
            }
        ])
    })

    it('draws no GPU meter on a host-only node', () => {
        const hostOnly = systemTopology({
            ram: 16384,
            pools: [
                {
                    id: 'host',
                    kind: 'host',
                    totalBytes: 16384,
                    usedBytes: 4096,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })

        const meters = buildRoutingMemoryMeters(hostOnly, undefined)

        expect(meters).toHaveLength(1)
        expect(meters[0].id).toBe('host')
    })

    it('omits the host meter when host RAM is unknown', () => {
        // A device-only host publishes no host capacity at all: with no pool
        // total and no top-level RAM figure the meter is absent, never a
        // printed `0 GB`. The GPU meter still renders — its own ceiling is
        // published and its bytes are measured.
        const unknownRam = systemTopology({
            gpus: [
                {
                    id: 'gpu-0',
                    name: 'Discrete GPU',
                    vramTotal: 25757220864,
                    poolId: 'device:0'
                }
            ],
            ram: 0,
            pools: [
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 0,
                    usedBytes: 0,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const store = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 4294967296 }] }]
        })

        const meters = buildRoutingMemoryMeters(unknownRam, store)

        expect(meters.some(meter => meter.id === 'host')).toBe(false)
        expect(meters.map(meter => meter.id)).toEqual(['gpu-0:memory'])
    })

    it('omits a GPU meter when no frame has measured anything', () => {
        // No store: no byte series, no measurement — so no GPU meter, on any
        // pool kind. The Linux Grace-Blackwell shape would ceiling at the
        // pool's published total once a frame carries the figure (the adapter
        // publishes no `vram_bytes` of its own, and the pool total is the
        // published capacity); until then the host meter alone renders — the
        // pool's total is published.
        const linuxUnified = systemTopology({
            gpus: [{ id: 'gpu-0', name: 'NVIDIA GB10', vramTotal: 0, poolId: 'host' }],
            ram: 137438953472,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 137438953472,
                    usedBytes: 36507222016,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })

        const meters = buildRoutingMemoryMeters(linuxUnified, undefined)

        expect(meters.some(meter => meter.gpuId === 'gpu-0')).toBe(false)
        expect(meters).toEqual([
            {
                id: 'host',
                label: 'Memory',
                usedBytes: 36507222016,
                ceilingBytes: 137438953472,
                unified: true
            }
        ])
    })

    it('omits a GPU meter for an adapter publishing no ceiling, even with a current byte series', () => {
        // The macOS shape the producer's spec names — "macOS VRAM used
        // without a total" (spec.md §4): an Intel/AMD adapter that resolves
        // no `VRAM,totalMB` and no dedicated used counter claims no pool at
        // all (§7.2), while its `Alloc system memory` fallback still fills
        // the used figure (ioreg_parse.go) — a used figure with no total to
        // divide it by. Windows produces the same wire shape: zero
        // `DedicatedVideoMemory` leaves an adapter unclassified and claiming
        // no pool (§7.2) while PDH still samples its dedicated usage. The
        // series is measured and current, so the unpublished ceiling is the
        // only reason the meter is absent: a meter here would ceiling at 0,
        // print a `0 GB` denominator the node never published, and draw a
        // ring clamped to a full arc. The host meter beside it is unaffected.
        const noCeilingAdapter = systemTopology({
            gpus: [{ id: 'gpu-0', name: 'Intel/AMD Adapter', vramTotal: 0, poolId: '' }],
            ram: 17179869184,
            pools: [
                {
                    id: 'host',
                    kind: 'host',
                    totalBytes: 17179869184,
                    usedBytes: 8589934592,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const store = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 53071929344 }] }]
        })

        const meters = buildRoutingMemoryMeters(noCeilingAdapter, store)

        expect(meters.find(meter => meter.gpuId === 'gpu-0')).toBeUndefined()
        expect(meters.map(meter => meter.id)).toEqual(['host'])
    })

    it('reports an over-ceiling numerator without clamping bytes', () => {
        // Measured on a real M2 Max, where the GPU commitment exceeded the
        // published Metal budget — legal, because the budget is a purging
        // threshold, not a cap. The no-clamp rule lives on in every meter,
        // unified or discrete: the numerator stays the true figure and only
        // renderers clamp. A device adapter measuring above its published
        // ceiling carries the true figure the same way.
        const overCeiling = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 26843545600 }] }]
        })

        const meters = buildRoutingMemoryMeters(deviceHostTopology, overCeiling)
        const gpuMeter = meters.find(meter => meter.id === 'gpu-0:memory')

        expect(gpuMeter?.usedBytes).toBe(26843545600)
        expect(gpuMeter?.ceilingBytes).toBe(25757220864)
    })

    it('keeps meters in published pool order with the host meter last', () => {
        // The builder emits in pool order: the desktop never re-sorts what
        // the producer published, so pools listed device:1-first keep meters
        // in that order even though the GPUs arrive in the opposite one. No
        // surface renders this sequence — rows look meters up by `gpuId` or
        // `'host'` — so the order is a faithful projection, not a layout
        // promise.
        const reordered = systemTopology({
            gpus: [
                { id: 'gpu-0', name: 'GPU 0', vramTotal: 8192, poolId: 'device:0' },
                { id: 'gpu-1', name: 'GPU 1', vramTotal: 16384, poolId: 'device:1' }
            ],
            ram: 32768,
            pools: [
                {
                    id: 'device:1',
                    kind: 'device',
                    totalBytes: 16384,
                    usedBytes: 0,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 8192,
                    usedBytes: 0,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'host',
                    kind: 'host',
                    totalBytes: 32768,
                    usedBytes: 0,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        // Meters exist only where bytes are measured; the ordering assertion
        // is the point of this test.
        const store = nodeHistory({
            gpuVramUsedBytes: [
                { id: 'gpu-0', data: [{ timestamp: 1_000, value: 1024 }] },
                { id: 'gpu-1', data: [{ timestamp: 1_000, value: 2048 }] }
            ]
        })

        expect(buildRoutingMemoryMeters(reordered, store).map(meter => meter.id)).toEqual([
            'gpu-1:memory',
            'gpu-0:memory',
            'host'
        ])
    })

    it('reads unified from the published kind, never from a budget figure', () => {
        // The skew shape the bridge already keeps visible: an unrecognized
        // pool kind carrying a `gpuBudgetBytes`. The kind decides the label,
        // the marker, and — since only a published `unified` kind stops
        // building a GPU meter — whether a GPU meter exists at all. A budget
        // figure on another kind must not infer a shared pool; it still
        // travels to the host meter as the pool's published budget.
        const unknownKind = systemTopology({
            gpus: [
                {
                    id: 'gpu-0',
                    name: 'Future GPU',
                    vramTotal: 60129542144,
                    poolId: 'host'
                }
            ],
            ram: 68719476736,
            pools: [
                {
                    id: 'host',
                    kind: 'unknown',
                    totalBytes: 68719476736,
                    usedBytes: 46552981504,
                    availableBytes: undefined,
                    gpuBudgetBytes: 60129542144
                }
            ]
        })
        // The GPU meter needs a measured series to exist; the kind decision is
        // the point of this test.
        const store = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 4294967296 }] }]
        })

        expect(buildRoutingMemoryMeters(unknownKind, store)).toEqual([
            {
                id: 'gpu-0:memory',
                label: 'VRAM',
                usedBytes: 4294967296,
                ceilingBytes: 60129542144,
                unified: false,
                gpuId: 'gpu-0'
            },
            {
                id: 'host',
                label: 'Memory',
                usedBytes: 46552981504,
                ceilingBytes: 68719476736,
                unified: false
            }
        ])
    })

    it('emits one meter for a GPU whose pool id names a published pool with an empty id', () => {
        // Malformed shape the terminal interface could send next: a pool whose
        // id is empty plus a GPU whose pool_id is empty. Both emission loops
        // match '' === '', so the second loop must skip any GPU whose pool id
        // names a published pool — emptiness included — or the meter emits
        // twice. No current producer emits an empty id.
        const emptyIds = systemTopology({
            gpus: [{ id: 'gpu-0', name: 'GPU', vramTotal: 8589934592, poolId: '' }],
            ram: 16384,
            pools: [
                {
                    id: '',
                    kind: 'device',
                    totalBytes: 8589934592,
                    usedBytes: 0,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const store = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 1073741824 }] }]
        })

        const meters = buildRoutingMemoryMeters(emptyIds, store)

        expect(meters.filter(meter => meter.gpuId === 'gpu-0')).toHaveLength(1)
    })

    it('treats every memory figure as absent when the frame clock never advances', () => {
        // The rule's dependency made explicit: absence here comes from the
        // clock, not from the series. Byte points stamped at 1_000 are the
        // store's newest, and with no cpuUtilization point there is no
        // latest frame to be current against — so every figure reads as
        // absence rather than defaulting to visible. If the clock were
        // silently dropped from the builder, this test is what fails.
        const noClock = nodeHistory({
            cpuUtilization: [],
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 4294967296 }] }],
            memoryUsedBytes: [{ timestamp: 1_000, value: 50440315827 }]
        })

        const meters = buildRoutingMemoryMeters(appleTopology, noClock)

        expect(meters).toEqual([])
    })

    it('treats a stale GPU byte series as absence, not as a frozen true figure', () => {
        // The store never ages a series that stopped receiving figures, so a
        // counter that broke upstream would otherwise keep its last reading as
        // "current" forever — 4 GB standing in for a pool that grew to 20 GB
        // while the utilisation ring shows the GPU busy. The newest frame did
        // not report this adapter, so the meter is absent: the row prints "no
        // data reported" until a frame carries it again.
        const stale = nodeHistory({
            cpuUtilization: [{ timestamp: 3_000, value: 0 }],
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 4294967296 }] }]
        })

        const meters = buildRoutingMemoryMeters(deviceHostTopology, stale)

        expect(meters.some(meter => meter.gpuId === 'gpu-0')).toBe(false)
    })

    it('restores a GPU meter on the next frame that carries its figure', () => {
        // Dropout then return: the frame that reports usage again stamps it
        // with the clock, and the meter is back on that frame — the absence
        // was the rule, not a one-way ratchet.
        const recovered = nodeHistory({
            cpuUtilization: [{ timestamp: 3_000, value: 0 }],
            gpuVramUsedBytes: [
                {
                    id: 'gpu-0',
                    data: [
                        { timestamp: 1_000, value: 4294967296 },
                        { timestamp: 3_000, value: 6442450944 }
                    ]
                }
            ]
        })

        const meters = buildRoutingMemoryMeters(deviceHostTopology, recovered)

        expect(meters.find(meter => meter.id === 'gpu-0:memory')?.usedBytes).toBe(6442450944)
    })

    it('treats a stale host sample as absence without falling back to the pool figure', () => {
        // The published pool figure stands in only while the host series holds
        // no point at all. Once the node has sampled the pool, a series whose
        // newest point predates the latest frame means the latest frame went
        // silent — and the topology's pool figure is the last structural push,
        // not a current figure. Painting it as today's usage is the stale
        // figure this task removes.
        const stale = nodeHistory({
            cpuUtilization: [{ timestamp: 3_000, value: 0 }],
            memoryUsedBytes: [{ timestamp: 1_000, value: 50440315827 }]
        })

        const meters = buildRoutingMemoryMeters(appleTopology, stale)

        expect(meters.some(meter => meter.id === 'host')).toBe(false)
    })

    it('prefers the newest host frame over the published pool figure once sampled', () => {
        // Both sources exist: the store's newest point and the pool's pushed
        // figure disagree. The measured current figure wins — the pool figure
        // is the last structural push's carry-along, never newer than a frame
        // the store just accepted.
        const sampled = nodeHistory({
            memoryUsedBytes: [{ timestamp: 1_000, value: 4294967296 }]
        })

        const meters = buildRoutingMemoryMeters(appleTopology, sampled)

        expect(meters.find(meter => meter.id === 'host')?.usedBytes).toBe(4294967296)
    })

    it('restores the host meter on the next frame after a usage-only dropout', () => {
        // Frames 1000 and 3000: frame 3000 carries CPU utilization (the clock
        // advances) but no memory figure — the producer's `used_bytes` is
        // omitempty, so this frame simply carries no memory number. Frame 4000
        // carries it again: the meter reappears with the true figure.
        const dropoutThenReturn = nodeHistory({
            cpuUtilization: [
                { timestamp: 1_000, value: 0 },
                { timestamp: 3_000, value: 0 },
                { timestamp: 4_000, value: 0 }
            ],
            memoryUsedBytes: [
                { timestamp: 1_000, value: 4294967296 },
                { timestamp: 4_000, value: 8589934592 }
            ]
        })

        const meters = buildRoutingMemoryMeters(appleTopology, dropoutThenReturn)

        expect(meters.find(meter => meter.id === 'host')?.usedBytes).toBe(8589934592)
    })

    it('carries no capacity figure on the host meter even when the pool publishes two', () => {
        // The host meter's full literal — the shape the row prints, and the
        // only place the whole member list is pinned at this level. The pool
        // publishes a GPU budget, its series publishes headroom, and neither
        // reaches the meter: the desktop shows each pool's `used / ceiling`
        // and no derived capacity, because a capacity figure beside a row
        // measured against a different bound reads as a sum. Grow a member
        // back onto the meter — `availableBytes`, `gpuLimitBytes`, any other
        // — and this assertion fails rather than a reviewer noticing.
        const store = nodeHistory({
            memoryUsedBytes: [{ timestamp: 1_000, value: 46552981504 }],
            memoryAvailableBytes: [{ timestamp: 1_000, value: 12884901888 }]
        })

        const hostMeter = buildRoutingMemoryMeters(appleTopologyWithHeadroom, store).find(
            meter => meter.id === 'host'
        )

        expect(hostMeter).toEqual({
            id: 'host',
            label: 'Memory',
            usedBytes: 46552981504,
            // The pool's own total, not the 56 GiB GPU budget it also
            // publishes: the system row measures the pool.
            ceilingBytes: 68719476736,
            unified: true
        })
    })
})

describe('buildHardwareMemoryMeters', () => {
    it('meters every GPU with a published ceiling while the routing view meters only inference-ready GPUs', () => {
        // The mixed-readiness shape: gpu-1 is inference-ready, gpu-0 is not,
        // and both publish ceilings and byte series. The expanded panel lists
        // every detected GPU, so its meters must cover both — readiness says
        // the router will not route to a GPU, nothing about whether the node
        // reports its memory. The radial rings and the collapsed card's legend
        // mirror the backend's routing decision, so they cover gpu-1 only.
        const mixed = systemTopology({
            gpus: [
                { id: 'gpu-0', name: 'iGPU', vramTotal: 8589934592, poolId: 'device:0' },
                { id: 'gpu-1', name: 'Discrete GPU', vramTotal: 25757220864, poolId: 'device:1' }
            ],
            ram: 34359738368,
            inferenceHardwareIds: ['gpu-1'],
            pools: [
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 8589934592,
                    usedBytes: 1073741824,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'device:1',
                    kind: 'device',
                    totalBytes: 25757220864,
                    usedBytes: 8589934592,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'host',
                    kind: 'host',
                    totalBytes: 34359738368,
                    usedBytes: 17179869184,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const store = nodeHistory({
            gpuVramUsedBytes: [
                { id: 'gpu-0', data: [{ timestamp: 1_000, value: 1073741824 }] },
                { id: 'gpu-1', data: [{ timestamp: 1_000, value: 8589934592 }] }
            ]
        })

        expect(
            buildRoutingMemoryMeters(mixed, store)
                .filter(meter => meter.gpuId)
                .map(meter => meter.gpuId)
        ).toEqual(['gpu-1'])

        const hardware = buildHardwareMemoryMeters(mixed, store)
        expect(hardware.filter(meter => meter.gpuId).map(meter => meter.gpuId)).toEqual([
            'gpu-0',
            'gpu-1'
        ])
        // True bytes on both, not zeros: the panel prints what was measured.
        expect(hardware.find(meter => meter.gpuId === 'gpu-0')?.usedBytes).toBe(1073741824)
        expect(hardware.find(meter => meter.gpuId === 'gpu-1')?.usedBytes).toBe(8589934592)
    })
})

describe('buildRadialChartMetrics host memory ring', () => {
    const appleTopology = systemTopology({
        gpus: [{ id: 'gpu-0', name: 'Apple M2 Max', vramTotal: 60129542144, poolId: 'host' }],
        ram: 68719476736,
        pools: [
            {
                id: 'host',
                kind: 'unified',
                totalBytes: 68719476736,
                usedBytes: 46552981504,
                availableBytes: undefined,
                gpuBudgetBytes: 60129542144
            }
        ]
    })

    it('adds one host ring on a GPU node and no second ring on a host-only node', () => {
        const store = nodeHistory({
            gpuUtilization: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 42 }] }],
            gpuVramUsage: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 81.1 }] }],
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 48758800384 }] }],
            cpuUtilization: [{ timestamp: 1_000, value: 10 }],
            memoryUsage: [{ timestamp: 1_000, value: 99.9 }],
            memoryUsedBytes: [{ timestamp: 1_000, value: 46552981504 }]
        })

        const gpuRings = buildRadialChartMetrics(appleTopology, store, true)
        // The utilization ring, the unified adapter's GPU ring, and the host
        // ring: a ring exists exactly where its meter does, and the GPU ring
        // ceilings at the pool's published budget. Asserted at the ring layer:
        // if a meter were merely hidden downstream, its ring would still be
        // here.
        expect(gpuRings).toHaveLength(3)
        expect(gpuRings[1].color).toBe(getVramColor(0))
        expect(gpuRings[1].value).toBe((48758800384 / 60129542144) * 100)
        expect(gpuRings[2].color).toBe(CHART_COLORS.MEMORY)
        expect(gpuRings[2].value).toBe((46552981504 / 68719476736) * 100)

        // Over the ceiling: the ring clamps at 100 while the meter keeps the
        // true bytes.
        const overStore = nodeHistory({
            ...store,
            memoryUsedBytes: [{ timestamp: 1_000, value: 70000000000 }]
        })
        expect(
            buildRadialChartMetrics(appleTopology, overStore, true).find(
                ring => ring.color === CHART_COLORS.MEMORY
            )?.value
        ).toBe(100)
        expect(
            buildRoutingMemoryMeters(appleTopology, overStore).find(meter => meter.id === 'host')
                ?.usedBytes
        ).toBe(70000000000)

        // A GPU-less node keeps exactly two rings: the existing MEMORY ring IS
        // the host ring, recomputed from pool bytes. Appending a byte ring
        // here would draw the same quantity twice.
        const hostOnly = systemTopology({
            ram: 16384,
            pools: [
                {
                    id: 'host',
                    kind: 'host',
                    totalBytes: 16384,
                    usedBytes: 4096,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const hostOnlyRings = buildRadialChartMetrics(
            hostOnly,
            nodeHistory({
                cpuUtilization: [{ timestamp: 1_000, value: 5 }],
                memoryUsage: [{ timestamp: 1_000, value: 33 }],
                memoryUsedBytes: [{ timestamp: 1_000, value: 4096 }]
            }),
            false
        )
        expect(hostOnlyRings).toHaveLength(2)
        expect(hostOnlyRings[1].color).toBe(CHART_COLORS.MEMORY)
        expect(hostOnlyRings[1].value).toBe((4096 / 16384) * 100)

        // With no published host ceiling the memory ring falls back to the
        // percent series.
        const noCeiling = buildRadialChartMetrics(
            systemTopology({
                ram: 0,
                pools: [
                    {
                        id: 'host',
                        kind: 'host',
                        totalBytes: 0,
                        usedBytes: 0,
                        availableBytes: undefined,
                        gpuBudgetBytes: 0
                    }
                ]
            }),
            nodeHistory({ memoryUsage: [{ timestamp: 1_000, value: 33 }] }),
            false
        )
        expect(noCeiling).toHaveLength(2)
        expect(noCeiling[1].value).toBe(33)
    })

    it('omits the rings of a GPU the readiness list does not name, though its figures are current', () => {
        // The mixed-readiness shape at the ring layer — the only shape where the
        // builder's own per-GPU readiness filter is load-bearing. gpu-1 *is*
        // inference-ready, so the `!hasGpu` fallback never runs, and the meter
        // builder's gate is deliberately wider because the panel lists every
        // detected GPU. Delete the builder's filter and this node draws a
        // utilization arc and a memory ring for a GPU the router refuses. Both
        // adapters publish a ceiling and current bytes, so nothing but readiness
        // can explain their absence here.
        const mixedReadiness = systemTopology({
            gpus: [
                { id: 'gpu-0', name: 'iGPU', vramTotal: 8589934592, poolId: 'device:0' },
                { id: 'gpu-1', name: 'Discrete GPU', vramTotal: 25757220864, poolId: 'device:1' }
            ],
            ram: 34359738368,
            inferenceHardwareIds: ['gpu-1'],
            pools: [
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 8589934592,
                    usedBytes: 1073741824,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'device:1',
                    kind: 'device',
                    totalBytes: 25757220864,
                    usedBytes: 8589934592,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'host',
                    kind: 'host',
                    totalBytes: 34359738368,
                    usedBytes: 17179869184,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const store = nodeHistory({
            gpuUtilization: [
                { id: 'gpu-0', data: [{ timestamp: 1_000, value: 30 }] },
                { id: 'gpu-1', data: [{ timestamp: 1_000, value: 60 }] }
            ],
            gpuVramUsedBytes: [
                { id: 'gpu-0', data: [{ timestamp: 1_000, value: 1073741824 }] },
                { id: 'gpu-1', data: [{ timestamp: 1_000, value: 8589934592 }] }
            ]
        })

        // `hasGpu` is left to its default so the case runs the real path: the
        // node has an inference-ready GPU, it simply is not gpu-0.
        const rings = buildRadialChartMetrics(mixedReadiness, store)

        expect(rings.some(ring => ring.id === 'gpu-0')).toBe(false)
        expect(rings.some(ring => ring.id === 'gpu-0:memory')).toBe(false)
        // The ready adapter keeps both of its own rings: without these the case
        // would pass if the whole GPU loop were skipped, which is the same
        // nothing-rendered tautology the card's cases had to rule out.
        expect(rings.some(ring => ring.id === 'gpu-1')).toBe(true)
        expect(rings.some(ring => ring.id === 'gpu-1:memory')).toBe(true)
    })

    it('omits the VRAM ring for a GPU whose byte series holds no points', () => {
        // A published ceiling with no sampled usage: the node never measured
        // this GPU's memory, so the VRAM ring must not draw — a 0 % arc would
        // claim an empty pool. The lookup is by id, the way the meters do it.
        const topology = systemTopology({
            gpus: [
                { id: 'gpu-0', name: 'Discrete GPU', vramTotal: 25757220864, poolId: 'device:0' }
            ],
            ram: 34359738368,
            pools: [
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 25757220864,
                    usedBytes: 8589934592,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'host',
                    kind: 'host',
                    totalBytes: 34359738368,
                    usedBytes: 17179869184,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const unmeasured = nodeHistory({
            gpuUtilization: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 42 }] }],
            gpuVramUsage: [{ id: 'gpu-0', data: [] }],
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [] }]
        })

        const rings = buildRadialChartMetrics(topology, unmeasured)

        // The utilization ring and the host ring still draw; the VRAM ring
        // does not.
        expect(rings.some(ring => ring.color === getGpuColor(0))).toBe(true)
        expect(rings.some(ring => ring.color === getVramColor(0))).toBe(false)
        expect(rings.some(ring => ring.color === CHART_COLORS.MEMORY)).toBe(true)

        // No byte entry at all is the same absence.
        const noEntry = nodeHistory({
            gpuUtilization: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 42 }] }]
        })
        expect(
            buildRadialChartMetrics(topology, noEntry).some(ring => ring.color === getVramColor(0))
        ).toBe(false)
    })

    it('draws no MEMORY ring on a GPU node that publishes no host ceiling', () => {
        // The ring-presence premise the legend's host dot quotes: the host
        // ring exists only where the host meter does. ram 0 and a host pool
        // without a total leave the meter absent, so no MEMORY ring may be
        // drawn beside the GPU rings.
        const noHostCeiling = systemTopology({
            gpus: [
                { id: 'gpu-0', name: 'Discrete GPU', vramTotal: 25757220864, poolId: 'device:0' }
            ],
            ram: 0,
            pools: [
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 25757220864,
                    usedBytes: 8589934592,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'host',
                    kind: 'host',
                    totalBytes: 0,
                    usedBytes: 0,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const store = nodeHistory({
            gpuUtilization: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 42 }] }],
            gpuVramUsage: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 33 }] }],
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 8589934592 }] }]
        })

        const rings = buildRadialChartMetrics(noHostCeiling, store)

        expect(rings.some(ring => ring.color === CHART_COLORS.MEMORY)).toBe(false)
        // Utilization and VRAM rings only — the GPU measured both.
        expect(rings).toHaveLength(2)
    })

    it('draws no GPU ring when the pool publishes no capacity, though both series are current', () => {
        // The ring layer's own negation — the pin the review moved here: a
        // pool publishing no capacity builds no meter, and with it no GPU
        // ring, even though the node reports both a current byte figure and a
        // current percent figure. Both series are load-bearing: the mutant
        // this case kills is an `else` branch here falling back to
        // `gpuVramUsage[gpuIdx]` when the meter is absent, and a byte-only
        // fixture would leave that percent-driven ring alive. The arc is the
        // meter's bytes over the meter's ceiling, never a producer
        // percentage.
        const noCapacity = systemTopology({
            gpus: [{ id: 'gpu-0', name: 'Unified GPU', vramTotal: 0, poolId: 'host' }],
            ram: 0,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 0,
                    usedBytes: 36507222016,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const store = nodeHistory({
            gpuUtilization: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 42 }] }],
            gpuVramUsage: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 33 }] }],
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 36507222016 }] }]
        })

        const rings = buildRadialChartMetrics(noCapacity, store)

        expect(rings.some(ring => ring.color === getVramColor(0))).toBe(false)
        // The utilization ring only: no host meter (ram 0 and no pool total),
        // and no GPU memory ring — the node is still charted, though.
        expect(rings).toHaveLength(1)
        expect(rings[0].color).toBe(getGpuColor(0))
    })

    it('draws the fallback MEMORY ring only when the percent series holds a point', () => {
        // GPU-less node with no host ceiling: the percent-series fallback is
        // the ring's only source. An empty series is absence — the fallback
        // must not render it as a 0 % ring for a host whose usage was never
        // reported.
        const noCeiling = systemTopology({ ram: 0, pools: [] })

        const emptySeries = buildRadialChartMetrics(noCeiling, nodeHistory(), false)
        expect(emptySeries.some(ring => ring.color === CHART_COLORS.MEMORY)).toBe(false)
        expect(emptySeries).toHaveLength(1) // the CPU ring only
    })

    it('draws the VRAM ring from the routing meter, not the percent series', () => {
        // The ring and the row beside it must measure one pool one way: the
        // ring's fill is the meter's own bytes over its own ceiling. The
        // percent series disagrees here — a producer-computed percentage the
        // ring must ignore. Before this rule the ring read the percent series
        // and could show 33 % beside a row printing the bytes that are 33.3 %
        // of a different ceiling.
        const discrete = systemTopology({
            gpus: [
                { id: 'gpu-0', name: 'Discrete GPU', vramTotal: 25757220864, poolId: 'device:0' }
            ],
            ram: 34359738368,
            pools: [
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 25757220864,
                    usedBytes: 8589934592,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'host',
                    kind: 'host',
                    totalBytes: 34359738368,
                    usedBytes: 0,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const store = nodeHistory({
            gpuUtilization: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 42 }] }],
            gpuVramUsage: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 33 }] }],
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 8589934592 }] }]
        })

        const vramRing = buildRadialChartMetrics(discrete, store).find(
            ring => ring.color === getVramColor(0)
        )

        expect(vramRing?.value).toBe((8589934592 / 25757220864) * 100)
    })

    it('draws the VRAM ring for a Linux unified adapter against the pool total', () => {
        // The Linux Grace-Blackwell shape under the ceiling rule that
        // replaced the old no-ring one: main.go fills the adapter's usage
        // from system memory while gpu_linux.go leaves its capacity at zero,
        // and the pool's total is the published ceiling — so the ring draws
        // against the pool, where the old rule drew nothing. The ring still
        // exists exactly where its meter does: a pool publishing no capacity
        // at all builds no meter, and with it no ring. A percent-driven ring
        // is still not the source: the arc is the meter's bytes over its
        // meter's ceiling.
        const linuxUnified = systemTopology({
            gpus: [{ id: 'gpu-0', name: 'NVIDIA GB10', vramTotal: 0, poolId: 'host' }],
            ram: 137438953472,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 137438953472,
                    usedBytes: 36507222016,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const store = nodeHistory({
            gpuUtilization: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 90 }] }],
            gpuVramUsage: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 27 }] }],
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 36936712192 }] }]
        })

        const rings = buildRadialChartMetrics(linuxUnified, store)

        expect(rings.find(ring => ring.color === getVramColor(0))?.value).toBe(
            (36936712192 / 137438953472) * 100
        )
        // The utilization ring and the host ring still draw.
        expect(rings.some(ring => ring.color === getGpuColor(0))).toBe(true)
        expect(rings.some(ring => ring.color === CHART_COLORS.MEMORY)).toBe(true)
    })

    it('withdraws the VRAM ring when its byte series goes stale', () => {
        // Ring existence follows the meter, and the meter follows the frame
        // clock: the series' newest point predates the node's latest frame, so
        // the ring is absent rather than frozen at its last angle. The percent
        // series — which the ring no longer reads — is not in this history at
        // all, so no stale-source fallback can resurrect the arc.
        const discrete = systemTopology({
            gpus: [
                { id: 'gpu-0', name: 'Discrete GPU', vramTotal: 25757220864, poolId: 'device:0' }
            ],
            ram: 34359738368,
            pools: [
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 25757220864,
                    usedBytes: 8589934592,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'host',
                    kind: 'host',
                    totalBytes: 34359738368,
                    usedBytes: 0,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const stale = nodeHistory({
            cpuUtilization: [{ timestamp: 3_000, value: 0 }],
            gpuUtilization: [{ id: 'gpu-0', data: [{ timestamp: 3_000, value: 90 }] }],
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 8589934592 }] }]
        })

        const rings = buildRadialChartMetrics(discrete, stale)

        expect(rings.some(ring => ring.color === getVramColor(0))).toBe(false)
        expect(rings.some(ring => ring.color === getGpuColor(0))).toBe(true)
    })

    it('holds the host ring and its row to the same meter, so neither alone can disagree', () => {
        // The ring-presence premise the legend's host dot quotes, pinned from
        // the ring side: on a GPU node the host ring exists exactly where
        // buildRoutingMemoryMeters finds a host meter — here, nowhere, because
        // the host series went stale while the topology still carries a pool
        // figure. The row and the dot follow the same builder.
        const appleTopology = systemTopology({
            gpus: [{ id: 'gpu-0', name: 'Apple M2 Max', vramTotal: 60129542144, poolId: 'host' }],
            ram: 68719476736,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 68719476736,
                    usedBytes: 46552981504,
                    availableBytes: undefined,
                    gpuBudgetBytes: 60129542144
                }
            ]
        })
        const staleHost = nodeHistory({
            cpuUtilization: [{ timestamp: 3_000, value: 0 }],
            gpuUtilization: [{ id: 'gpu-0', data: [{ timestamp: 3_000, value: 42 }] }],
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 3_000, value: 48758800384 }] }],
            memoryUsedBytes: [{ timestamp: 1_000, value: 46552981504 }]
        })

        const rings = buildRadialChartMetrics(appleTopology, staleHost, true)
        const meters = buildRoutingMemoryMeters(appleTopology, staleHost)

        expect(rings.some(ring => ring.color === CHART_COLORS.MEMORY)).toBe(false)
        expect(meters.some(meter => meter.id === 'host')).toBe(false)
        // The unified adapter's ledger is current, so it builds a meter — and
        // a ring: a ring exists exactly where its meter does. The stale host
        // figure and the live GPU figure stay separate, one meter per figure.
        // Its utilization ring still draws, so the node is still charted.
        expect(meters.some(meter => meter.gpuId === 'gpu-0')).toBe(true)
        expect(rings.some(ring => ring.color === getVramColor(0))).toBe(true)
        expect(rings.some(ring => ring.color === getGpuColor(0))).toBe(true)
    })
})
