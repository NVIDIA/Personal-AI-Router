// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { RadialMetric } from '@/ui/components/GpuRadialChartSvg'

/**
 * Reconcile the radial chart's in-flight animation values with the rings
 * currently drawn.
 *
 * The in-flight state is keyed by ring id, never by position: rings are
 * inserted and withdrawn mid-session (a VRAM ring appears when the first
 * figure arrives, a lost meter withdraws it), and an array indexed by position
 * would let a surviving ring inherit the departed neighbour its index used to
 * hold. A ring with no history starts at its own value; a departed ring's
 * entry is pruned so no later ring can pick its value up.
 */
export function syncAnimatedRings(metrics: RadialMetric[], current: Map<string, number>): void {
    const live = new Set<string>()
    for (const metric of metrics) {
        live.add(metric.id)
        if (!current.has(metric.id)) current.set(metric.id, metric.value)
    }
    for (const id of Array.from(current.keys())) {
        if (!live.has(id)) current.delete(id)
    }
}
