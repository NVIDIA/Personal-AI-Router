// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { SystemTopology } from '@/shared/types/hardware'
import type { NodeMetricsHistory } from '@/ui/stores/metrics.store'
import NodeChartLegend from '@/ui/components/NodeList/NodeChartLegend'
import type { GpuInfo } from '@/ui/types/node-hardware'
import { buildRadialChartMetrics } from '@/ui/utils/build-radial-chart-metrics'
import { getGpuColor, getVramColor } from '@/ui/utils/colors'
import { buildRoutingMemoryMeters, hostPoolPublishedBytes } from '@/ui/utils/memory-meters'

// The collapsed card's legend, rendered the way NodeCardDetails renders it:
// the same builders feed gpuInfo, the host meter, and the tooltip's capacity
// source. A hand-rolled react-dom root is this repo's render probe (there is
// no @testing-library); the point here is what the DOM says — rows survive
// absent meters, dots do not — which the source-level pins in
// memory-meter-surfaces.test.ts cannot prove.
function topology(overrides: Partial<SystemTopology> = {}): SystemTopology {
    return {
        cpu: { model: 'Test CPU', cores: 8, threads: 8 },
        gpus: [{ id: 'gpu-0', name: 'Discrete GPU', vramTotal: 25757220864, poolId: 'device:0' }],
        ram: 34359738368,
        pools: [
            {
                id: 'device:0',
                kind: 'device',
                totalBytes: 25757220864,
                usedBytes: undefined,
                availableBytes: undefined,
                gpuBudgetBytes: 0
            },
            // The host pool publishes its capacity and no usage figure: the
            // producer's usage field is omitempty, and absence travels as
            // absence.
            {
                id: 'host',
                kind: 'host',
                totalBytes: 34359738368,
                usedBytes: undefined,
                availableBytes: undefined,
                gpuBudgetBytes: 0
            }
        ],
        storage: [],
        ...overrides
    }
}

function nodeHistory(overrides: Partial<NodeMetricsHistory> = {}): NodeMetricsHistory {
    return {
        gpuUtilization: [],
        gpuVramUsage: [],
        gpuVramUsedBytes: [],
        // The frame clock: the bridge always supplies CPU utilization, so
        // every history the store holds carries one point per accepted frame.
        cpuUtilization: [{ timestamp: 1_000, value: 0 }],
        memoryUsage: [],
        memoryUsedBytes: [],
        memoryAvailableBytes: [],
        ...overrides
    }
}

// The legend's props, assembled from the same builders the collapsed card
// uses: gpuInfo rows look their meter up by gpuId, the host row takes the
// `host` meter (undefined when the node reports nothing current), the
// tooltip's capacity comes from the pool's published total, and each row
// carries the producer's published classification — the pool the adapter
// draws on, read from the topology the way NodeCardDetails reads it.
function legendInput(history: NodeMetricsHistory, systemTopology = topology()) {
    const meters = buildRoutingMemoryMeters(systemTopology, history)
    const gpuInfo: GpuInfo[] = systemTopology.gpus.map((gpu, index) => ({
        id: gpu.id,
        name: gpu.name,
        usage: 42,
        usageColor: getGpuColor(index),
        vramColor: getVramColor(index),
        memoryMeter: meters.find(meter => meter.gpuId === gpu.id),
        onUnifiedPool: systemTopology.pools.find(pool => pool.id === gpu.poolId)?.kind === 'unified'
    }))
    return {
        gpuInfo,
        memoryMeter: meters.find(meter => meter.id === 'host'),
        sharedPoolBytes: hostPoolPublishedBytes(systemTopology)
    }
}

let root: Root

beforeEach(() => {
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
    root = createRoot(document.body.appendChild(document.createElement('div')))
})

afterEach(async () => {
    await act(() => root.unmount())
    document.body.replaceChildren()
    vi.unstubAllGlobals()
})

async function render(props: Parameters<typeof NodeChartLegend>[0]): Promise<HTMLElement> {
    await act(() => root.render(createElement(NodeChartLegend, props)))
    const container = document.body.firstElementChild
    if (!(container instanceof HTMLElement)) throw new Error('the legend rendered nothing')
    return container
}

// Dots are the only elements with a border-radius in this component tree;
// rows are Flex containers. Counting dots proves suppression without pinning
// the DOM layout the foundations kit owns.
const dotCount = (container: HTMLElement): number =>
    container.querySelectorAll('div[style*="border-radius"]').length

