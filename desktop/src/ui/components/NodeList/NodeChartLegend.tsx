// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { memo } from 'react'
import { Flex, Stack, Text } from '@nvidia/foundations-react-core'
import type { CpuFallbackInfo, GpuInfo } from '@/ui/types/node-hardware'
import { CHART_COLORS } from '@/ui/constants/colors'
import type { MemoryMeter } from '@/ui/utils/memory-meters'
import MemoryMeterRow from './MemoryMeterRow'

const dotSize = '10px'

function ColorDot({ color }: { color: string }) {
    return (
        <div
            style={{
                width: dotSize,
                height: dotSize,
                borderRadius: '50%',
                backgroundColor: `${color}AA`,
                border: `2px solid ${color}`
            }}
        />
    )
}

function NodeChartLegend({
    gpuInfo,
    cpuFallbackInfo,
    memoryMeter,
    sharedPoolBytes
}: {
    gpuInfo: GpuInfo[]
    cpuFallbackInfo?: CpuFallbackInfo | null
    memoryMeter?: MemoryMeter
    // The shared pool's published capacity (`totalBytes`), for the unified
    // tag's tooltip. Sourced from the topology, never from a meter: a meter
    // can be absent because usage was unreported while the capacity sits in
    // the same published payload.
    sharedPoolBytes?: number
}) {
    if (cpuFallbackInfo) {
        return (
            <Stack gap="1">
                <Text kind="body/semibold/sm">{cpuFallbackInfo.model}</Text>
                <Flex align="center" gap="2">
                    <ColorDot color={cpuFallbackInfo.usageColor} />
                    <Flex align="center" gap="2">
                        <Text kind="body/regular/sm" className="text-subtle-color">
                            CPU
                        </Text>
                        <Text kind="body/semibold/sm">{cpuFallbackInfo.usage}%</Text>
                    </Flex>
                </Flex>
                {/* The host row, on the row rhythm. This branch renders
                    whenever no GPU is inference-ready — not only on GPU-less
                    machines — and a node whose GPUs the readiness list skips
                    can still publish a unified pool budget. On that shape this
                    is the card's only memory row, so a published GPU budget
                    for the pool is shown nowhere: this row's ceiling is the
                    pool total, and no figure here says which of the two it
                    is. */}
                <MemoryMeterRow
                    meter={cpuFallbackInfo.memoryMeter}
                    color={CHART_COLORS.MEMORY}
                    sharedPoolBytes={sharedPoolBytes}
                    showDot={cpuFallbackInfo.memoryMeter !== undefined}
                />
            </Stack>
        )
    }

    return (
        // Two rhythms, as in the fallback branch above: GPU blocks keep the
        // group gap between them, and the system pool row sits on the row
        // rhythm. It cannot take the blocks' gap, because it has no name line to
        // lead a block with — its own label says what it measures — and a
        // headless child at the group gap reads as a formatting slip. Putting
        // the blocks in a container of their own is what lets the line below
        // them be a line without flattening a multi-GPU host into a run-on list.
        <Stack gap="1">
            {gpuInfo.length === 0 ? null : (
                <Stack gap="3">
                    {gpuInfo.map(gpu => (
                        <Stack key={gpu.id} gap="1">
                            <Text kind="body/semibold/sm">{gpu.name}</Text>
                            <Flex align="center" gap="2">
                                <ColorDot color={gpu.usageColor} />
                                <Flex align="center" gap="2">
                                    <Text kind="body/regular/sm" className="text-subtle-color">
                                        Usage
                                    </Text>
                                    <Text kind="body/semibold/sm">{gpu.usage}%</Text>
                                </Flex>
                            </Flex>
                            {/* The row says what the node reports and survives the
                                absence of a meter; the dot says "this has a ring",
                                and the GPU ring draws only where the meter exists
                                (build-radial-chart-metrics.ts). The meter's ceiling
                                follows the pool's published kind: the adapter's own
                                VRAM on a device pool, the pool's budget-then-total
                                on a pool published `unified` — so the unified
                                adapter's row reports the figure the GPU holds of
                                the pool, tagged unified, its tooltip saying what
                                that figure is. A discrete adapter without a
                                published ceiling still reports the gap: "no data
                                reported" is a true claim about a real absence. */}
                            <MemoryMeterRow
                                meter={gpu.memoryMeter}
                                color={gpu.vramColor}
                                sharedPoolBytes={sharedPoolBytes}
                                showDot={gpu.memoryMeter !== undefined}
                            />
                        </Stack>
                    ))}
                </Stack>
            )}
            {/* The host row says what the node reports for the system pool —
                including "no data reported" where no meter exists, matching
                what the expanded panel prints for the same host. Its dot means
                "this has a ring", and the host ring draws only where the host
                meter does. On a unified host the row above measures the same
                pool from the adapter's side — the figure the GPU holds of it —
                while this row measures the pool itself with the occupancy
                figure; the two rows describe one pool and never add up. The
                row is a row, not a hardware block, and sits on the same
                rhythm as the GPU rows above it. */}
            <MemoryMeterRow
                meter={memoryMeter}
                color={CHART_COLORS.MEMORY}
                sharedPoolBytes={sharedPoolBytes}
                showDot={memoryMeter !== undefined}
            />
        </Stack>
    )
}

export default memo(NodeChartLegend)
