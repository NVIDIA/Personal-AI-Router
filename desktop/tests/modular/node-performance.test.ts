// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { NodeItem } from '@/shared/types/nodes'
import type { NodeMetricsHistory } from '@/ui/stores/metrics.store'
import { useMetricsStore } from '@/ui/stores/metrics.store'
import NodePerformance from '@/ui/components/NodeList/NodePerformance'
import { getGpuColor, getVramColor } from '@/ui/utils/colors'
import { CHART_COLORS } from '@/ui/constants/colors'

// The expanded panel, rendered for real. The source-level pins in
// memory-meter-surfaces.test.ts read the panel's text — and a mutant that
// re-adds the deleted stand-in text line beside the restored memory row
// survives them, because the figure would simply print twice. This file
// kills that mutant by watching the DOM: the unified adapter's row carries
// its figure exactly once, a genuine gap still prints "no data reported",
// and the host row carries the pair (figures, headroom clause, working-set
// limit line).
function nodeHistory(overrides: Partial<NodeMetricsHistory> = {}): NodeMetricsHistory {
    return {
        gpuUtilization: [],
        gpuVramUsage: [],
        gpuVramUsedBytes: [],
        cpuUtilization: [{ timestamp: 1_000, value: 0 }],
        memoryUsage: [],
        memoryUsedBytes: [],
        memoryAvailableBytes: [],
        ...overrides
    }
}

const unifiedNode: NodeItem = {
    id: 'node-1',
    name: 'unified-host',
    status: 'active',
    ipAddress: '127.0.0.1',
    port: 0,
    allIpAddresses: [],
    os: 'MacOS',
    topology: {
        cpu: { model: 'Apple M2 Max', cores: 10, threads: 10 },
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
        ],
        storage: []
    }
}

// The Apple-silicon frame: the pool's usage and headroom figures, current
// with the one accepted frame (34.3 GB used of 64 GB, 29.7 GB free).
const currentHistory = (): NodeMetricsHistory =>
    nodeHistory({
        memoryUsedBytes: [{ timestamp: 1_000, value: 36829344563 }],
        memoryAvailableBytes: [{ timestamp: 1_000, value: 31890132173 }]
    })

// The same frame plus the unified adapter's used figure: 52828097741 bytes
// is 49.2 GiB — on the macOS host the branch measured, the driver's
// retained-allocation ledger; on a Linux unified host the producer carries
// the host's used figure instead. Current with the one accepted frame.
const ledgerHistory = (overrides: Partial<NodeMetricsHistory> = {}): NodeMetricsHistory =>
    nodeHistory({
        ...currentHistory(),
        gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 52828097741 }] }],
        ...overrides
    })

// The mixed host: the unified adapter first, the discrete second, so a
// palette indexed by the filtered dataset list would shift the discrete
// adapter's colour. The device pool publishes a ceiling; the host pool the
// unified figures.
const mixedNode: NodeItem = {
    ...unifiedNode,
    topology: {
        ...unifiedNode.topology,
        gpus: [
            { id: 'gpu-0', name: 'Apple M2 Max', vramTotal: 68719476736, poolId: 'host' },
            { id: 'gpu-1', name: 'Discrete GPU', vramTotal: 25757220864, poolId: 'device:1' }
        ],
        pools: [
            {
                id: 'host',
                kind: 'unified',
                totalBytes: 68719476736,
                usedBytes: 36829344563,
                availableBytes: undefined,
                gpuBudgetBytes: 60129542144
            },
            {
                id: 'device:1',
                kind: 'device',
                totalBytes: 25757220864,
                usedBytes: undefined,
                availableBytes: undefined,
                gpuBudgetBytes: 0
            }
        ]
    }
}

// The Linux unified shape: a Grace-Blackwell-class host whose adapter gets
// [N/A] from nvidia-smi, so it publishes no vram_bytes and the producer
// carries the host's used figure as the adapter's (nvpair-node-info main.go:
// one figure, one provenance). Same pool kind as the macOS fixtures,
// different figure provenance — and the renderer has no OS field to tell
// the two apart.
const linuxUnifiedNode: NodeItem = {
    ...unifiedNode,
    os: 'Linux',
    topology: {
        ...unifiedNode.topology,
        gpus: [{ id: 'gpu-0', name: 'GB200', vramTotal: 0, poolId: 'host' }],
        pools: [
            {
                id: 'host',
                kind: 'unified',
                totalBytes: 68719476736,
                usedBytes: 36829344563,
                availableBytes: undefined,
                gpuBudgetBytes: 0
            }
        ]
    }
}

