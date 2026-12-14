// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { NodeItem } from '@/shared/types/nodes'
import type { RadialMetric } from '@/ui/components/GpuRadialChartSvg'
import type { NodeMetricsHistory } from '@/ui/stores/metrics.store'
import { CHART_COLORS } from '@/ui/constants/colors'
import { getGpuColor, getVramColor } from '@/ui/utils/colors'
import { clampPercent } from '@/ui/utils/donut-segment-path'
import { hasInferenceReadyGpu, isGpuInferenceReady } from '@/ui/utils/gpu-inference'
import { currentFigure, latestFrameTimestamp } from '@/ui/utils/metric-freshness'
import { buildRoutingMemoryMeters, type MemoryMeter } from '@/ui/utils/memory-meters'

// Utilization figures only: the memory rings read the meters below.
function getLatest(data: { timestamp: number; value: number }[]): number {
    return data.length === 0 ? 0 : data[data.length - 1].value
}

// A memory ring's fill is its meter's own bytes over that meter's own
// ceiling, clamped at 100 for display only — the meter keeps the true bytes.
// The row beside it prints the same meter, so a ring and its row can never
// measure one pool two ways, and a ring exists exactly where its meter does.
function meterRing(meter: MemoryMeter, color: string, id: string): RadialMetric {
    return {
        id,
        value: clampPercent((meter.usedBytes / meter.ceilingBytes) * 100),
        color,
        shown: true
    }
}

export function buildRadialChartMetrics(
    topology: NodeItem['topology'],
    nodeMetrics: NodeMetricsHistory | undefined,
    // Show only the GPUs the backend marks inference-ready (or all GPUs when it
    // reports no readiness list); see gpu-inference.ts. A node with no
    // inference-ready GPU falls through to the CPU + RAM rings below.
    hasGpu = hasInferenceReadyGpu(topology)
): RadialMetric[] {
    // One builder feeds every memory ring on this surface; the rows read the
    // same builder, keyed by the same ids.
    const meters = buildRoutingMemoryMeters(topology, nodeMetrics)
    const hostMeter = meters.find(meter => meter.id === 'host')
    const frameTimestamp = latestFrameTimestamp(nodeMetrics)

    if (!hasGpu) {
        // The existing MEMORY ring IS the host ring on a GPU-less node:
        // recompute it from the host meter rather than appending a second ring
        // for the same quantity. Falls back to the percent series when the
        // node publishes no host meter — and the fallback is held to the same
        // current-or-absent rule as the byte figures, so a series that stopped
        // receiving figures cannot keep drawing a ring the latest frame no
        // longer reports.
        const rings: RadialMetric[] = [
            {
                id: 'cpu',
                value: nodeMetrics ? getLatest(nodeMetrics.cpuUtilization) : 0,
                color: CHART_COLORS.CPU,
                shown: true
            }
        ]
        if (hostMeter) {
            rings.push(meterRing(hostMeter, CHART_COLORS.MEMORY, 'host'))
        } else {
            const memoryPercent = currentFigure(nodeMetrics?.memoryUsage, frameTimestamp)
            if (memoryPercent !== undefined) {
                rings.push({
                    id: 'memory',
                    value: memoryPercent,
                    color: CHART_COLORS.MEMORY,
                    shown: true
                })
            }
        }
        return rings
    }

    // Keep the original GPU index (the utilization series and the colors are
    // keyed positionally to topology.gpus) but omit the rings for any GPU the
    // backend did not mark inference-ready (when it sends a readiness list).
    const rings = topology.gpus.flatMap((gpu, gpuIdx) => {
        if (!isGpuInferenceReady(gpu, topology.inferenceHardwareIds)) return []
        const gpuUtil = nodeMetrics?.gpuUtilization[gpuIdx]
        const gpuRings: RadialMetric[] = [
            {
                id: gpu.id,
                value: gpuUtil ? getLatest(gpuUtil.data) : 0,
                color: getGpuColor(gpuIdx),
                shown: true
            }
        ]
        // The VRAM ring is the GPU's routing meter — the same measurement the
        // row prints — and it draws iff that meter exists. The meter's ceiling
        // follows the pool's published kind, so the worked example draws: an
        // [N/A] nvidia-smi row gets no capacity of its own (gpu_linux.go) and
        // main.go fills its usage from system memory, so its ring scales
        // against the pool-derived ceiling. An adapter whose pool publishes no
        // capacity at all builds no meter and draws nothing: a 0 % arc would
        // claim an empty pool. The percent series stays for the line chart's
        // history only — the arc is the meter's bytes over the meter's
        // ceiling, never a producer percentage.
        const gpuMeter = meters.find(meter => meter.gpuId === gpu.id)
        if (gpuMeter) {
            gpuRings.push(meterRing(gpuMeter, getVramColor(gpuIdx), `${gpu.id}:memory`))
        }
        return gpuRings
    })

    // Only this branch appends the host ring: it measures the node's memory
    // pool next to the per-GPU rings. Absence is rendered as absence — no host
    // meter means no host ring.
    if (hostMeter) rings.push(meterRing(hostMeter, CHART_COLORS.MEMORY, 'host'))
    return rings
}
