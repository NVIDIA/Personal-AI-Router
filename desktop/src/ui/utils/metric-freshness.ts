// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { NodeMetricsHistory } from '@/ui/stores/metrics.store'
import type { PerformanceMetric } from '@/ui/types/types'

/**
 * A memory figure is current or absent — never frozen-but-true.
 *
 * The store never ages a series that stopped receiving figures: `pushMetric`
 * returns on `undefined` before recording anything, so a counter that breaks
 * upstream — `services/nvpair-node-info/stats_windows.go` skips a per-adapter
 * reading below zero and `stats.go` then replaces the GPU map wholesale, with
 * no carry-forward — leaves the last true figure as the newest point forever.
 * A GPU that was at 4 GiB when its counter broke and has since grown to
 * 20 GiB would otherwise read `4 GB / 24 GB` while its utilisation ring shows
 * 90 % busy, and this is a figure a person makes placement decisions on.
 *
 * The frame clock resolves this without a wall-clock timeout. The store
 * already treats `cpuUtilization`'s newest timestamp as the newest accepted
 * frame (its out-of-order guard reads it), and the bridge always supplies CPU
 * utilization as a number — for utilization that number is a coercion the
 * meters do not refuse, but utilization is outside this rule's scope; what
 * matters here is only that the series advances on every accepted frame. So a
 * memory series' newest point that is not stamped with the clock did not come
 * from the node's latest frame: it is neither true-now nor absent, and surfaces
 * must render it as absence. A figure that comes back resumes rendering on the
 * next frame that carries it, because that frame stamps it with the clock.
 */

/**
 * The node's latest accepted frame, as `cpuUtilization`'s newest timestamp.
 * `undefined` when the store holds no history for the node — before its first
 * frame, and after a clear.
 */
export function latestFrameTimestamp(
    nodeMetrics: NodeMetricsHistory | undefined
): number | undefined {
    const clock = nodeMetrics?.cpuUtilization
    if (!clock || clock.length === 0) return undefined
    return clock[clock.length - 1].timestamp
}

/**
 * The series' newest figure if it came from the node's latest frame, absence
 * otherwise. Every series in a history is stamped with the timestamp of an
 * accepted frame, and the clock is the newest of those, so a point stamped at
 * the clock is from the latest frame and a point stamped earlier is not.
 */
export function currentFigure(
    data: PerformanceMetric[] | undefined,
    frameTimestamp: number | undefined
): number | undefined {
    if (frameTimestamp === undefined || !data || data.length === 0) return undefined
    const newest = data[data.length - 1]
    return newest.timestamp === frameTimestamp ? newest.value : undefined
}
