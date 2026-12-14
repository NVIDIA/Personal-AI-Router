// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useCallback, useMemo, useState } from 'react'
import { Flex, Stack, Text } from '@nvidia/foundations-react-core'
import SvgLineChart, { type MetricDataset } from '@/ui/components/SvgLineChart'
import type { NodeItem } from '@/shared/types/nodes'
import { useMetricsStore } from '@/ui/stores/metrics.store'
import { getGpuColor, getVramColor } from '@/ui/utils/colors'
import { formatBytes } from '@/ui/utils/formatters'
import { CHART_COLORS } from '@/ui/constants/colors'
import {
    buildHardwareMemoryMeters,
    hostPoolPublishedBytes,
    isGpuOnUnifiedPool
} from '@/ui/utils/memory-meters'
import MemoryMeterRow from './MemoryMeterRow'

export default function NodePerformance({
    node,
    className
}: {
    node: NodeItem
    className?: string
}) {
    const nodeMetrics = useMetricsStore(state => state.nodeMetrics.get(node.id))
    const [selectedMetric, setSelectedMetric] = useState<string | undefined>(undefined)

    // The node's memory meters: every detected GPU with a published ceiling —
    // ready or not, since this panel inspects hardware, not routing — plus at
    // most one host meter. These replace the `%→bytes` reconstructions the
    // rows used to print.
    const memoryMeters = useMemo(
        () => buildHardwareMemoryMeters(node.topology, nodeMetrics),
        [node.topology, nodeMetrics]
    )
    const hostMeter = memoryMeters.find(meter => meter.id === 'host')

    // The unified tooltip's capacity source: the host pool's published
    // `totalBytes`, never a meter's ceiling — a meter can be absent because
    // usage was unreported while the pool's capacity is published in the same
    // payload.
    const sharedPoolBytes = useMemo(() => hostPoolPublishedBytes(node.topology), [node.topology])

    const handleLegendClick = useCallback((metricKey: string) => {
        // If clicking the same metric that's already selected, show all
        // Otherwise, show only the clicked metric (solo it)
        setSelectedMetric(prev => (prev === metricKey ? undefined : metricKey))
    }, [])

    // The detailed performance view intentionally charts EVERY detected GPU,
    // including any the radial omits (the radial filters to inference-ready GPUs
    // via inferenceHardwareIds, src/ui/utils/gpu-inference.ts). Here the user is
    // inspecting raw hardware activity, so an iGPU's utilization is useful signal
    // rather than noise.
    const datasets = useMemo(() => {
        if (!nodeMetrics) return []

        const gpuCount = nodeMetrics.gpuUtilization.length
        const result: MetricDataset[] = []

        // Add GPU utilization datasets (cycling through color palette)
        nodeMetrics.gpuUtilization.forEach((gpu, index) => {
            const color = getGpuColor(index)
            result.push({
                data: gpu.data,
                label: gpuCount > 1 ? `GPU ${index}` : 'GPU',
                color,
                key: `gpu-${gpu.id}`
            })
        })

        // Add CPU
        result.push({
            data: nodeMetrics.cpuUtilization,
            label: 'CPU',
            color: CHART_COLORS.CPU,
            key: 'cpu'
        })

        // Add RAM
        result.push({
            data: nodeMetrics.memoryUsage,
            label: 'RAM',
            color: CHART_COLORS.MEMORY,
            key: 'memory'
        })

        // Add VRAM datasets — one per adapter whose pool is NOT published
        // `unified`. The series an adapter on a unified pool carries is a
        // percentage over a ceiling that may not exist: on Apple silicon
        // the bridge plots the driver's ledger ÷ budget (service-bridge
        // modular-state.ts toMetrics), the ~88 % idle-host reading this
        // branch exists to stop presenting, and on a Linux unified host the
        // adapter publishes no ceiling, so the same path keeps a flat 0. A
        // percentage of the adapter's figure is the one form it may never
        // take, so the dataset is never built — not built and hidden. The
        // colour and the label key off the adapter's own topology index —
        // the same index the legend's dot uses — so filtering never shifts
        // a discrete adapter's colour, and an adapter whose series never
        // arrived simply has nothing to chart.
        node.topology.gpus.forEach((gpu, index) => {
            if (isGpuOnUnifiedPool(gpu, node.topology)) return
            const series = nodeMetrics.gpuVramUsage.find(candidate => candidate.id === gpu.id)
            if (series === undefined) return
            result.push({
                data: series.data,
                label: node.topology.gpus.length > 1 ? `VRAM ${index}` : 'VRAM',
                color: getVramColor(index),
                key: `vram-${gpu.id}`
            })
        })

        return result
    }, [nodeMetrics, node.topology])

    // One derivation, used by every memory row here: does the dataset list
    // carry a series the chart can draw under this key? Both halves matter.
    // An entry with points is a line the chart draws, so its row is that
    // line's control. An entry with none is not: the store turns a figure
    // the node never publishes into an empty series and keeps it empty
    // forever (`createPrefillFor` and `pushMetric` both treat absence as
    // nothing to record), so a permanently point-less entry is a row for
    // unmeasurable hardware, and an affordance for it is an affordance for
    // absence. The answer comes from the dataset list alone — never from
    // the platform classification, never from whether a meter exists: a
    // meter can exist with no series (an unmeasurable adapter with a
    // published ledger) and a series can exist with no meter.
    const chartCarriesSeries = (key: string) =>
        datasets.some(dataset => dataset.key === key && dataset.data.length > 0)
    const hasMemorySeries = chartCarriesSeries('memory')

    const hardwareInfo = useMemo(() => {
        const totalStorage = node.topology.storage.reduce(
            (sum, storage) => sum + storage.capacity,
            0
        )

        // Helper to get the latest value from a metric data array
        const getLatestValue = (data: { timestamp: number; value: number }[]) => {
            if (data.length === 0) return 0
            return data[data.length - 1].value
        }

        return {
            // Detailed view lists every detected GPU (incl. iGPUs); only the
            // radial filters to inference-ready GPUs (via inferenceHardwareIds).
            gpus: node.topology.gpus.map((gpu, index) => {
                const gpuUtilData = nodeMetrics?.gpuUtilization[index]

                return {
                    id: gpu.id,
                    name: gpu.name,
                    utilization: gpuUtilData ? getLatestValue(gpuUtilData.data) : 0,
                    color: getGpuColor(index),
                    // The producer's published classification of the pool this
                    // adapter draws on. It scopes the `vram-<id>` selection
                    // check below — a unified adapter's VRAM percentage dataset
                    // is never built, so its check must not credit it with a
                    // series that was never drawn. The memory row renders for
                    // every adapter whatever this flag says.
                    onUnifiedPool: isGpuOnUnifiedPool(gpu, node.topology),
                    vramColor: getVramColor(index)
                }
            }),
            cpuCores: node.topology.cpu.cores,
            cpuModel: node.topology.cpu.model,
            cpuUtilization: nodeMetrics ? getLatestValue(nodeMetrics.cpuUtilization) : 0,
            storage: formatBytes(totalStorage, 1)
        }
    }, [node, nodeMetrics])

    return (
        <Flex
            className={`w-full min-w-0 flex-nowrap max-[1000px]:flex-wrap ${className ? className : ''}`}
            align="stretch"
            gap="2"
        >
            {/* Chart Section (placeholder when no metrics) */}
            <div className="grow min-w-0 overflow-hidden min-h-[200px] relative">
                <SvgLineChart
                    datasets={datasets}
                    maxDataPoints={30}
                    yAxisMax={100}
                    selectedKey={selectedMetric}
                />
                {!nodeMetrics && (
                    <div className="absolute inset-0 flex items-center justify-center pointer-events-none">
                        <Text kind="body/regular/sm" className="text-subtle-color">
                            No metrics yet
                        </Text>
                    </div>
                )}
            </div>

            {/* Custom Legend / Hardware Info Section */}
            <Stack gap="4" className="shrink-0 w-50 ml-2 self-center">
                {/* GPU Metrics */}
                {hardwareInfo.gpus.map(gpu => {
                    // Check if this GPU's metrics are selected. The `vram-<id>`
                    // key belongs to a dataset the loop above builds only for
                    // device-pool adapters, so a unified adapter's check omits
                    // it: its memory row exists, but no VRAM series does, and
                    // the guard keeps the check from crediting the adapter with
                    // a chart series that was never built. The row below can
                    // no longer produce that selection, but a selection can
                    // persist across a node switch, and the guard keeps the
                    // dim logic honest then too.
                    const isGpuSelected =
                        selectedMetric === undefined ||
                        selectedMetric === `gpu-${gpu.id}` ||
                        (!gpu.onUnifiedPool && selectedMetric === `vram-${gpu.id}`)

                    // The adapter's memory row is dotted, clickable, and
                    // dimmable exactly when the chart carries a series under
                    // its `vram-<id>` key — the shared derivation above, the
                    // dataset list as the one source of truth. The row's
                    // figure comes from elsewhere and stays whatever the node
                    // reported: a published ledger prints its pair even when
                    // no trend series can be drawn from the adapter, and that
                    // asymmetry is deliberate. A row whose key names no drawn
                    // series draws no dot, offers no affordance, and takes no
                    // click, so it can never claim a series the chart does
                    // not carry or solo a phantom. The host row below applies
                    // the same derivation to its own `memory` key.
                    const hasVramSeries = chartCarriesSeries(`vram-${gpu.id}`)

                    return (
                        <Stack gap="0" key={gpu.id}>
                            <Text
                                kind="body/semibold/sm"
                                className="transition-opacity text-nowrap text-ellipsis overflow-hidden"
                                style={{ opacity: isGpuSelected ? 1 : 0.5 }}
                                title={gpu.name}
                            >
                                {gpu.name}
                            </Text>

                            <Stack gap="1">
                                {/* GPU Utilization */}
                                <Flex
                                    align="center"
                                    gap="2"
                                    className="cursor-pointer"
                                    onClick={() => handleLegendClick(`gpu-${gpu.id}`)}
                                >
                                    <div
                                        className="w-3 h-3 min-w-3 min-h-3 max-w-3 max-h-3 rounded-full transition-opacity"
                                        style={{
                                            backgroundColor: `${gpu.color}BF`,
                                            border: `2px solid ${gpu.color}`,
                                            marginTop: '1px',
                                            opacity:
                                                selectedMetric === undefined ||
                                                selectedMetric === `gpu-${gpu.id}`
                                                    ? 1
                                                    : 0.3
                                        }}
                                    />

                                    <Flex
                                        align="center"
                                        gap="2"
                                        className="transition-opacity"
                                        style={{
                                            opacity:
                                                selectedMetric === undefined ||
                                                selectedMetric === `gpu-${gpu.id}`
                                                    ? 1
                                                    : 0.5
                                        }}
                                    >
                                        <Text kind="body/regular/sm">Usage</Text>
                                        <Text kind="body/regular/sm">
                                            {Math.floor(gpu.utilization)}%
                                        </Text>
                                    </Flex>
                                </Flex>

                                {/* GPU memory meter: the published commitment
                                    against the published ceiling, or the
                                    absence of one — never a reconstruction.
                                    The ceiling follows the pool's published
                                    kind: the adapter's own VRAM on a device
                                    pool, the memory the GPU may draw from the
                                    pool on one published `unified` — so the
                                    row prints the figure the GPU holds of the
                                    pool, tagged unified, and the host pair
                                    below it measures that same pool from the
                                    occupancy side. The two rows describe one
                                    pool and never add up. */}
                                <MemoryMeterRow
                                    meter={memoryMeters.find(meter => meter.gpuId === gpu.id)}
                                    color={gpu.vramColor}
                                    sharedPoolBytes={sharedPoolBytes}
                                    showDot={hasVramSeries}
                                    onClick={
                                        hasVramSeries
                                            ? () => handleLegendClick(`vram-${gpu.id}`)
                                            : undefined
                                    }
                                    dimmed={
                                        hasVramSeries &&
                                        selectedMetric !== undefined &&
                                        selectedMetric !== `vram-${gpu.id}`
                                    }
                                />
                            </Stack>
                        </Stack>
                    )
                })}

                {/* CPU and the system pool, one row-rhythm group. The memory
                    row is a row and not a hardware block — it has no semibold
                    name of its own — so it must not sit at the gap this column
                    uses between hardware blocks. Left as a sibling of the CPU
                    block it would: a `Stack gap="1"` wrapped around that single
                    row changes nothing at all, because a gap only spaces a
                    container's children from each other, and the row would
                    still be one child of the block-gap column. Grouping it with
                    the CPU block is how the collapsed card already composes the
                    same pair on the shapes where a node draws no GPU rows. */}
                <Stack gap="1">
                    <Flex
                        align="start"
                        gap="2"
                        className="cursor-pointer"
                        onClick={() => handleLegendClick('cpu')}
                    >
                        <div
                            className="w-3 h-3 min-w-3 min-h-3 max-w-3 max-h-3 rounded-full transition-opacity"
                            style={{
                                backgroundColor: `${CHART_COLORS.CPU}BF`,
                                border: `2px solid ${CHART_COLORS.CPU}`,
                                marginTop: '4px',
                                opacity:
                                    selectedMetric === undefined || selectedMetric === 'cpu'
                                        ? 1
                                        : 0.3
                            }}
                        />
                        <Stack
                            className="transition-opacity overflow-hidden"
                            style={{
                                opacity:
                                    selectedMetric === undefined || selectedMetric === 'cpu'
                                        ? 1
                                        : 0.5
                            }}
                        >
                            <Text
                                kind="body/semibold/sm"
                                className="text-nowrap text-ellipsis overflow-hidden"
                                title={hardwareInfo.cpuModel}
                            >
                                {hardwareInfo.cpuModel}
                            </Text>
                            <Text kind="body/regular/sm">
                                {Math.floor(hardwareInfo.cpuUtilization)}%{' '}
                                {hardwareInfo.cpuCores ? `(${hardwareInfo.cpuCores} cores)` : ''}
                            </Text>
                        </Stack>
                    </Flex>

                    {/* Memory: the node's memory pool meter — on a unified host
                    this is the pool's own occupancy, beside the adapter row
                    above that measures what the GPU holds of the same pool;
                    the two rows describe one pool and never add up. */}
                    <MemoryMeterRow
                        meter={hostMeter}
                        color={CHART_COLORS.MEMORY}
                        sharedPoolBytes={sharedPoolBytes}
                        showDot={hasMemorySeries}
                        onClick={hasMemorySeries ? () => handleLegendClick('memory') : undefined}
                        dimmed={
                            hasMemorySeries &&
                            selectedMetric !== undefined &&
                            selectedMetric !== 'memory'
                        }
                    />
                </Stack>
            </Stack>
        </Flex>
    )
}