// The chart frame: every series carries points, so every dataset the panel
// builds draws a path. The unified adapter's VRAM series carries the ledger
// figure — on Apple silicon the bridge plots ledger ÷ budget
// (service-bridge/modular-state.ts toMetrics), the ~88 % idle-host reading
// this branch exists to stop presenting.
const chartHistory = (overrides: Partial<NodeMetricsHistory> = {}): NodeMetricsHistory =>
    nodeHistory({
        ...currentHistory(),
        gpuUtilization: [
            {
                id: 'gpu-0',
                data: [
                    { timestamp: 1_000, value: 12 },
                    { timestamp: 1_000, value: 18 }
                ]
            },
            {
                id: 'gpu-1',
                data: [
                    { timestamp: 1_000, value: 40 },
                    { timestamp: 1_000, value: 44 }
                ]
            }
        ],
        gpuVramUsage: [
            {
                id: 'gpu-0',
                data: [
                    { timestamp: 1_000, value: 88 },
                    { timestamp: 1_000, value: 88 }
                ]
            },
            {
                id: 'gpu-1',
                data: [
                    { timestamp: 1_000, value: 33 },
                    { timestamp: 1_000, value: 33 }
                ]
            }
        ],
        // The RAM series needs a point too, so every dataset the panel
        // builds draws a path and the count below is the whole chart.
        memoryUsage: [{ timestamp: 1_000, value: 53.6 }],
        ...overrides
    })

let root: Root

beforeEach(() => {
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
    // SvgLineChart constructs a ResizeObserver on mount; jsdom has none.
    vi.stubGlobal(
        'ResizeObserver',
        class implements ResizeObserver {
            observe = vi.fn<ResizeObserver['observe']>()
            unobserve = vi.fn<ResizeObserver['unobserve']>()
            disconnect = vi.fn<ResizeObserver['disconnect']>()
        }
    )
    root = createRoot(document.body.appendChild(document.createElement('div')))
})

afterEach(async () => {
    await act(() => root.unmount())
    document.body.replaceChildren()
    useMetricsStore.setState({ nodeMetrics: new Map() })
    vi.unstubAllGlobals()
})

async function renderPanel(
    node: NodeItem,
    history: NodeMetricsHistory = currentHistory()
): Promise<HTMLElement> {
    await act(() => {
        useMetricsStore.setState({ nodeMetrics: new Map([[node.id, history]]) })
    })
    await act(() => root.render(createElement(NodePerformance, { node })))
    const container = document.body.firstElementChild
    if (!(container instanceof HTMLElement)) throw new Error('the panel rendered nothing')
    return container
}

// The panel for a node the store has never reported: no history entry at all,
// so the dataset list is empty and the chart carries nothing under any key.
async function renderPanelWithoutMetrics(node: NodeItem): Promise<HTMLElement> {
    await act(() => root.render(createElement(NodePerformance, { node })))
    const container = document.body.firstElementChild
    if (!(container instanceof HTMLElement)) throw new Error('the panel rendered nothing')
    return container
}

const phraseCount = (container: HTMLElement, phrase: string): number =>
    (container.textContent ?? '').split(phrase).length - 1

// The unified tag is a span whose text is exactly "unified". The tooltip
// copy renders beside it in the DOM and carries the word inside its
// sentences, so a phrase count would over-count — the tag is counted by
// exact span text, the same mechanism the legend tests use.
const tagCount = (container: HTMLElement): number =>
    Array.from(container.querySelectorAll('span')).filter(
        span => (span.textContent ?? '') === 'unified'
    ).length

// The chart's path groups: SvgLineChart wraps each dataset's line in a `g`
// whose opacity says whether the current selection shows it. A selection
// that names a key no dataset carries dims every group to 0.08 — the
// visible signature of a phantom solo, and what a memory-row click must
// never be able to produce.
const groupOpacities = (container: HTMLElement): string[] =>
    Array.from(container.querySelectorAll('svg g'))
        .filter((g): g is SVGElement => g instanceof SVGElement)
        .map(g => g.style.opacity)

