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
 * Screen coordinates for the readings in a chart series, oldest at the left.
 *
 * A reading the node never took gets no coordinates: it has no height to claim.
 * Plotting it against the axis instead draws a metric that was never measured as
 * a confident flat zero line, which is the same fabrication the numeric readouts
 * replace with a dash. The remaining readings keep the x of the index they came
 * from rather than sliding together, so a gap reads as a gap in time.
 */
export function metricPlotPoints(data: PerformanceMetric[], geometry: ChartGeometry): ChartPoint[] {
    const { chartW, chartH, windowSize, seriesLength, yAxisMax } = geometry
    const recent = data.slice(-windowSize)
    const step =
        recent.length > 1
            ? seriesLength >= windowSize
                ? chartW / (windowSize - 1)
                : chartW / (recent.length - 1)
            : 0

    return recent.flatMap((point, index) =>
        point.value === undefined
            ? []
            : [
                  {
                      x: CHART_PADDING + index * step,
                      y:
                          CHART_PADDING +
                          chartH -
                          (Math.min(point.value, yAxisMax) / yAxisMax) * chartH
                  }
              ]
    )
}
