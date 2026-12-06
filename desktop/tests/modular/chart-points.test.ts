// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest'
import type { PerformanceMetric } from '@/ui/types/types'
import { CHART_PADDING, metricPlotSegments } from '@/ui/utils/chart-points'

// The chart is the last place a metric the node never measured could still be
// drawn as a claim, because a line has to go somewhere. A GPU with no readings
// must produce no line, not a flat one against the axis.
describe('chart series coordinates', () => {
    const geometry = {
        chartW: 200,
        chartH: 100,
        windowSize: 4,
        seriesLength: 4,
        yAxisMax: 100
    }
    const series = (...values: (number | undefined)[]): PerformanceMetric[] =>
        values.map((value, index) => ({ timestamp: 1_000 + index * 1_000, value }))
    const window = (size: number) => ({ ...geometry, windowSize: size, seriesLength: size })
    const allPoints = (segments: { x: number; y: number }[][]) => segments.flat()

    it('maps the axis to the bottom and top of the plot', () => {
        const [bottom, top] = metricPlotSegments(series(0, 100), window(2))[0]

        expect(bottom).toEqual({ x: CHART_PADDING, y: CHART_PADDING + 100 })
        expect(top).toEqual({ x: CHART_PADDING + 200, y: CHART_PADDING })
    })

    it('plots nothing for a series the node never measured', () => {
        expect(metricPlotSegments(series(undefined, undefined, undefined), geometry)).toEqual([])
    })

    it('plots only the readings that were measured', () => {
        const points = allPoints(metricPlotSegments(series(20, undefined, 40), window(3)))

        expect(points).toHaveLength(2)
    })

    // Smoothing across an unmeasured slot claims the metric changed gradually
    // through time nobody sampled, so each continuous stretch has to be its own
    // segment for the renderer to draw.
    it('draws one segment per continuous stretch of readings', () => {
        const measured = metricPlotSegments(series(20, 30, 40), window(3))
        const gapped = metricPlotSegments(series(20, undefined, 40), window(3))

        expect(measured).toHaveLength(1)
        expect(gapped).toHaveLength(2)
        expect(gapped[0]).toHaveLength(1)
        expect(gapped[1]).toHaveLength(1)
    })

    // Sliding the survivors together would move a measurement to a time it was
    // not taken, and hide that anything is missing at all.
    it('keeps each measured reading at the slot for its time', () => {
        const measured = metricPlotSegments(series(20, 30, 40), window(3))
        const gapped = metricPlotSegments(series(20, undefined, 40), window(3))

        expect(gapped[0][0]).toEqual(measured[0][0])
        expect(gapped[1][0]).toEqual(measured[0][2])
    })

    it('plots only the newest readings that fit the window', () => {
        const points = allPoints(metricPlotSegments(series(10, 20, 30, 40, 50), geometry))

        expect(points).toHaveLength(4)
        expect(points[0].y).toBeCloseTo(CHART_PADDING + 100 - (20 / 100) * 100)
    })
})