// The GPU block's row stack: the element holding the utilization row and
// the memory row side by side.
function rowStackOf(container: HTMLElement, hardwareName: string): HTMLElement {
    const block = layoutParentOf(container, hardwareName)
    const rowStack = Array.from(block.children).find(
        child => child instanceof HTMLElement && (child.textContent ?? '').includes('Usage')
    )
    if (!(rowStack instanceof HTMLElement)) throw new Error(`no row stack for "${hardwareName}"`)
    return rowStack
}

// The adapter's memory row: the utilization row's sibling in the GPU
// block's row stack — the element the panel hands onClick to, exactly when
// the chart carries a dataset under the adapter's `vram-<id>` key.
function memoryRowOf(container: HTMLElement, hardwareName: string, phrase: string): HTMLElement {
    const row = Array.from(rowStackOf(container, hardwareName).children).find(
        child => child instanceof HTMLElement && (child.textContent ?? '').includes(phrase)
    )
    if (!(row instanceof HTMLElement)) throw new Error(`no memory row carrying "${phrase}"`)
    return row
}

// The row's own dimming: MemoryMeterRow applies `dimmed` to its inner
// container, so a dimmed row carries an element at opacity 0.5. The
// chart's group opacities cannot see this — it is the row's half of the
// rule.
// The row stack's utilization line: the memory row's sibling, always
// clickable, so it is the row a test clicks to put a solo in place.
function usageRowOf(container: HTMLElement, hardwareName: string): HTMLElement {
    const row = Array.from(rowStackOf(container, hardwareName).children).find(
        child => child instanceof HTMLElement && (child.textContent ?? '').includes('Usage')
    )
    if (!(row instanceof HTMLElement)) throw new Error(`no usage row for "${hardwareName}"`)
    return row
}

// The panel's legend column, whose last child is the host block: the hardware
// blocks come first, then CPU, then the host pair.
function legendColumn(container: HTMLElement): HTMLElement {
    const column = container.querySelector('div.w-50')
    if (!(column instanceof HTMLElement)) throw new Error('no legend column')
    return column
}

// The host memory row: the element the panel hands `onClick`, the dimming,
// and the dot to. Located structurally rather than by label, because a host
// row with no meter prints the same "no data reported" an adapter row prints.
// It is the last child of the column's last group, and that group is the CPU
// block and the row together: the row has no semibold name of its own, so it
// sits on the panel's row rhythm rather than at the gap that separates
// hardware blocks. Walking to the group's *first* child would hand back the
// CPU block — clickable, dotted, and dimmable on its own account, so every
// claim below about the row's affordances would be read off the wrong element.
function hostRowOf(container: HTMLElement): HTMLElement {
    const group = legendColumn(container).lastElementChild
    if (!(group instanceof HTMLElement)) throw new Error('no CPU and memory group')
    const row = group.lastElementChild
    if (!(row instanceof HTMLElement)) throw new Error('no host memory row')
    return row
}

// The panel's dots, counted on the legend tests' mechanism: every dot is a
// div whose inline style carries a border-radius.
const dotCount = (scope: HTMLElement): number =>
    scope.querySelectorAll('div[style*="border-radius"]').length

const rowIsDimmed = (row: HTMLElement): boolean =>
    Array.from(row.querySelectorAll('*')).some(
        el => el instanceof HTMLElement && el.style.opacity === '0.5'
    )

async function clickElement(element: HTMLElement): Promise<void> {
    await act(() => {
        element.dispatchEvent(new MouseEvent('click', { bubbles: true }))
    })
}

// Climb out of a row's own containers (every Flex in these rows carries its
// own gap) to the layout parent that spaces it from its siblings — the same
// probe node-chart-legend.test.ts uses.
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

