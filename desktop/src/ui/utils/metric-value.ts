// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { PerformanceMetric } from '@/ui/types/types'
import { formatBytes } from '@/ui/utils/formatters'

/**
 * Placeholder for a metric nothing reported, matching the em dash the cluster
 * member list and the update settings use for the same case.
 */
const NO_VALUE = '—'

/**
 * Newest reading in a chart history buffer, or nothing when the node has not
 * measured the metric. Returning zero here would answer a question nobody asked:
 * a GPU whose counters are unreachable, and a GPU sitting idle, are different
 * states that a person reads differently.
 */
export function latestMetricValue(data: PerformanceMetric[]): number | undefined {
    if (data.length === 0) return undefined
    return data[data.length - 1].value
}

/**
 * Renders a measured percentage, or the placeholder for one never measured.
 *
 * Whole percentages only, and rounded down deliberately: a load meter that prints
 * 100% for a device measured at 99.6% claims a saturation nobody observed, and
 * that reading is what makes a node look unplaceable. Flooring understates by less
 * than a point and never overstates, so it is applied to CPU as well as GPU even
 * though the CPU readout used to round.
 */
export function formatMetricPercent(value: number | undefined): string {
    if (value === undefined) return NO_VALUE
    return `${Math.floor(value)}%`
}

/**
 * Renders the used share of a fixed total — VRAM and RAM are reported as a
 * percentage of capacity — or the placeholder when that share was never measured.
 */
export function formatBytesAtPercent(value: number | undefined, totalBytes: number): string {
    if (value === undefined) return NO_VALUE
    return formatBytes(totalBytes * (value / 100), 1)
}