// The unified tag is a span whose text is exactly "unified". The tooltip
// copy renders beside it in the DOM (a closed `popover` div), and the GPU
// copy carries the word inside its sentence ("On a Linux unified host…"),
// so a phrase count would over-count — the tag is counted by exact span
// text, the same mechanism the block and layout helpers above use.
const tagCount = (container: HTMLElement): number =>
    Array.from(container.querySelectorAll('span')).filter(
        span => (span.textContent ?? '') === 'unified'
    ).length

const phraseCount = (container: HTMLElement, phrase: string): number =>
    (container.textContent ?? '').split(phrase).length - 1

describe('NodeChartLegend row and dot survival', () => {
    it('keeps the host row reading "no data reported" and suppresses only its dot when the host meter is absent', async () => {
        // The blocker's shape: the node's latest frame carries the GPU's
        // bytes but no host figure — a usage-only dropout with a pool figure
        // the last structural push left behind. The row must still say what
        // the node reports (nothing, here), because dropping the row would
        // read as "this node has no system memory", a hardware claim the
        // wire cannot support. The dot means "this has a ring", and the host
        // ring draws only where the host meter does.
        const history = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 8589934592 }] }]
        })

        const container = await render(legendInput(history))

        expect(phraseCount(container, 'no data reported')).toBe(1)
        // The GPU row keeps its figure; its dot and the utilization dot
        // stand, the host dot does not.
        expect(phraseCount(container, '8 GB')).toBe(1)
        expect(dotCount(container)).toBe(2)
    })

    it('restores the host row figure and its dot on the frame that carries the figure again', async () => {
        const history = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 8589934592 }] }],
            memoryUsedBytes: [{ timestamp: 1_000, value: 17179869184 }]
        })

        const container = await render(legendInput(history))

        expect(phraseCount(container, 'no data reported')).toBe(0)
        expect(phraseCount(container, '16 GB')).toBe(1)
        // Every row now has its ring: three dots (GPU utilization, GPU
        // meter, host).
        expect(dotCount(container)).toBe(3)
    })

    it('keeps the GPU memory row and suppresses its dot when the GPU meter is absent', async () => {
        // Same two claims, GPU side: the row survives (it reports absence),
        // the dot goes with the missing VRAM ring. The host figure is
        // current, so the host row and dot both stand.
        const history = nodeHistory({
            cpuUtilization: [{ timestamp: 3_000, value: 0 }],
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 8589934592 }] }],
            memoryUsedBytes: [{ timestamp: 3_000, value: 17179869184 }]
        })

        const container = await render(legendInput(history))

        expect(phraseCount(container, 'no data reported')).toBe(1)
        expect(phraseCount(container, '16 GB')).toBe(1)
        // The host row has its meter and its dot; the GPU row keeps its
        // utilization dot but loses its memory dot.
        expect(dotCount(container)).toBe(2)
    })

    it('keeps the fallback branch memory row when its meter is absent', async () => {
        // The CPU-fallback legend has no GPU rows at all; its single memory
        // row must follow the same rule: the row says what the node reports,
        // the dot follows the ring.
        const container = await render({
            gpuInfo: [],
            cpuFallbackInfo: {
                model: 'Apple M4',
                usage: 42,
                usageColor: getGpuColor(0),
                memoryMeter: undefined
            }
        })

        expect(phraseCount(container, 'no data reported')).toBe(1)
        expect(dotCount(container)).toBe(1)
    })

    it('keeps the fallback branch memory row and its dot when the meter exists', async () => {
        const container = await render({
            gpuInfo: [],
            cpuFallbackInfo: {
                model: 'Apple M4',
                usage: 42,
                usageColor: getGpuColor(0),
                memoryMeter: {
                    id: 'host',
                    label: 'Memory',
                    usedBytes: 17179869184,
                    ceilingBytes: 34359738368,
                    unified: false
                }
            }
        })

        expect(phraseCount(container, 'no data reported')).toBe(0)
        expect(phraseCount(container, '16 GB')).toBe(1)
        expect(dotCount(container)).toBe(2)
    })

    it('renders the fallback branch memory row on the row rhythm, and no capacity copy beside it', async () => {
        // Reachability, read from the code rather than guessed: the fallback
        // branch renders for a node with no *inference-ready* GPU —
        // `hasInferenceReadyGpu` is false when the backend's readiness list
        // exists but names none of the node's GPUs — and the producer knows
        // nothing about readiness: a Mac with a unified GPU publishes its
        // budget on the host pool regardless
        // (services/nvpair-node-info/pools.go). So this branch can carry a
        // host meter whose pool publishes a GPU budget — and on this shape
        // that budget is printed nowhere, because this row is the card's only
        // memory row and its ceiling is the pool total. Documented in
        // docs/known-issues.mdx; what the card must still get right is the
        // row itself, on the same rhythm and with the same absence rules as
        // the branch above.
        const container = await render({
            gpuInfo: [],
            cpuFallbackInfo: {
                model: 'Apple M4',
                usage: 42,
                usageColor: getGpuColor(0),
                memoryMeter: {
                    id: 'host',
                    label: 'Memory',
                    usedBytes: 36829344563,
                    ceilingBytes: 68719476736,
                    unified: true
                }
            }
        })

        expect(phraseCount(container, '34.3 GB / 64 GB')).toBe(1)
        expect(phraseCount(container, 'free for a model')).toBe(0)
        expect(phraseCount(container, 'GPU limit')).toBe(0)
        // The row is a row, not a block, on this branch too: it sits in the
        // fallback stack's row-rhythm container. A memory row promoted to
        // block height reads as hardware with its name line missing.
        expect(layoutParentOf(container, '34.3 GB / 64 GB').className).toContain(ROW_GAP)
    })
})