describe('NodePerformance memory rows', () => {
    it('renders the unified adapter memory row and the host pair in one block', async () => {
        const container = await renderPanel(unifiedNode, ledgerHistory())

        // The adapter's block holds its usage line and the memory row beside
        // it — the row prints what the node reports, never a reconstruction.
        expect(layoutParentOf(container, 'Usage').children).toHaveLength(2)
        // The row carries the figure the GPU holds of the pool over the
        // pool's published budget, and the host row below it carries the
        // pool's own figures: two descriptions of one pool in one column,
        // never added, and no third figure to reconcile them against. The
        // GPU row's denominator is already the pool's published budget, so a
        // limit line under the host row would print that figure twice and a
        // headroom clause would print the pool's bound as the GPU's.
        expect(phraseCount(container, '49.2 GB / 56 GB')).toBe(1)
        expect(phraseCount(container, '34.3 GB / 64 GB')).toBe(1)
        expect(phraseCount(container, 'free for a model')).toBe(0)
        expect(phraseCount(container, 'GPU limit')).toBe(0)
    })

    it('keeps reporting a genuine gap when a discrete adapter publishes no ceiling', async () => {
        // The counter-case the legend tests keep: suppression keyed off a
        // missing meter would silence this row and fail here, while the
        // published-classification keying renders it — a true claim about a
        // real gap.
        const noCeilingNode: NodeItem = {
            ...unifiedNode,
            topology: {
                ...unifiedNode.topology,
                gpus: [{ id: 'gpu-0', name: 'Discrete GPU', vramTotal: 0, poolId: 'device:0' }],
                pools: [
                    {
                        id: 'device:0',
                        kind: 'device',
                        totalBytes: 0,
                        usedBytes: undefined,
                        availableBytes: undefined,
                        gpuBudgetBytes: 0
                    }
                ]
            }
        }

        const container = await renderPanel(noCeilingNode)

        expect(phraseCount(container, 'no data reported')).toBe(1)
    })

    it('prints no data reported on the adapter row when its figure is absent or stale', async () => {
        // No series at all: the row reports the measure as absent — a true
        // claim about a real gap, never `0 / 56 GB`, never `--`, never a
        // reserved slot.
        const container = await renderPanel(unifiedNode)
        expect(phraseCount(container, 'no data reported')).toBe(1)
        expect(container.textContent ?? '').not.toContain('--')

        // A stale figure is absence too: the meter reads the figure
        // current-or-absent against the frame clock, and the row follows.
        const stale = await renderPanel(
            unifiedNode,
            ledgerHistory({
                gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 900, value: 52828097741 }] }]
            })
        )
        expect(phraseCount(stale, 'no data reported')).toBe(1)
        expect(stale.textContent ?? '').not.toContain('--')
    })

    it('prints the unified figure exactly once — the row carries it, nothing else does', async () => {
        // The stand-in text line is gone with the row's return: the figure
        // the adapter publishes prints once, inside the row's pair. A
        // re-added line would print the same bytes a second time and this
        // count becomes 2 — the duplicate the two-surfaces split once
        // threatened to ship.
        const container = await renderPanel(unifiedNode, ledgerHistory())
        expect(phraseCount(container, '49.2 GB')).toBe(1)
    })
})

describe('NodePerformance unified row tooltip and tag', () => {
    it('tooltips the unified GPU row as the GPU surface, on both platform shapes', async () => {
        // The macOS shape: the adapter publishes its own budget and its
        // figure is the driver's retained-allocation ledger. The Linux
        // shape: no vram_bytes at all, the figure carried as the host's.
        // The renderer cannot tell the two apart — the provenance flags are
        // `json:"-"` on the wire — so both rows render the same sentence
        // form, and the mechanism stays named as conditionals inside it.
        const macos = await renderPanel(unifiedNode, ledgerHistory())
        const macosBlock = layoutParentOf(macos, 'Apple M2 Max')
        expect(phraseCount(macosBlock, 'This figure is what the GPU holds of that pool')).toBe(1)
        // The GPU sentence never borrows the OS sentence: the OS sentence
        // describes the pool's own figure and would misdescribe this row.
        expect(phraseCount(macosBlock, 'This figure is what this OS counts as used')).toBe(0)
        // The mechanism appears only inside sentences that name their
        // platform before claiming anything.
        expect(phraseCount(macosBlock, 'On macOS it counts memory the driver holds')).toBe(1)
        expect(phraseCount(macosBlock, 'On a Linux unified host the producer publishes')).toBe(1)
        // The host row keeps the system sentence — one each, never crossed.
        expect(phraseCount(macos, 'This figure is what this OS counts as used')).toBe(1)
        expect(phraseCount(macos, 'what the GPU holds')).toBe(1)

        const linux = await renderPanel(
            linuxUnifiedNode,
            ledgerHistory({
                // The adapter's used series carries the host's used figure:
                // one figure, one provenance. 36829344563 is 34.3 GiB.
                gpuVramUsedBytes: [{ id: 'gpu-0', data: [{ timestamp: 1_000, value: 36829344563 }] }]
            })
        )
        const linuxBlock = layoutParentOf(linux, 'GB200')
        expect(phraseCount(linuxBlock, 'This figure is what the GPU holds of that pool')).toBe(1)
        expect(phraseCount(linuxBlock, 'This figure is what this OS counts as used')).toBe(0)
        // On the Linux shape the adapter's figure is the host's used figure:
        // the GPU row and the host pair print the same number, and the
        // tooltip says why both rows read it.
        expect(phraseCount(linux, '34.3 GB / 64 GB')).toBe(2)
    })

    it('tags a unified GPU row with the surface its meter actually carries', async () => {
        // The shape Task 7 proved impossible — a meter with `unified` true
        // AND a gpuId set — renders: the row carries exactly one tag, and
        // the tag's tooltip is the GPU sentence keyed off the meter's own
        // gpuId, never the system sentence.
        const container = await renderPanel(unifiedNode, ledgerHistory())
        const gpuBlock = layoutParentOf(container, 'Apple M2 Max')
        expect(tagCount(gpuBlock)).toBe(1)
        expect(phraseCount(gpuBlock, 'This figure is what the GPU holds of that pool')).toBe(1)
        expect(phraseCount(gpuBlock, 'This figure is what this OS counts as used')).toBe(0)
    })
})

