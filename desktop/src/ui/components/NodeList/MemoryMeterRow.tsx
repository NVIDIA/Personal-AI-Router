// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { Flex, Tag, Text, Tooltip } from '@nvidia/foundations-react-core'
import { formatBytes } from '@/ui/utils/formatters'
import type { MemoryMeter } from '@/ui/utils/memory-meters'
import { unifiedMemoryTooltip } from './memory-meter-tooltip'

const dotSize = '10px'

interface MemoryMeterRowProps {
    // The meter this row measures. `undefined` when the node publishes no
    // ceiling for it: the row then reports the measure as absent ("no data
    // reported") — never as a figure, and never as a claim about the node's
    // hardware, which the wire cannot support (nil and empty are
    // indistinguishable on it).
    meter: MemoryMeter | undefined
    color: string
    // The shared pool's published capacity — the `host` pool's `totalBytes`,
    // never a meter's ceiling — interpolated into the unified tag's tooltip.
    // Only read when the meter is unified.
    sharedPoolBytes?: number
    // Draw the leading dot. A row and its dot are two different claims: the
    // row says "this is what the node reports" (or that nothing was reported)
    // and survives the absence of a meter; the dot says "this has a ring", and
    // a caller whose ring exists only when the meter does must suppress it
    // with the meter. Defaults to drawn.
    showDot?: boolean
    // Solo the matching chart series on click, as the sibling rows do.
    onClick?: () => void
    // Another chart series is soloed: dim this row, as the sibling rows do.
    dimmed?: boolean
}

export default function MemoryMeterRow({
    meter,
    color,
    sharedPoolBytes,
    showDot = true,
    onClick,
    dimmed
}: MemoryMeterRowProps) {
    // The row prints the label, the `used / ceiling` pair, and the unified tag
    // and nothing else. It carries no capacity sentence on purpose: the
    // headroom the producer publishes belongs to the pool, so printing it on a
    // row whose own ceiling may be the GPU's budget invites adding and
    // subtracting two measurements of different bounds — `2.6 GB / 56 GB`
    // beside "53.4 free" beside a pool figure of 44.9 is three numbers about
    // two bounds. A person reads the GPU row and the system row together
    // instead. Both figures stay on the wire and in the store: the desktop
    // declines the copy, not the fact.
    // The tooltip's surface follows the row's figure: a gpuId meter prints
    // what the GPU holds of the pool, the host meter what the OS counts as
    // used. Keyed off the meter's own gpuId — the field the builder sets per
    // adapter — never off the label text or the meter's absence.
    const surface = meter?.gpuId !== undefined ? 'gpu' : 'system'

    return (
        <Flex
            align="center"
            gap="2"
            className={onClick ? 'cursor-pointer' : undefined}
            onClick={onClick}
        >
            {showDot && (
                <div
                    style={{
                        width: dotSize,
                        height: dotSize,
                        borderRadius: '50%',
                        backgroundColor: `${color}AA`,
                        border: `2px solid ${color}`,
                        opacity: dimmed ? 0.3 : 1
                    }}
                />
            )}
            <Flex align="center" gap="2" style={{ opacity: dimmed ? 0.5 : 1 }}>
                {meter ? (
                    <>
                        <Text kind="body/regular/sm" className="text-subtle-color">
                            {meter.label}
                        </Text>
                        <Text kind="body/semibold/sm">
                            {formatBytes(meter.usedBytes, 1)} / {formatBytes(meter.ceilingBytes, 1)}
                        </Text>
                        {meter.unified && (
                            <Tooltip slotContent={unifiedMemoryTooltip(sharedPoolBytes, surface)}>
                                <Tag color="blue" kind="outline" density="compact" readOnly>
                                    unified
                                </Tag>
                            </Tooltip>
                        )}
                    </>
                ) : (
                    <Text kind="body/regular/sm" className="text-subtle-color">
                        no data reported
                    </Text>
                )}
            </Flex>
        </Flex>
    )
}
