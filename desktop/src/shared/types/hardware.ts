// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

export interface GpuInfo {
    id: string
    name: string
    vramTotal: number // in bytes
    // The response-local id of the memory pool this GPU draws from (e.g.
    // 'device:0', or 'host' for a unified GPU). A label within one published
    // topology, never a stable identity; empty when the producer names no pool
    // for this GPU.
    poolId: string
}

/**
 * What a memory pool is, as decided by the producer in Go. The desktop never
 * classifies hardware: it parses the published kind and passes it through.
 *
 * 'unknown' is produced only when a producer published a kind this build does
 * not recognize — a reachable version-skew payload, not a guess. The pool's
 * byte figures are real measurements either way; only the relationship is
 * unverified, so such a pool stays visible instead of being dropped or
 * relabeled.
 */
export type MemoryPoolKind = 'device' | 'host' | 'unified' | 'unknown'

export interface MemoryPoolInfo {
    // Response-local label: unique within one published topology, never a
    // stable identity, and never a key across ticks. Device pools are 'device:N'
    // ordinals taken from position, so they renumber when the collector appends
    // a recovered adapter; the single host pool is 'host'.
    id: string
    kind: MemoryPoolKind
    totalBytes: number // in bytes
    // In bytes, or undefined when the producer published no usage figure for
    // this pool. Absence travels as absence: a surface that falls back on it
    // must not read the absence as a measured 0.
    usedBytes: number | undefined
    // Published no-swap headroom in bytes; `undefined` when the producer
    // omitted the field (usage never sampled, ceiling unknown, or usage at or
    // above the ceiling), never a computed 0 and never "all of it free".
    availableBytes: number | undefined
    // The share of a unified pool the GPUs may draw. Only ever set on a
    // 'unified' pool; zero means the producer published none.
    gpuBudgetBytes: number
}

export interface StorageInfo {
    name: string
    capacity: number // in bytes
}

export interface CPUInfo {
    model: string
    cores: number
    threads: number
}

export interface SystemTopology {
    cpu: CPUInfo
    gpus: GpuInfo[]
    ram: number
    // The memory pools the producer published, in response order. The desktop
    // parses and projects them unchanged — it never reclassifies a pool or
    // fills in a missing figure.
    pools: MemoryPoolInfo[]
    storage: StorageInfo[]
    // Backend-provided list of inference-ready hardware ids (node-level). The
    // node charts show exactly the GPUs whose id is in this list and do NO
    // client-side classification. When absent (the backend does not report
    // readiness yet) the UI shows all GPUs. See the routing limitations in
    // docs/services-parity.md.
    inferenceHardwareIds?: string[]
}