// The legend is a compact list, and it has two kinds of child: a block led by
// a semibold hardware name, whose lines sit on the row rhythm; and a bare
// `dot + label + value` line, which is itself a row. Those two rhythms are the
// component's own convention — the CPU-fallback branch has always been one
// flat row-rhythm list — and the foundations kit expresses them as gap tokens
// on the containers, which is the most a layout-free test can honestly check.
// What this pins is the claim each gap makes: a row must not sit at the gap
// that separates blocks, or it reads as a block with its head missing (and the
// system pool row has no head, since its label already says "Memory").
const ROW_GAP = 'nv-primitive--gap-1'
const GROUP_GAP = 'nv-primitive--gap-3'

// Climb out of a row's own containers (every Flex in a memory row carries its
// own gap) to the layout parent that spaces it from its siblings.
function layoutParentOf(container: HTMLElement, text: string): HTMLElement {
    const label = Array.from(container.querySelectorAll('span')).find(
        span => (span.textContent ?? '').trim() === text
    )
    if (!label) throw new Error(`nothing rendered with the text "${text}"`)
    let node: HTMLElement | null = label.parentElement
    while (node && node.className.includes('nv-primitive--gap-2')) {
        node = node.parentElement
    }
    if (!(node instanceof HTMLElement)) throw new Error(`"${text}" has no layout parent`)
    return node
}

// A block's root is the element holding its semibold name line.
function blockOf(container: HTMLElement, hardwareName: string): HTMLElement {
    const name = Array.from(container.querySelectorAll('span')).find(
        span => (span.textContent ?? '').trim() === hardwareName
    )
    if (!name?.parentElement) throw new Error(`no block for "${hardwareName}"`)
    return name.parentElement
}