describe('NodePerformance memory row clickability', () => {
    // One rule, every memory row: a row is clickable, dotted, and dimmable
    // exactly when the dataset list carries an entry under its key —
    // `vram-<id>` for an adapter, `memory` for the host. The condition is
    // derived from the dataset list — the one source of truth for what the
    // chart carries — never re-derived from the platform classification or
    // the meter's presence.
    it('leaves a unified adapter memory row unclickable — the chart carries no series to solo', async () => {
        const container = await renderPanel(unifiedNode, ledgerHistory())
        const row = memoryRowOf(container, 'Apple M2 Max', '49.2 GB / 56 GB')

        // No pointer affordance: the row is not the chart's control.
        expect(row.className).not.toContain('cursor-pointer')
        // And a click dispatched at it leaves the selection untouched: no
        // path group dims, because no phantom `vram-` selection is made.
        expect(groupOpacities(container)).not.toContain('0.08')
        await clickElement(row)
        expect(groupOpacities(container)).not.toContain('0.08')
    })

    it('solos the discrete adapter VRAM series when its memory row is clicked', async () => {
        // The behavior that works today, pinned so the fix cannot
        // silently disable the only clickable memory row that has a series
        // to solo: the dataset exists, so the row carries the affordance,
        // and the click solos that series and nothing else.
        const container = await renderPanel(
            mixedNode,
            chartHistory({
                gpuVramUsedBytes: [{ id: 'gpu-1', data: [{ timestamp: 1_000, value: 8589934592 }] }]
            })
        )
        const row = memoryRowOf(container, 'Discrete GPU', '8 GB / 24 GB')
        expect(row.className).toContain('cursor-pointer')
        expect(groupOpacities(container)).not.toContain('0.08')

        await clickElement(row)

        // Exactly one path stays lit — the discrete adapter's VRAM series —
        // and the other four datasets dim away.
        const opacities = groupOpacities(container)
        expect(opacities.filter(opacity => opacity === '1')).toHaveLength(1)
        expect(opacities.filter(opacity => opacity === '0.08')).toHaveLength(4)

        // The row's own dimming, observed: with another series soloed, the
        // memory row carries the dimmed opacity of its own — the `dimmed`
        // half of the rule, which the chart's group opacities cannot see.
        const usageRow = Array.from(rowStackOf(container, 'Discrete GPU').children).find(
            child => child instanceof HTMLElement && (child.textContent ?? '').includes('Usage')
        )
        if (!(usageRow instanceof HTMLElement)) throw new Error('no usage row to click')
        await clickElement(usageRow)
        expect(rowIsDimmed(row)).toBe(true)
    })

    it('leaves a device-pool adapter with a figure but no trend series unclickable', async () => {
        // The shape where the forbidden derivations disagree with the
        // truth, and the only fixture that can tell the rule's form apart
        // from a disguise: the adapter publishes a current byte figure — so
        // a meter exists — and its pool is a device pool — so a platform
        // check would call it clickable — while its `gpuVramUsage` series
        // never arrived, so the chart draws no dataset and the row offers
        // no solo. Each single substitution dies on one of the cases above;
        // their conjunction survives both unless this case renders.
        const container = await renderPanel(
            mixedNode,
            chartHistory({
                gpuVramUsage: [],
                gpuVramUsedBytes: [{ id: 'gpu-1', data: [{ timestamp: 1_000, value: 8589934592 }] }]
            })
        )
        const row = memoryRowOf(container, 'Discrete GPU', '8 GB / 24 GB')

        // The row prints the figure the node published — the meter is real.
        expect(row.className).not.toContain('cursor-pointer')
        await clickElement(row)
        expect(groupOpacities(container)).not.toContain('0.08')
    })

    it('draws the row dot exactly where the chart draws something for the row', async () => {
        // The dot's contract is "something is drawn for this row": on the
        // card that is a ring, on the panel it is the dataset. A unified
        // adapter's row and a discrete row whose series never arrived draw
        // no dot — the panel must not claim a series it never charts —
        // while the discrete adapter with a series keeps its.
        const mixed = await renderPanel(
            mixedNode,
            chartHistory({
                gpuVramUsedBytes: [{ id: 'gpu-1', data: [{ timestamp: 1_000, value: 8589934592 }] }]
            })
        )
        expect(dotCount(layoutParentOf(mixed, 'Apple M2 Max'))).toBe(0)
        expect(dotCount(layoutParentOf(mixed, 'Discrete GPU'))).toBe(1)
    })

    it('leaves a discrete adapter row unclickable when its series never arrived', async () => {
        // The pre-existing half of the defect, closed by the same rule: the
        // dataset loop skips an adapter whose VRAM series never arrived, so
        // its row offers no affordance and its click cannot empty the chart.
        // Platform is not the rule here — this adapter is on a device pool,
        // the one platform whose rows the classification would make
        // clickable.
        const container = await renderPanel(mixedNode, chartHistory({ gpuVramUsage: [] }))
        const row = memoryRowOf(container, 'Discrete GPU', 'no data reported')

        expect(row.className).not.toContain('cursor-pointer')
        await clickElement(row)
        expect(groupOpacities(container)).not.toContain('0.08')
    })

    it('leaves the host row undotted and unclickable when the node reports no metrics', async () => {
        // The same rule, the row the guard left out: with no metrics the
        // dataset list is empty, so the chart carries nothing under `memory`
        // and the host row must claim no series — no dot, no pointer, and no
        // click. Its figure may well print (the pool's published usage is a
        // real figure), which is exactly why the meter is not the test.
        const container = await renderPanelWithoutMetrics(unifiedNode)
        const row = hostRowOf(container)

        expect(dotCount(row)).toBe(0)
        expect(row.className).not.toContain('cursor-pointer')

        // A click leaves the selection untouched. Nothing on this chart can
        // dim, so the selection is read off the sibling rows: a `memory`
        // solo would dim the adapter's utilization row to 0.5.
        const usageRow = usageRowOf(container, 'Apple M2 Max')
        expect(rowIsDimmed(usageRow)).toBe(false)
        await clickElement(row)
        expect(rowIsDimmed(usageRow)).toBe(false)
        expect(groupOpacities(container)).not.toContain('0.08')
    })

    it('keeps the host row dotted and clickable while its memory dataset is on the chart', async () => {
        // The other side of the guard, as Task 4 read it live: on a reporting
        // host the row keeps its dot and its click. The RAM dataset exists,
        // so the click solos it — one path lit, the other four dimmed — and
        // the row's own dimming follows the same selection.
        const container = await renderPanel(
            mixedNode,
            chartHistory({
                gpuVramUsedBytes: [{ id: 'gpu-1', data: [{ timestamp: 1_000, value: 8589934592 }] }]
            })
        )
        const row = hostRowOf(container)
        expect(phraseCount(row, '34.3 GB / 64 GB')).toBe(1)
        expect(dotCount(row)).toBe(1)
        expect(row.className).toContain('cursor-pointer')

        await clickElement(row)

        const opacities = groupOpacities(container)
        expect(opacities.filter(opacity => opacity === '1')).toHaveLength(1)
        expect(opacities.filter(opacity => opacity === '0.08')).toHaveLength(4)
        // The soloed row keeps its own opacity while another row's dims.
        expect(rowIsDimmed(row)).toBe(false)
        expect(rowIsDimmed(usageRowOf(container, 'Discrete GPU'))).toBe(true)

        // And the host row's own dimming, observed the other way round: solo
        // a different series and the host block takes the dimmed opacity,
        // because its series is the one no longer shown.
        await clickElement(usageRowOf(container, 'Discrete GPU'))
        expect(rowIsDimmed(row)).toBe(true)
    })

    it('keeps the host row dotted and clickable where its dataset exists but its meter does not', async () => {
        // The shape that tells the rule apart from a meter-derived disguise:
        // the host publishes no usage figure at all, so no host meter exists
        // and the row truthfully prints "no data reported" — while the RAM
        // percentage series is on the chart, so the row is the chart's
        // control for it and keeps the dot, the affordance, and the click.
        const noHostFigureNode: NodeItem = {
            ...unifiedNode,
            topology: {
                ...unifiedNode.topology,
                pools: [{ ...unifiedNode.topology.pools[0], usedBytes: undefined }]
            }
        }
        const container = await renderPanel(noHostFigureNode, chartHistory({ memoryUsedBytes: [] }))
        const row = hostRowOf(container)

        expect(phraseCount(row, 'no data reported')).toBe(1)
        expect(dotCount(row)).toBe(1)
        expect(row.className).toContain('cursor-pointer')

        await clickElement(row)

        // Two utilization series, CPU, and RAM are on this chart; the RAM
        // solo lights exactly one and dims the other three.
        const opacities = groupOpacities(container)
        expect(opacities.filter(opacity => opacity === '1')).toHaveLength(1)
        expect(opacities.filter(opacity => opacity === '0.08')).toHaveLength(3)
    })

    it('leaves an unmeasurable adapter with a figure but a point-less series undotted and unclickable', async () => {
        // What unmeasurable hardware actually produces, end to end: the
        // bridge publishes `value: undefined` for an adapter with no
        // `vramUsedBytes` (service-bridge/modular-state.ts toMetrics), the
        // store's `createPrefillFor` turns that into `[]`, and `pushMetric`
        // refuses every later `undefined` — so the `vram-<id>` entry exists
        // forever with no points, and the chart can draw no line from it.
        // The adapter still publishes a current byte figure, so its row
        // truthfully prints the pair: printing a figure and offering a solo
        // are two different claims, and only the drawable series licenses
        // the second.
        const container = await renderPanel(
            mixedNode,
            chartHistory({
                gpuVramUsage: [{ id: 'gpu-1', data: [] }],
                gpuVramUsedBytes: [{ id: 'gpu-1', data: [{ timestamp: 1_000, value: 8589934592 }] }]
            })
        )
        const row = memoryRowOf(container, 'Discrete GPU', '8 GB / 24 GB')

        // The figure prints — the asymmetry is the point of the case.
        expect(phraseCount(row, '8 GB / 24 GB')).toBe(1)
        // And the row claims no series the chart cannot draw — including the
        // third half of the rule. Soloing a series that *is* drawn must leave
        // this row at full opacity: a row with nothing to solo has no series to
        // hide, so dimming it would answer a selection it never offered. Without
        // this, dropping the drawable-series gate from `dimmed` is invisible.
        expect(dotCount(row)).toBe(0)
        expect(row.className).not.toContain('cursor-pointer')

        await clickElement(row)
        expect(groupOpacities(container)).not.toContain('0.08')

        await clickElement(hostRowOf(container))
        expect(groupOpacities(container)).toContain('0.08')
        expect(rowIsDimmed(row)).toBe(false)
    })

    it('leaves a host row undotted and unclickable when its memory series carries no points', async () => {
        // The host half of the same shape: the pool publishes its usage, so
        // the row prints the pair, while the RAM percentage series holds no
        // point at all — the node publishes `memory_usage` as absent, and the
        // store keeps the series empty rather than fabricating zeros. The
        // entry is on the dataset list with nothing in it, so the row gets no
        // dot, no pointer, and no solo.
        const container = await renderPanel(
            mixedNode,
            chartHistory({ memoryUsedBytes: [], memoryUsage: [] })
        )
        const row = hostRowOf(container)

        expect(phraseCount(row, '34.3 GB / 64 GB')).toBe(1)
        expect(dotCount(row)).toBe(0)
        expect(row.className).not.toContain('cursor-pointer')

        await clickElement(row)
        expect(groupOpacities(container)).not.toContain('0.08')

        // And it stays at full opacity when a series that *is* drawn gets
        // soloed: the host row has no RAM line to hide, so it must not answer
        // a selection it cannot offer. This is the host half of the same gate.
        await clickElement(usageRowOf(container, 'Discrete GPU'))
        expect(groupOpacities(container)).toContain('0.08')
        expect(rowIsDimmed(row)).toBe(false)
    })
})

