// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { PerformanceMetric } from '@/ui/types/types'

/** Space kept around a chart's plotting area, in CSS pixels. */
export const CHART_PADDING = 4

interface ChartGeometry {
    /** Plotting area, after padding. */
    chartW: number
    chartH: number
    /** How many readings the window holds. */
    windowSize: number
    /** How many readings the series holds in total. */
    seriesLength: number
    /** The value that maps to the top of the plot. */
    yAxisMax: number
}

interface ChartPoint {
    x: number
    y: number
}

/**
 * Screen coordinates for a chart series, oldest at the left, split into one
 * segment per continuous stretch of measured readings.
 *
 * A reading the node never took ends a stretch instead of being skipped inside
 * one. A line drawn straight across that slot would claim the metric changed
 * smoothly through a period nobody measured, and it is the same fabrication the
 * numeric readouts replace with a dash — just harder to notice, because the line
 * looks like data. Each stretch therefore has to be drawn on its own.
 *
 * Readings keep the x of the slot they came from rather than sliding together, so
 * an absent stretch reads as a gap in time at the time it happened.
 */
export function metricPlotSegments(
    data: PerformanceMetric[],
    geometry: ChartGeometry
): ChartPoint[][] {
    const { chartW, chartH, windowSize, seriesLength, yAxisMax } = geometry
    const recent = data.slice(-windowSize)
    const step =
        recent.length > 1
            ? seriesLength >= windowSize
                ? chartW / (windowSize - 1)
                : chartW / (recent.length - 1)
            : 0

    const segments: ChartPoint[][] = []
    let current: ChartPoint[] = []
    for (let index = 0; index < recent.length; index++) {
        const point = recent[index]
        if (point.value === undefined) {
            if (current.length > 0) segments.push(current)
            current = []
            continue
        }
        current.push({
            x: CHART_PADDING + index * step,
            y: CHART_PADDING + chartH - (Math.min(point.value, yAxisMax) / yAxisMax) * chartH
        })
    }
    if (current.length > 0) segments.push(current)
    return segments
}
