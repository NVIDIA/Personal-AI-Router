// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

export interface GpuMetricValue {
    id: string // GPU ID from topology
    // Percentage, or absent when the node reported no reading for this GPU.
    // Not measuring is a different claim from measuring and finding zero.
    value?: number
}

export interface NodeItemMetricsEntry {
    timestamp: number // milliseconds since epoch
    // Percentage, or absent when the node reported no CPU measurement at all.
    cpuUtilization?: number
    // Percentage, or absent when the node reported no system memory measurement.
    memoryUsage?: number
    gpuUtilization: GpuMetricValue[] // percentage per GPU
    gpuVramUsage: GpuMetricValue[] // percentage per GPU
}

export interface NodeItemMetrics {
    id: string
    current: NodeItemMetricsEntry
    historical: NodeItemMetricsEntry[]
}
