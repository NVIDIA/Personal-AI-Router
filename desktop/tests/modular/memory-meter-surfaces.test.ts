// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { describe, expect, it } from 'vitest'
import type { SystemTopology } from '@/shared/types/hardware'
import type { NodeMetricsHistory } from '@/ui/stores/metrics.store'
import { unifiedMemoryTooltip } from '@/ui/components/NodeList/memory-meter-tooltip'
import {
    buildHardwareMemoryMeters,
    hostPoolPublishedBytes,
    isGpuOnUnifiedPool
} from '@/ui/utils/memory-meters'

const readSource = (relative: string): string =>
    readFileSync(resolve(process.cwd(), relative), 'utf8')

function baseTopology(overrides: Partial<SystemTopology> = {}): SystemTopology {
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
        // The frame clock: the bridge always supplies CPU utilization, so a
        // history with memory points always carries one accepted frame. See
        // memory-meters.test.ts for the full reasoning.
        cpuUtilization: [{ timestamp: 1_000, value: 0 }],
        memoryUsage: [],
        memoryUsedBytes: [],
        memoryAvailableBytes: [],
        ...overrides
    }
}

describe('the published unified classification', () => {
    it('reads the pool the adapter draws on, and classifies nothing else', () => {
        const unifiedHost: SystemTopology = {
            ...baseTopology(),
            gpus: [{ id: 'gpu-0', name: 'Apple M2 Max', vramTotal: 68719476736, poolId: 'host' }],
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 68719476736,
                    usedBytes: 36829344563,
                    availableBytes: undefined,
                    gpuBudgetBytes: 60129542144
                }
            ]
        }
        const discreteHost: SystemTopology = {
            ...baseTopology(),
            gpus: [
                { id: 'gpu-0', name: 'Discrete GPU', vramTotal: 25757220864, poolId: 'device:0' }
            ],
            pools: [
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 25757220864,
                    usedBytes: undefined,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        }
        const unifiedGpu = unifiedHost.gpus[0]

        expect(isGpuOnUnifiedPool(unifiedGpu, unifiedHost)).toBe(true)
        expect(isGpuOnUnifiedPool(discreteHost.gpus[0], discreteHost)).toBe(false)
        // An attachment that names no published pool carries no published
        // classification: absence is not `unified`, and the row that adapter
        // gets may still report a genuine gap.
        expect(isGpuOnUnifiedPool(unifiedGpu, baseTopology())).toBe(false)
    })
})

