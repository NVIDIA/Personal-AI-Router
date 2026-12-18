// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import MemoryMeterRow from '@/ui/components/NodeList/MemoryMeterRow'
import type { MemoryMeter } from '@/ui/utils/memory-meters'

// What the row itself contributes to a memory line, rendered the way every
// surface renders it: the legend composes it through node-chart-legend.test.ts
// and the panel through node-performance.test.ts — but two rules are about
// THIS component's rendering and no surface test can see them there. An added
// line rides through every surface, so a surface test that only counts what it
// expects would pass on a row that printed an extra sentence; and a filler —
// a `--`, a bare text node like `{headroom ?? '—'}`, or an empty element
// standing in to keep rows aligned — would be a claim the node never made.
// Together they hold the row to one shape: the label and the pair, or the
// report that nothing was measured. Nothing more, including the capacity copy
// this row used to print: the headroom the producer publishes belongs to the
// pool, so a figure for it beside a row whose ceiling may be the GPU's budget
// invites adding and subtracting two measurements of different bounds.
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

// The dot is suppressed so the row's content container holds only the lines
// the meter itself contributes — counting those children is how a
// placeholder element with no visible text would be caught, which
// textContent cannot see.
async function renderRow(meter: MemoryMeter | undefined): Promise<HTMLElement> {
    await act(() =>
        root.render(createElement(MemoryMeterRow, { meter, color: '#66a3ff', showDot: false }))
    )
    const container = document.body.firstElementChild
    if (!(container instanceof HTMLElement)) throw new Error('the row rendered nothing')
    return container
}

// The row's content container: the Flex holding the label, the figure, and
// everything else the meter adds. The label is its direct child.
function contentRowOf(container: HTMLElement): HTMLElement {
    const label = Array.from(container.querySelectorAll('span')).find(
        span => (span.textContent ?? '').trim() === 'Memory'
    )
    if (!label?.parentElement) throw new Error('no memory row rendered')
    return label.parentElement
}

function hostMeter(overrides: Partial<MemoryMeter> = {}): MemoryMeter {
    return {
        id: 'host',
        label: 'Memory',
        usedBytes: 36829344563,
        ceilingBytes: 68719476736,
        unified: false,
        ...overrides
    }
}

describe('MemoryMeterRow figure rendering', () => {
    it('prints the label and the used / ceiling pair, and no copy about free space', async () => {
        const container = await renderRow(hostMeter())

        const row = contentRowOf(container)
        // Full text equality, not phrase absences: any addition — a capacity
        // clause, a filler like `{headroom ?? '—'}` that keeps the child count
        // and passes every `not.toContain` — changes this string.
        expect(row.textContent).toBe('Memory34.3 GB / 64 GB')
        // Label and figure only: a placeholder or an extra line takes a third
        // child even with no visible text.
        expect(row.children).toHaveLength(2)
        // The two sentences this row used to print, named so a reintroduction
        // is a failing test rather than a review note. They are pool figures
        // that do not belong to a row measured against a GPU's budget; the
        // published facts remain on the wire and in the store.
        const text = container.textContent ?? ''
        expect(text).not.toContain('free for a model')
        expect(text).not.toContain('GPU limit')
    })

    it('reports the measure as absent when the node published no ceiling — never `--`, `0 GB`, or a slot', async () => {
        // The row survives the absence of a meter, and what it prints is the
        // absence itself. A reserved slot would keep rows visually aligned and
        // say nothing true; a `0 GB` would say something false.
        const container = await renderRow(undefined)

        const text = container.textContent ?? ''
        expect(text).toContain('no data reported')
        expect(text).not.toContain('--')
        expect(text).not.toContain('0 GB')
        expect(text).not.toContain('/ ')
        expect(text).not.toContain('Memory')
    })
})