describe('NodeChartLegend row and block rhythm', () => {
    const currentFigures = (): NodeMetricsHistory =>
        nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 8589934592 }] }],
            memoryUsedBytes: [{ timestamp: 1_000, value: 17179869184 }]
        })

    it('spaces the system pool row on the row rhythm, not the gap between hardware blocks', async () => {
        const container = await render(legendInput(currentFigures()))

        expect(layoutParentOf(container, 'Memory').className).toContain(ROW_GAP)
    })

    it('keeps GPU blocks spaced as blocks while the system row stays a row', async () => {
        const twoGpus = topology({
            gpus: [
                { id: 'gpu-0', name: 'Discrete GPU', vramTotal: 25757220864, poolId: 'device:0' },
                { id: 'gpu-1', name: 'Second GPU', vramTotal: 25757220864, poolId: 'device:1' }
            ],
            pools: [
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 25757220864,
                    usedBytes: undefined,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'device:1',
                    kind: 'device',
                    totalBytes: 25757220864,
                    usedBytes: undefined,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'host',
                    kind: 'host',
                    totalBytes: 34359738368,
                    usedBytes: undefined,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const container = await render(
            legendInput(
                {
                    ...currentFigures(),
                    gpuVramUsedBytes: [
                        { id: 'gpu-0', data: [{ timestamp: 1_000, value: 8589934592 }] },
                        { id: 'gpu-1', data: [{ timestamp: 1_000, value: 4294967296 }] }
                    ]
                },
                twoGpus
            )
        )

        // Both blocks share one group container, and that container is spaced
        // by the group gap...
        const firstBlock = blockOf(container, 'Discrete GPU')
        const secondBlock = blockOf(container, 'Second GPU')
        const groups = firstBlock.parentElement
        expect(groups).toBe(secondBlock.parentElement)
        expect(groups?.className).toContain(GROUP_GAP)

        // ...while it, and the system row, are siblings on the row rhythm. So
        // a host with two GPUs still reads as two blocks, and the pool row
        // reads as the line it is.
        const rhythm = groups?.parentElement
        expect(rhythm?.className).toContain(ROW_GAP)
        expect(layoutParentOf(container, 'Memory')).toBe(rhythm)
    })

    it('spaces every line of the no-GPU fallback legend on one rhythm, which is the pattern the GPU branch follows', async () => {
        const container = await render({
            gpuInfo: [],
            cpuFallbackInfo: {
                model: 'Apple M4',
                usage: 42,
                usageColor: getGpuColor(0),
                memoryMeter: {
                    id: 'host',
                    label: 'Memory',
                    usedBytes: 17179869184,
                    ceilingBytes: 34359738368,
                    unified: true
                }
            }
        })

        // The CPU line and the memory line are the same kind of child, so they
        // share one container on the row rhythm: this is the convention the
        // GPU branch is being held to, not a rule invented for the new row.
        const memoryRowParent = layoutParentOf(container, 'Memory')
        expect(memoryRowParent.className).toContain(ROW_GAP)
        expect(layoutParentOf(container, 'CPU')).toBe(memoryRowParent)
    })

    it('renders no block container at all when the node reports no GPUs', async () => {
        // The group container exists to space blocks, so with no blocks it must
        // not render: as an empty flex item it would still take its place in the
        // row rhythm and leave a spacer above the system row — the same
        // unexplained gap this change set out to remove, in a smaller size.
        // Asserted from the row outward rather than from a fixed depth, so it
        // measures the row's real siblings instead of the render harness.
        const container = await render({ gpuInfo: [], memoryMeter: undefined })
        const rhythm = layoutParentOf(container, 'no data reported')

        expect(rhythm.children).toHaveLength(1)
    })
})

// The Apple-silicon shape: one adapter drawing on the unified host pool. The
// pool publishes its capacity and working-set budget, and the frame carries
// the usage and headroom figures the host meter reads (34.3 GB used of
// 64 GB, 29.7 GB free, 56 GB budget) plus the adapter's own ledger figure —
// the driver's retained allocations, measured at 49.2 GB on the 64 GiB host,
// which is the numerator of the adapter's GPU meter.
function unifiedHostTopology(): SystemTopology {
    return topology({
        gpus: [{ id: 'gpu-0', name: 'Apple M2 Max', vramTotal: 68719476736, poolId: 'host' }],
        ram: 68719476736,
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
    })
}

const unifiedHostHistory = (): NodeMetricsHistory =>
    nodeHistory({
        gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 52828097741 }] }],
        memoryUsedBytes: [{ timestamp: 1_000, value: 36829344563 }],
        memoryAvailableBytes: [{ timestamp: 1_000, value: 31890132173 }]
    })