describe('unified tag tooltip copy', () => {
    it('keeps an unknown shared capacity out of the sentence', () => {
        // Two published capacities, two renderings: 68719476736 is `64 GB`
        // and 60129542144 is `56 GB`. Asserting both proves interpolation —
        // a hardcoded figure cannot satisfy both assertions.
        const known = unifiedMemoryTooltip(68719476736, 'system')
        const other = unifiedMemoryTooltip(60129542144, 'system')
        const unknown = unifiedMemoryTooltip(undefined, 'system')

        expect(known).not.toBe(unknown)
        expect(known).toContain('64 GB')
        expect(other).toContain('56 GB')
        expect(known).not.toBe(other)
        // The sanctioned absence vocabulary stays out of the sentence's slot;
        // absence is its own clause.
        expect(known).not.toContain('is no data reported')
        expect(unknown).not.toContain('is no data reported')
        expect(unknown).toContain('has not been reported')
    })

    it('never gives the copy a GPU-only subject — the surface shows one figure', () => {
        // The host row is the surface: one figure, the pool's. "This GPU"
        // has no referent on it — and was ambiguous on a two-GPU host even
        // when a GPU row existed beside it.
        const tooltip = unifiedMemoryTooltip(60129542144, 'system')

        expect(tooltip).not.toContain('This GPU')
        expect(tooltip).toContain('This figure is what this OS counts as used')
    })

    it('keeps the shown figure sentence about the figure, with no unscoped GPU claim', () => {
        // The producer marks the host pool `unified` when at least one GPU
        // draws on it, not all of them (services/nvpair-node-info/pools.go),
        // and a Linux unified host publishes the host's figure as the GPU's
        // — so the sentence about the shown figure says only what that
        // figure is, and no claim about "each GPU" or "every GPU" may appear
        // anywhere in the copy.
        const tooltip = unifiedMemoryTooltip(68719476736, 'system')

        expect(tooltip).not.toContain('each GPU')
        expect(tooltip).not.toContain('every GPU')
        expect(tooltip).toContain('This figure is what this OS counts as used')
    })

    it('claims no second figure and no ratio — the copy names the pool, not accountings', () => {
        // "Committed" described the macOS driver ledger as a promise it is
        // not: ioreg reports it as memory the driver retains until pressure
        // purges it, measured at 49.4 GiB on a host whose whole wired total
        // was 3.4 GiB. And "two accountings" claimed a second figure on a
        // surface that prints one — on a Linux unified node the GPU's
        // figure is the host's, so there is one accounting. The copy keeps
        // only the pool's identity and the macOS conditional; these pins
        // keep the false claims out.
        const tooltip = unifiedMemoryTooltip(60129542144, 'system')
        expect(tooltip).not.toMatch(/committed/i)
        expect(tooltip).not.toMatch(/two accountings/i)
        expect(tooltip).not.toMatch(/share of/i)
    })

    it('scopes the macOS driver-budget claim to macOS', () => {
        // A Linux unified host publishes the host's own figure as the GPU's, so an
        // unqualified sentence about a driver budget would be a false statement
        // about that node. Only the conditional form is true on both.
        const tooltip = unifiedMemoryTooltip(60129542144, 'system')
        const budgetSentences = tooltip
            .split('. ')
            .filter(sentence => sentence.includes('holds against its budget'))
        expect(budgetSentences).toHaveLength(1)
        for (const sentence of budgetSentences) {
            expect(sentence.trimStart()).toMatch(/^On macOS /)
        }
    })

    it('gives the gpu surface the GPU sentence, never the OS sentence', () => {
        // The gpuId row's tag describes the figure that row prints: what the
        // GPU holds of the pool. The system surface's sentence — the OS's
        // used count — would misdescribe it, so the two surfaces must be
        // tellable apart by reading only one sentence.
        const tooltip = unifiedMemoryTooltip(60129542144, 'gpu')

        expect(tooltip).toContain('This figure is what the GPU holds of that pool')
        expect(tooltip).not.toContain('This figure is what this OS counts as used')
    })

    it('gives the system surface the OS sentence, never the GPU one', () => {
        // The mirror: the host row's figure is the pool's own occupancy,
        // counted by the OS. The GPU sentence would misdescribe it.
        const tooltip = unifiedMemoryTooltip(60129542144, 'system')

        expect(tooltip).toContain('This figure is what this OS counts as used')
        expect(tooltip).not.toContain('what the GPU holds')
    })

    it('writes the gpu surface copy verbatim, platform before every mechanism', () => {
        // The verbatim pin: both mechanism sentences name their platform
        // before claiming anything (the rule in the module doc), and neither
        // restates the denominator or the budget — the copy describes the
        // figure, not the arithmetic. The Linux sentence is true because the
        // producer carries the host's used figure as the adapter's
        // (nvpair-node-info main.go), so both rows read the same number.
        expect(unifiedMemoryTooltip(68719476736, 'gpu')).toBe(
            'The system and the GPUs draw on the same 64 GB of memory. ' +
                'This figure is what the GPU holds of that pool — not a memory of its own, and never added to the system figure. ' +
                'On macOS it counts memory the driver holds against its own limit and gives back only under pressure, so it can exceed the system figure. ' +
                'On a Linux unified host the producer publishes the system figure here, so both lines read the same number.'
        )
    })
})

