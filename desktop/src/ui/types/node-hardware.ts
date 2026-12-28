// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { MemoryMeter } from '@/ui/utils/memory-meters'

export type GpuInfo = {
    id: string
    name: string
    usage: number // percentage
    usageColor: string
    // The GPU's memory meter, or undefined when the node publishes no ceiling
    // or no measured bytes for it — the meter row renders that absence as
    // absence, never as a figure.
    memoryMeter?: MemoryMeter
    // True when the adapter draws on a pool the producer published
    // `unified` (computed by isGpuOnUnifiedPool from the topology, never
    // from this entry's meter). The panel scopes its `vram-<id>`
    // selection check with this flag — a unified adapter's VRAM percentage
    // dataset is never built — and the scoping must never key off a
    // missing meter: a discrete adapter whose ceiling the node never
    // published still prints "no data reported", a true claim about a
    // real gap. The card's legend does not read it; the field exists
    // because the shared type carries it.
    onUnifiedPool: boolean
    vramColor: string
}

export type CpuFallbackInfo = {
    model: string
    usage: number // percentage 0-100
    usageColor: string
    // The node's host memory meter, or undefined when no ceiling is published.
    memoryMeter?: MemoryMeter
}