describe('NodeChartLegend on a unified host', () => {
    it('renders the unified adapter memory row, tagged unified, beside the host row', async () => {
        // The row, its ring, and its tooltip are one change: the adapter's
        // row returns with its meter, so the block holds three lines — name,
        // usage, memory row — and the row prints what the node reports: the
        // figure the GPU holds of the pool, ceilinged by the pool's published
        // budget, tagged unified. The structural mechanism stays: count the
        // block's rows, never text-match a label.
        const container = await render(legendInput(unifiedHostHistory(), unifiedHostTopology()))

        expect(blockOf(container, 'Apple M2 Max').children).toHaveLength(3)
        // The adapter's row prints the ledger figure over the pool's budget,
        // and its unified tag sits inside the block.
        expect(phraseCount(container, '49.2 GB / 56 GB')).toBe(1)
        expect(tagCount(blockOf(container, 'Apple M2 Max'))).toBe(1)
        // Both unified rows carry their tag — the adapter's and the host's —
        // and every row with a ring has its dot: GPU utilization, GPU meter,
        // host meter.
        expect(tagCount(container)).toBe(2)
        expect(dotCount(container)).toBe(3)
        expect(phraseCount(container, 'no data reported')).toBe(0)
        // The tooltip beside each tag describes that row's figure: the gpu
        // copy's sentence on the adapter's row, the OS sentence on the host
        // row's, and never the other way round. The tooltip content renders
        // in the DOM beside the tag (a closed popover), so these are
        // render-level pins, not source pins.
        expect(
            phraseCount(
                blockOf(container, 'Apple M2 Max'),
                'This figure is what the GPU holds of that pool'
            )
        ).toBe(1)
        expect(
            phraseCount(
                blockOf(container, 'Apple M2 Max'),
                'This figure is what this OS counts as used'
            )
        ).toBe(0)
        expect(phraseCount(container, 'This figure is what this OS counts as used')).toBe(1)
        expect(phraseCount(container, 'what the GPU holds')).toBe(1)
        // Both rows' tooltips interpolate the pool's published capacity —
        // "same 64 GB of memory" — while the adapter's row prints its figure
        // over the 56 GB slice of it. The pair is deliberate: the tooltip
        // names the pool the row's denominator slices. These counts own the
        // prop at both call sites: a dropped `sharedPoolBytes` swaps that
        // row's opening for "capacity has not been reported" beside a row
        // printing "56 GB" — a false render no string pin can see, because a
        // `toContain` on the source passes while either call site survives.
        expect(phraseCount(container, 'same 64 GB of memory')).toBe(2)
        expect(phraseCount(blockOf(container, 'Apple M2 Max'), 'same 64 GB of memory')).toBe(1)
        // The host row keeps the pool's own figures, and adds nothing to
        // them: the 56 GB cap the GPU row is measured against is the pool's
        // published budget, and repeating it under the pool's row would put
        // two denominators a person then has to reconcile on one card.
        expect(phraseCount(container, '34.3 GB / 64 GB')).toBe(1)
        expect(phraseCount(container, 'free for a model')).toBe(0)
        expect(phraseCount(container, 'GPU limit')).toBe(0)
    })

    it('keeps reporting a genuine gap when a discrete adapter publishes no ceiling', async () => {
        // The counter-case that keeps the two absences distinct: this
        // adapter's pool is a device pool — published, not `unified` — so
        // the missing meter is a real reporting gap and the row must still
        // say so. Suppression keyed off a missing meter would fail here,
        // and so would suppression keyed off "the lookup returned nothing".
        const noCeiling = topology({
            gpus: [{ id: 'gpu-0', name: 'Discrete GPU', vramTotal: 0, poolId: 'device:0' }]
        })
        const history = nodeHistory({
            memoryUsedBytes: [{ timestamp: 1_000, value: 17179869184 }]
        })

        const container = await render(legendInput(history, noCeiling))

        expect(phraseCount(container, 'no data reported')).toBe(1)
        expect(phraseCount(container, '16 GB')).toBe(1)
    })

    it('renders both the discrete row and the unified row on one mixed host', async () => {
        // A mixed host publishes a device pool beside the unified host pool.
        // Both adapters keep their row: the discrete adapter's is a VRAM meter
        // against its own ceiling, the unified adapter's a GPU meter against
        // the pool's published budget — one row per published figure, and
        // neither row is a gap because neither meter is absent. The structural
        // mechanism stays: count the block's rows.
        const mixed = topology({
            gpus: [
                { id: 'gpu-0', name: 'Discrete GPU', vramTotal: 25757220864, poolId: 'device:0' },
                { id: 'gpu-1', name: 'Apple M2 Max', vramTotal: 68719476736, poolId: 'host' }
            ],
            pools: [
                {
                    id: 'device:0',
                    kind: 'device',
                    totalBytes: 25757220864,
                    usedBytes: undefined,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                },
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 68719476736,
                    usedBytes: 36829344563,
                    availableBytes: undefined,
                    gpuBudgetBytes: 60129542144
                }
            ]
        })
        const history = nodeHistory({
            gpuVramUsedBytes: [
                { id: 'gpu-0', data: [{ timestamp: 1_000, value: 8589934592 }] },
                { id: 'gpu-1', data: [{ timestamp: 1_000, value: 52828097741 }] }
            ],
            memoryUsedBytes: [{ timestamp: 1_000, value: 36829344563 }],
            memoryAvailableBytes: [{ timestamp: 1_000, value: 31890132173 }]
        })

        const container = await render(legendInput(history, mixed))

        // The discrete block keeps its three lines: name, usage, VRAM meter.
        expect(blockOf(container, 'Discrete GPU').children).toHaveLength(3)
        expect(phraseCount(container, 'VRAM')).toBe(1)
        expect(phraseCount(container, '8 GB')).toBe(1)
        // No unified tag inside the discrete block: the adapter draws on a
        // device pool, so its meter is not unified even though the node
        // publishes a unified pool beside it. The tag keys off the meter's
        // published classification, never off the node having a shared pool
        // at all — keying it off a published capacity figure would hang a
        // "draws on the shared pool" tooltip on this row, a hardware claim
        // the producer never made.
        expect(tagCount(blockOf(container, 'Discrete GPU'))).toBe(0)
        // The unified block holds three lines too: name, usage, GPU meter —
        // tagged unified, ceilinged by the pool's published budget...
        expect(blockOf(container, 'Apple M2 Max').children).toHaveLength(3)
        expect(tagCount(blockOf(container, 'Apple M2 Max'))).toBe(1)
        expect(phraseCount(container, '49.2 GB / 56 GB')).toBe(1)
        expect(phraseCount(container, 'no data reported')).toBe(0)
        // ...and the pool still meters once: one host row, whatever the
        // number of adapters drawing on it.
        expect(phraseCount(container, '34.3 GB / 64 GB')).toBe(1)
        expect(phraseCount(container, 'free for a model')).toBe(0)
        expect(phraseCount(container, 'GPU limit')).toBe(0)
    })

    it('spaces the host memory row on the row rhythm, not the gap between blocks', async () => {
        // The host row is a row, not a block: it sits in the host block's
        // existing row-rhythm stack, and no pixel literal may say so.
        const container = await render(legendInput(unifiedHostHistory(), unifiedHostTopology()))

        expect(layoutParentOf(container, '34.3 GB / 64 GB').className).toContain(ROW_GAP)
    })
})