describe('memory meter surface wiring', () => {
    // This repo has no React render harness (no @testing-library; the few
    // component tests hand-roll react-dom roots). The honest ceiling for
    // "which builder feeds which surface" is therefore a source-level
    // assertion plus the builder tests in memory-meters.test.ts — not a
    // pretend render.
    it('feeds the expanded performance panel from the hardware builder', () => {
        const source = readSource('src/ui/components/NodeList/NodePerformance.tsx')
        // The panel lists every detected GPU, so its row lookup must use the
        // builder that keeps readiness filtering out; the routing builder
        // would resolve a non-ready GPU's row to "no data reported" for
        // hardware the node did report.
        expect(source).toContain('buildHardwareMemoryMeters(node.topology, nodeMetrics)')
        expect(source).not.toContain('buildRoutingMemoryMeters')
    })

    it('keeps the legend host row and suppresses only its dot when no host meter exists', () => {
        const source = readSource('src/ui/components/NodeList/NodeChartLegend.tsx')
        // The row says what the node reports — including "no data reported"
        // where the host meter is absent — and survives the absence of a
        // meter. The dot means "this has a ring", and the host ring draws
        // only where the host meter does, so only the dot is suppressed with
        // the meter. The rendering itself is pinned by
        // tests/modular/node-chart-legend.test.ts; this pin keeps the
        // wiring from drifting back to a dropped row.
        expect(source).toContain('showDot={memoryMeter !== undefined}')
        expect(source).not.toContain('memoryMeter && (')
    })

    it('feeds the tooltip the host pool published capacity, never a meter ceiling or a budget', () => {
        // The unified tag names the shared pool's published capacity. The
        // source is the host pool's own `totalBytes`, not any meter's ceiling:
        // a host meter can be absent because *usage* went unreported while
        // the pool's capacity sits published in the same payload, and the
        // host meter's ceiling may fall back to the top-level RAM figure,
        // which is not a pool capacity. A tooltip sourced from the meter
        // would then name the wrong figure — or claim none was reported.
        const panel = readSource('src/ui/components/NodeList/NodePerformance.tsx')
        expect(panel).toContain('hostPoolPublishedBytes(node.topology)')
        expect(panel).toContain('sharedPoolBytes={sharedPoolBytes}')
        expect(panel).not.toContain('sharedPoolBytes={hostMeter')
        expect(panel).not.toContain('gpuBudgetBytes')

        const details = readSource('src/ui/components/NodeList/NodeCardDetails.tsx')
        expect(details).toContain('hostPoolPublishedBytes(node.topology)')
        expect(details).toContain('sharedPoolBytes={sharedPoolBytes}')
        expect(details).not.toContain('sharedPoolBytes={hostMeter')
        expect(details).not.toContain('gpuBudgetBytes')

        const legend = readSource('src/ui/components/NodeList/NodeChartLegend.tsx')
        expect(legend).toContain('sharedPoolBytes={sharedPoolBytes}')
        expect(legend).not.toContain('ceilingBytes}')
        expect(legend).not.toContain('gpuBudgetBytes')

        // The row forwards the figure it was given into the tooltip; the
        // meter's own ceiling — a budget mirror on unified GPUs — must not
        // stand in for it. The surface follows the meter's gpuId: the
        // adapter's figure gets the GPU copy, the host's the system copy.
        const row = readSource('src/ui/components/NodeList/MemoryMeterRow.tsx')
        expect(row).toMatch(/unifiedMemoryTooltip\(sharedPoolBytes, surface\)/)
        expect(row).toContain("meter?.gpuId !== undefined ? 'gpu' : 'system'")
    })

    it('keeps every capacity sentence out of the memory row and both surfaces', () => {
        // The row prints `used / ceiling` and the unified tag, and nothing
        // else, on either surface. Two sentences used to be printed from a
        // shared copy module: the pool's headroom as "free for a model" and
        // the pool's GPU budget as a limit line. Both measure the pool, while
        // a GPU row's ceiling may be the GPU's budget — so the same line held
        // three numbers about two bounds, and the inference the person wanted
        // (ceiling minus used) disagreed with the figure printed. The copy is
        // gone rather than relocated: no module supplies it, so no surface can
        // reintroduce it with different wording, and neither can print it
        // inline. The published facts are untouched on the wire and in the
        // store; this is a decision about prose.
        for (const source of [
            'src/ui/components/NodeList/MemoryMeterRow.tsx',
            'src/ui/components/NodeList/NodeChartLegend.tsx',
            'src/ui/components/NodeList/NodePerformance.tsx'
        ]) {
            const text = readSource(source)
            expect(text).not.toContain('free for a model')
            expect(text).not.toContain('GPU limit')
            expect(text).not.toContain('memory-meter-copy')
        }

        // Both surfaces compose the row directly: a wrapper component that
        // existed only to hang the limit line under the row is gone, so the
        // row is the whole memory line and cannot be rendered with a tail.
        const legend = readSource('src/ui/components/NodeList/NodeChartLegend.tsx')
        const panel = readSource('src/ui/components/NodeList/NodePerformance.tsx')
        expect(legend).not.toContain('MemoryMeterBlock')
        expect(legend).toContain("import MemoryMeterRow from './MemoryMeterRow'")
        expect(panel).not.toContain('MemoryMeterBlock')
        expect(panel).toContain("import MemoryMeterRow from './MemoryMeterRow'")
    })

    it("keys the unified tag off the meter's published flag, never off a missing meter", () => {
        // The builder reads `unified` from the pool's published kind and the
        // row keys its tag — and the tooltip's surface — off that flag, never
        // off a missing meter: a meter that is absent renders "no data
        // reported" and no tag. The card's legend does not read the
        // published flag at all; the panel reads it only to scope its
        // `vram-<id>` selection check, never to suppress a row.
        const row = readSource('src/ui/components/NodeList/MemoryMeterRow.tsx')
        expect(row).toContain('meter.unified && (')

        const legend = readSource('src/ui/components/NodeList/NodeChartLegend.tsx')
        expect(legend).not.toContain('onUnifiedPool')

        const details = readSource('src/ui/components/NodeList/NodeCardDetails.tsx')
        expect(details).toContain('isGpuOnUnifiedPool(gpu, node.topology)')

        const panel = readSource('src/ui/components/NodeList/NodePerformance.tsx')
        expect(panel).toContain('isGpuOnUnifiedPool(gpu, node.topology)')
        expect(panel).toContain('gpu.onUnifiedPool')
    })

    it('gives a unified adapter no vram chart key anywhere', () => {
        // The dataset loop builds no `vram-` dataset for a unified adapter,
        // and the name row's selection check omits the key for it, so no
        // surface can credit a unified adapter with a chart series that was
        // never built. (The memory row's click site is the panel's only
        // `vram-` setter; for a unified adapter it selects a key that names
        // no dataset — the guard above keeps that selection from reading as
        // a series.)
        const panel = readSource('src/ui/components/NodeList/NodePerformance.tsx')
        expect(panel.split('handleLegendClick(`vram-').length - 1).toBe(1)
        expect(panel).toContain('!gpu.onUnifiedPool && selectedMetric === `vram-${gpu.id}`')
    })
})

