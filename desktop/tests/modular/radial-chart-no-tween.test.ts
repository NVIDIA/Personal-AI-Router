// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import GpuRadialChartSvg, { type RadialMetric } from '@/ui/components/GpuRadialChartSvg'
import { usePerformanceModeStore } from '@/ui/stores/performance-mode.store'

let container: HTMLDivElement
let root: Root

const metric = (value: number): RadialMetric[] => [{ value, color: '#4A90E2', shown: true }]

function renderChart(metrics: RadialMetric[]): void {
    act(() => {
        root.render(createElement(GpuRadialChartSvg, { metrics }))
    })
}

/**
 * Compare markup with the per-root `useId()` gradient identifiers normalized —
 * they differ between roots and say nothing about the drawn values.
 */
const normalize = (html: string): string => html.replace(/glow-[^\s"')]+/g, 'glow-x')

/** Reference rendering of the target value: mounted straight at 80. */
function mountedAt(value: number): string {
    const probe = document.createElement('div')
    document.body.appendChild(probe)
    const probeRoot = createRoot(probe)
    act(() => {
        probeRoot.render(createElement(GpuRadialChartSvg, { metrics: metric(value) }))
    })
    const html = normalize(probe.innerHTML)
    act(() => probeRoot.unmount())
    probe.remove()
    return html
}

beforeEach(() => {
    Object.defineProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT', {
        value: true,
        configurable: true
    })
    container = document.createElement('div')
    document.body.appendChild(container)
    root = createRoot(container)
    usePerformanceModeStore.setState({ enabled: false })
})

afterEach(() => {
    act(() => {
        root.unmount()
    })
    container.remove()
    Reflect.deleteProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT')
    vi.restoreAllMocks()
})

describe('GpuRadialChartSvg tweens in performance mode', () => {
    it('applies new metric values without scheduling a tween when performance mode is on', () => {
        usePerformanceModeStore.setState({ enabled: true })
        const rafSpy = vi.spyOn(globalThis, 'requestAnimationFrame')

        renderChart(metric(10))
        renderChart(metric(80))

        expect(normalize(container.innerHTML)).toBe(mountedAt(80))
        expect(rafSpy).not.toHaveBeenCalled()
    })

    it('keeps tweening when performance mode is off', () => {
        const rafSpy = vi.spyOn(globalThis, 'requestAnimationFrame')

        renderChart(metric(10))
        renderChart(metric(80))

        // The old arc is still on screen: settling happens across frames, not
        // in the render that carried the new metric.
        expect(normalize(container.innerHTML)).toBe(mountedAt(10))
        expect(normalize(container.innerHTML)).not.toBe(mountedAt(80))
        expect(rafSpy).toHaveBeenCalled()
    })
})