describe('NodePerformance chart datasets and rhythm', () => {
    // One path per drawn dataset: SvgLineChart strokes each dataset's line
    // and fills its area without a stroke attribute.
    const strokedColors = (container: HTMLElement): string[] =>
        Array.from(container.querySelectorAll('svg path[stroke]'))
            .map(path => path.getAttribute('stroke') ?? '')
            .sort()

    it('builds no VRAM dataset for a unified adapter, and keeps the discrete one at its own palette index', async () => {
        // The defect this kills: the unified adapter's `gpuVramUsage` series
        // is a percentage over a ceiling that may not exist — on Apple
        // silicon the bridge plots the driver's ledger ÷ budget
        // (modular-state.ts toMetrics), the ~88 % idle-host reading, and on
        // Linux unified the adapter publishes no ceiling so the same path
        // keeps a flat 0. A percentage of the adapter's figure is the one
        // form it may never take, so the dataset is never built — not built
        // and hidden.
        const container = await renderPanel(mixedNode, chartHistory())

        // Exactly five paths: both utilisation series, CPU, RAM, and the
        // discrete adapter's VRAM at its own topology index. A unified
        // dataset — built and merely hidden, or reindexed to the palette's
        // first slot — changes this set.
        const expected = [
            getGpuColor(0),
            getGpuColor(1),
            CHART_COLORS.CPU,
            CHART_COLORS.MEMORY,
            getVramColor(1)
        ].sort()
        expect(strokedColors(container)).toEqual(expected)
        // The ledger-derived series contributes no path in any colour.
        expect(strokedColors(container)).not.toContain(getVramColor(0))
        // The discrete adapter's colour is its own index's, never a
        // reindexed one — the same colour whether or not the unified
        // adapter's series carries points.
        const noUnifiedSeries = await renderPanel(
            mixedNode,
            chartHistory({
                gpuVramUsage: [
                    {
                        id: 'gpu-1',
                        data: [
                            { timestamp: 1_000, value: 33 },
                            { timestamp: 1_000, value: 33 }
                        ]
                    }
                ]
            })
        )
        expect(strokedColors(noUnifiedSeries)).toEqual(expected)
    })

    it('draws nothing for an adapter with no series', async () => {
        // The direct pin the missing-series skip has always lacked: with no
        // gpuVramUsage series at all, neither adapter builds a VRAM dataset
        // and the chart draws only the utilisation series, CPU, and RAM.
        // Removing the skip would throw here — reading `.data` of
        // undefined — and this makes the skip's contract explicit instead
        // of incidental.
        const container = await renderPanel(mixedNode, chartHistory({ gpuVramUsage: [] }))

        const expected = [
            getGpuColor(0),
            getGpuColor(1),
            CHART_COLORS.CPU,
            CHART_COLORS.MEMORY
        ].sort()
        expect(strokedColors(container)).toEqual(expected)
    })

    it('spaces the host memory row from the CPU line exactly as a GPU row sits from its usage line', async () => {
        // The two memory rows must read as the same kind of thing. A GPU's
        // memory row sits at the panel's row rhythm beneath its usage line;
        // the host row sits beneath the CPU line, and the distance has to be
        // the same token — at the gap between hardware blocks it reads as an
        // orphaned block whose name line went missing, which is what a
        // reader reported before it was grouped with the CPU block. Wrapping
        // the row in a `Stack gap="1"` of its own would satisfy a naive
        // probe and change nothing: a gap only spaces a container's children
        // from each other, so the wrapper must hold both rows.
        const container = await renderPanel(unifiedNode)

        const hostStack = layoutParentOf(container, 'Memory')
        expect(hostStack.className).toContain('nv-primitive--gap-1')
        expect(hostStack.className).not.toMatch(/nv-primitive--gap-[34]/)
        // The stack is the column's last group, and it holds two rows: the
        // CPU block and the memory row. A wrapper around the row alone would
        // be a one-child stack — gap-1, and useless.
        expect(hostStack).toBe(legendColumn(container).lastElementChild)
        expect(hostStack.children).toHaveLength(2)
        expect(hostStack.textContent).toContain('34.3 GB / 64 GB')

        const gpuStack = rowStackOf(container, 'Apple M2 Max')
        expect(gpuStack.className).toContain('nv-primitive--gap-1')
        // Same rhythm, not merely both gap-ish: the identical token.
        expect(hostStack.className.match(/nv-primitive--gap-\d/)?.[0]).toBe(
            gpuStack.className.match(/nv-primitive--gap-\d/)?.[0]
        )
    })
})