describe('host pool published capacity', () => {
    it('names the host pool totalBytes while the pool publishes one', () => {
        const topology: SystemTopology = {
            ...baseTopology(),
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
        }

        expect(hostPoolPublishedBytes(topology)).toBe(137438953472)
    })

    it('is absence when the pool publishes no total, even though a meter ceiling can exist', () => {
        // The blocker this source change removes: the host meter's ceiling
        // falls back to the top-level RAM figure, so a meter can stand while
        // the pool itself published no capacity. The tooltip must say the
        // capacity "has not been reported" rather than name the RAM figure
        // as the pool's capacity.
        const topology: SystemTopology = {
            ...baseTopology(),
            ram: 137438953472,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 0,
                    usedBytes: 0,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        }
        const history = nodeHistory({ memoryUsedBytes: [{ timestamp: 1_000, value: 0 }] })

        expect(hostPoolPublishedBytes(topology)).toBeUndefined()
        // The meter still exists — the ceiling fallback is the RAM figure —
        // and its ceiling is not the pool's published capacity.
        const meters = buildHardwareMemoryMeters(topology, history)
        expect(meters.find(meter => meter.id === 'host')?.ceilingBytes).toBe(137438953472)
    })

    it('is absence when the topology publishes no host pool at all', () => {
        expect(hostPoolPublishedBytes(baseTopology())).toBeUndefined()
    })
})
