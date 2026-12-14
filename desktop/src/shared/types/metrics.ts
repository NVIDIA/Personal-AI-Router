// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

export interface GpuMetricValue {
    id: string // GPU ID from topology
    // Percentage. The bridge always supplies GPU utilization as a number;
    // this type admits absence because the VRAM percentage shares it, and
    // that percentage is absent exactly when the node published no usage
    // figure for the GPU.
    value: number | undefined
}

// Duplicates `GpuMetricValue`'s shape deliberately — the unit is the fact worth
// typing, and a percentage and a byte count must never trade places on the wire.
export interface GpuBytesValue {
    id: string // GPU ID from topology
    // Bytes. `undefined` when the node published no usage figure for this
    // GPU: absence travels as absence, never as a fabricated `0`.
    value: number | undefined
}

export interface NodeItemMetricsEntry {
    timestamp: number // milliseconds since epoch
    cpuUtilization: number // percentage
    // Percentage, or undefined when the node published no usage figure or no
    // ceiling to divide by — the store keeps the series empty rather than
    // recording a 0 nothing measured.
    memoryUsage: number | undefined
    gpuUtilization: GpuMetricValue[] // percentage per GPU
    gpuVramUsage: GpuMetricValue[] // percentage per GPU
    gpuVramUsedBytes: GpuBytesValue[] // absolute VRAM used per GPU
    // Absolute system memory used, or undefined when the producer published
    // no usage figure.
    memoryUsedBytes: number | undefined
    // The host pool's published no-swap headroom, or undefined when the
    // producer omitted it — never a computed 0 and never "all of it free".
    memoryAvailableBytes: number | undefined
    // The metric definition, not a measurement: GPU ids with their ceilings,
    // the top-level memory total the RAM percent series divides by, and each
    // pool's kind with its capacity. A change means past points were measured
    // against different ceilings and history restarts.
    signature: string
}

export interface NodeItemMetrics {
    id: string
    current: NodeItemMetricsEntry
    historical: NodeItemMetricsEntry[]
}
