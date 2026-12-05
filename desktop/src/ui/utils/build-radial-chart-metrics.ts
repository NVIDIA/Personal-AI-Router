// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { NodeItem } from '@/shared/types/nodes'
import type { RadialMetric } from '@/ui/components/GpuRadialChartSvg'
import type { NodeMetricsHistory } from '@/ui/stores/metrics.store'
import type { PerformanceMetric } from '@/ui/types/types'
import { CHART_COLORS } from '@/ui/constants/colors'
import { getGpuColor, getVramColor } from '@/ui/utils/colors'
import { hasInferenceReadyGpu, isGpuInferenceReady } from '@/ui/utils/gpu-inference'
import { latestMetricValue } from '@/ui/utils/metric-value'

// A ring has no way to distinguish an unmeasured device from an idle one: both
// draw an empty arc. The numbers beside the rings are where that difference is
// shown, so this is the one place an absent reading is folded to zero, and the
// chart component itself never interprets the value it is handed.
function ringValue(data: PerformanceMetric[]): number {
    return latestMetricValue(data) ?? 0
}

export function buildRadialChartMetrics(
    topology: NodeItem['topology'],
    nodeMetrics: NodeMetricsHistory | undefined,
    // Show only the GPUs the backend marks inference-ready (or all GPUs when it
    // reports no readiness list); see gpu-inference.ts. A node with no
    // inference-ready GPU falls through to the CPU + RAM rings below.
    hasGpu = hasInferenceReadyGpu(topology)
): RadialMetric[] {
    if (!hasGpu) {
        return [
            {
                value: ringValue(nodeMetrics?.cpuUtilization ?? []),
                color: CHART_COLORS.CPU,
                shown: true
            },
            {
                value: ringValue(nodeMetrics?.memoryUsage ?? []),
                color: CHART_COLORS.MEMORY,
                shown: true
            }
        ]
    }

    // Keep the original GPU index (metrics arrays and colors are keyed
    // positionally to topology.gpus) but omit the rings for any GPU the backend
    // did not mark inference-ready (when it sends a readiness list).
    return topology.gpus.flatMap((gpu, gpuIdx) => {
        if (!isGpuInferenceReady(gpu, topology.inferenceHardwareIds)) return []
        const gpuUtil = nodeMetrics?.gpuUtilization[gpuIdx]
        const gpuVram = nodeMetrics?.gpuVramUsage[gpuIdx]
        return [
            {
                value: ringValue(gpuUtil?.data ?? []),
                color: getGpuColor(gpuIdx),
                shown: true
            },
            {
                value: ringValue(gpuVram?.data ?? []),
                color: getVramColor(gpuIdx),
                shown: true
            }
        ]
    })
}
