// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

export type GpuInfo = {
    id: string
    name: string
    // hliId: string;
    vramTotal: number
    vramTotalFormatted: string
    /** Used VRAM, or the no-value placeholder when the node reported no reading. */
    vramUsageFormatted: string
    /** Percentage, or absent when the node reported no reading for this GPU. */
    usage?: number
    usageColor: string
    vramColor: string
}

export type CpuFallbackInfo = {
    model: string
    /** Percentage, or absent while no CPU reading has arrived yet. */
    usage?: number
    usageColor: string
    /** Used RAM, or the no-value placeholder when the node reported no reading. */
    memoryUsageFormatted: string
    memoryTotalFormatted: string
    memoryColor: string
}