// The five shapes a person can hit that no single happy path covers, pinned
// across the two layers the card feeds from one builder: the ring layer
// (buildRadialChartMetrics) and the render layer (this file's DOM probe).
describe('NodeChartLegend on the shapes no happy path covers', () => {
    it('clamps the GPU ring at full for an over-cap figure while the row keeps the true pair', async () => {
        // The measured M2 Max shape whose ledger exceeded the published Metal
        // budget: 61 GiB held against the 56 GiB budget. The budget is a
        // purging threshold, not a cap, so the figure is legal and the meter
        // keeps it unclamped — the arc clamps at full instead, and the row
        // beside it still prints the true pair. A clamped arc never gets a
        // "100 %" label it did not measure: the ring chart draws no text at
        // all (GpuRadialChartSvg.tsx), and no figure on this legend is a
        // percentage.
        const overCap = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 65498251264 }] }],
            memoryUsedBytes: [{ timestamp: 1_000, value: 36829344563 }],
            memoryAvailableBytes: [{ timestamp: 1_000, value: 31890132173 }]
        })
        const unified = unifiedHostTopology()

        const rings = buildRadialChartMetrics(unified, overCap)
        expect(rings.find(ring => ring.id === 'gpu-0:memory')?.value).toBe(100)

        const container = await render(legendInput(overCap, unified))
        // 61 GiB prints as '61 GB' — formatBytes drops a trailing .0 — over
        // the 56 GB budget, the true pair, not the clamped one.
        expect(phraseCount(container, '61 GB / 56 GB')).toBe(1)
        expect(phraseCount(container, '100')).toBe(0)
    })

    it('prints no data reported for a unified adapter whose byte series went stale, and leaves the host row alone', async () => {
        // The node stopped reporting this adapter's bytes: the series' newest
        // point predates the latest frame, so the meter is absent — and
        // absence is never zero. The row reports the gap, no GPU ring draws,
        // and the host row keeps its figure, its clause, and its limit line
        // untouched: one series going silent says nothing about the other.
        const staleGpuSeries = nodeHistory({
            cpuUtilization: [{ timestamp: 3_000, value: 0 }],
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 52828097741 }] }],
            memoryUsedBytes: [{ timestamp: 3_000, value: 36829344563 }],
            memoryAvailableBytes: [{ timestamp: 3_000, value: 31890132173 }]
        })
        const unified = unifiedHostTopology()

        const rings = buildRadialChartMetrics(unified, staleGpuSeries)
        expect(rings.some(ring => ring.id === 'gpu-0:memory')).toBe(false)
        expect(rings.some(ring => ring.id === 'host')).toBe(true)

        const container = await render(legendInput(staleGpuSeries, unified))
        expect(phraseCount(container, 'no data reported')).toBe(1)
        // The absence never becomes a fabricated pair: a fallback that read
        // the missing figure as 0 would print '0 B / 56 GB', and no true
        // figure on this card prints '/ 56 GB' without its numerator.
        expect(phraseCount(container, '/ 56 GB')).toBe(0)
        // The host row is untouched...
        expect(phraseCount(container, '34.3 GB / 64 GB')).toBe(1)
        expect(phraseCount(container, 'free for a model')).toBe(0)
        // ...and only the utilization dot and the host dot stand: the GPU
        // meter's dot goes with its ring.
        expect(dotCount(container)).toBe(2)
    })

    it('keeps the host ring and its row when the readiness list names none of the GPUs', async () => {
        // The backend's readiness list exists but names none of this node's
        // GPUs, while the pool and the adapter's ledger are published and
        // current. Readiness filters presentation, never publication: the
        // routing meters omit the GPU, the ring set falls to the CPU + host
        // fallback, and the card's legend keeps the host row — its figure,
        // its clause, and its limit line — on screen.
        const readinessSkipsAll: SystemTopology = {
            ...unifiedHostTopology(),
            inferenceHardwareIds: ['gpu-9']
        }
        const history = unifiedHostHistory()

        const meters = buildRoutingMemoryMeters(readinessSkipsAll, history)
        expect(meters.some(meter => meter.gpuId === 'gpu-0')).toBe(false)
        expect(meters.some(meter => meter.id === 'host')).toBe(true)

        const rings = buildRadialChartMetrics(readinessSkipsAll, history)
        // Names none of this node's GPUs, so the builder takes its `!hasGpu`
        // fallback: cpu + host only, no utilization arc and no GPU memory ring
        // however current their figures are. Note what this shape pins and what
        // it cannot — with no ready GPU the fallback runs first, so these
        // assertions hold even if the builder's *per-GPU* readiness filter were
        // deleted. That filter needs a node where at least one GPU *is* ready to
        // be load-bearing, and it is owned by 'omits the rings of a GPU the
        // readiness list does not name' in memory-meters.test.ts.
        expect(rings.some(ring => ring.id === 'gpu-0')).toBe(false)
        expect(rings.some(ring => ring.id === 'gpu-0:memory')).toBe(false)
        expect(rings.some(ring => ring.color === getVramColor(0))).toBe(false)
        expect(rings.some(ring => ring.id === 'host')).toBe(true)

        // The card hands the legend the fallback shape this node renders:
        // no GPU blocks, and the host meter behind the CPU line.
        const container = await render({
            gpuInfo: [],
            cpuFallbackInfo: {
                model: 'Test CPU',
                usage: 0,
                usageColor: getGpuColor(0),
                memoryMeter: meters.find(meter => meter.id === 'host')
            }
        })
        expect(phraseCount(container, '34.3 GB / 64 GB')).toBe(1)
        expect(phraseCount(container, 'free for a model')).toBe(0)
        expect(phraseCount(container, 'GPU limit')).toBe(0)
    })

    it('gives two unified adapters on one pool two rings and one host ring', async () => {
        // The synthetic skew shape (real unified hosts carry one adapter; the
        // fixture mirrors memory-meters.test.ts's): a payload claiming two
        // adapters on the pool still draws an honest picture — one meter per
        // figure. Two GPU rings for the two ledgers, exactly one host meter
        // and host ring for the pool, and one capacity sentence printed
        // nowhere: the pool's figures are not per-adapter, and they are not
        // the card's answer to "how much is free".
        const twoAdapters = topology({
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
                    usedBytes: 36829344563,
                    availableBytes: undefined,
                    gpuBudgetBytes: 60129542144
                }
            ]
        })
        const history = nodeHistory({
            gpuVramUsedBytes: [
                { id: 'gpu-0', data: [{ timestamp: 1_000, value: 52828097741 }] },
                { id: 'gpu-1', data: [{ timestamp: 1_000, value: 30064771072 }] }
            ],
            memoryUsedBytes: [{ timestamp: 1_000, value: 36829344563 }],
            memoryAvailableBytes: [{ timestamp: 1_000, value: 31890132173 }]
        })

        const meters = buildRoutingMemoryMeters(twoAdapters, history)
        expect(meters.filter(meter => meter.gpuId)).toHaveLength(2)
        expect(meters.filter(meter => meter.id === 'host')).toHaveLength(1)

        const rings = buildRadialChartMetrics(twoAdapters, history)
        expect(rings.filter(ring => ring.id.endsWith(':memory'))).toHaveLength(2)
        expect(rings.filter(ring => ring.id === 'host')).toHaveLength(1)

        const container = await render(legendInput(history, twoAdapters))
        // Two blocks, each with its own tagged row against the pool's one
        // published budget: 49.2 GB and 28 GB of the 56 GB slice.
        expect(blockOf(container, 'Unified A').children).toHaveLength(3)
        expect(blockOf(container, 'Unified B').children).toHaveLength(3)
        expect(tagCount(blockOf(container, 'Unified A'))).toBe(1)
        expect(tagCount(blockOf(container, 'Unified B'))).toBe(1)
        expect(phraseCount(container, '49.2 GB / 56 GB')).toBe(1)
        expect(phraseCount(container, '28 GB / 56 GB')).toBe(1)
        // The pool meters once: the third tag is the host row's, not a
        // second adapter's, and neither adapter's row borrows the pool's
        // figures.
        expect(tagCount(container)).toBe(3)
        expect(phraseCount(container, 'free for a model')).toBe(0)
        expect(phraseCount(container, 'GPU limit')).toBe(0)
        // Every row with a ring has its dot: two utilization, two GPU meter,
        // one host.
        expect(dotCount(container)).toBe(5)
    })

    it('says the pool capacity has not been reported when the pool publishes none, though RAM is published', async () => {
        // The shape the tooltip's unknown-capacity branch exists for: the
        // unified pool publishes no total and no budget, while the topology
        // carries a RAM figure. The host meter stands on the RAM fallback, so
        // its tag renders — and its tooltip must not name the RAM figure as
        // the pool's capacity. The adapter's row carries no tag at all: with
        // no published capacity the GPU meter is absent, and its row reports
        // the gap.
        const noPublishedCapacity = topology({
            gpus: [{ id: 'gpu-0', name: 'Apple M2 Max', vramTotal: 0, poolId: 'host' }],
            ram: 68719476736,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    totalBytes: 0,
                    usedBytes: 36829344563,
                    availableBytes: undefined,
                    gpuBudgetBytes: 0
                }
            ]
        })
        const history = nodeHistory({
            gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 52828097741 }] }],
            memoryUsedBytes: [{ timestamp: 1_000, value: 36829344563 }]
        })

        const container = await render(legendInput(history, noPublishedCapacity))

        expect(phraseCount(container, 'capacity has not been reported')).toBe(1)
        // Attribution: the one tooltip belongs to the host row. The GPU block
        // carries no tag — its meter is absent — so the phrase must not sit
        // inside it, and the RAM figure must not ride in as the pool's
        // capacity in any tooltip.
        expect(tagCount(container)).toBe(1)
        expect(tagCount(blockOf(container, 'Apple M2 Max'))).toBe(0)
        expect(
            phraseCount(blockOf(container, 'Apple M2 Max'), 'capacity has not been reported')
        ).toBe(0)
        expect(phraseCount(container, 'same 64 GB of memory')).toBe(0)
        // The RAM figure still stands in the row as the meter's ceiling — a
        // measurement the node published — while the adapter's row reports
        // its own gap.
        expect(phraseCount(container, '34.3 GB / 64 GB')).toBe(1)
        expect(phraseCount(container, 'no data reported')).toBe(1)
        // Utilization dot and host dot; the GPU meter's dot goes with its
        // absent meter.
        expect(dotCount(container)).toBe(2)
    })
})
