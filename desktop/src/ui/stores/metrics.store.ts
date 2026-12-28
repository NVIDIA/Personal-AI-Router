// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { create } from 'zustand'
import type { NodeItemMetrics } from '@/shared/types/metrics'
import type { PerformanceMetric } from '@/ui/types/types'

const MAX_DATA_POINTS = 60

interface GpuMetricsHistory {
    id: string
    data: PerformanceMetric[]
}

export interface NodeMetricsHistory {
    gpuUtilization: GpuMetricsHistory[]
    gpuVramUsage: GpuMetricsHistory[]
    gpuVramUsedBytes: GpuMetricsHistory[]
    cpuUtilization: PerformanceMetric[]
    memoryUsage: PerformanceMetric[]
    memoryUsedBytes: PerformanceMetric[]
    // The host pool's published headroom, retained per frame like usage: it
    // moves every tick without touching the metric signature or the
    // topology, so a figure read off either would freeze at the last
    // structural push instead of aging the way usage does.
    memoryAvailableBytes: PerformanceMetric[]
}

interface MetricsStore {
    nodeMetrics: Map<string, NodeMetricsHistory>
    generation: number
    initialize: () => void
    clearAll: () => void
    cleanup: () => void
}

let unsubs: Array<() => void> = []
// The metric definition each node's retained history was last measured under,
// with the same per-node lifetime as the history itself: written with accepted
// samples, dropped with the node's history on removal, and cleared with the
// whole map. `cleanup()` deliberately leaves this map alone: re-initialization
// re-subscribes without dropping the retained history, so the signatures and
// the history they describe must share a lifetime. See the scoped reset below
// for what a change means.
const lastSignatures = new Map<string, string>()

function pushMetric(arr: PerformanceMetric[], value: number | undefined, timestamp: number): void {
    // An undefined figure is absence, not a measurement: the point is not
    // recorded, so the series stays empty until the node reports a real one.
    if (value === undefined) return
    if (arr.length >= MAX_DATA_POINTS) {
        arr.shift()
    }
    arr.push({ timestamp, value })
}

function createPrefill(baseTs: number): PerformanceMetric[] {
    return Array.from({ length: MAX_DATA_POINTS }, (_, i) => ({
        timestamp: baseTs - (MAX_DATA_POINTS - i) * 1000,
        value: 0
    }))
}

// The prefill stands in for a past the node did not report — but only for a
// figure it did report: a series whose frame carries no value starts empty,
// so absence reaches the surfaces instead of 60 synthetic zeros. Prefill a
// series unconditionally and a GPU the node never sampled gets a non-empty
// series of zeros, which is the fabricated figure this store exists to refuse.
function createPrefillFor(value: number | undefined, baseTs: number): PerformanceMetric[] {
    return value === undefined ? [] : createPrefill(baseTs)
}

export const useMetricsStore = create<MetricsStore>((set, get) => ({
    nodeMetrics: new Map(),
    generation: 0,

    clearAll: () => {
        lastSignatures.clear()
        set({ nodeMetrics: new Map(), generation: get().generation + 1 })
    },

    initialize: () => {
        if (!window.pairApi) return

        unsubs.push(
            window.pairApi.nodes.onRemove((nodeId: string) => {
                const map = get().nodeMetrics
                if (map.has(nodeId)) {
                    map.delete(nodeId)
                    lastSignatures.delete(nodeId)
                    set({ generation: get().generation + 1 })
                }
            }),
            window.pairApi.metrics.onUpdate((metrics: NodeItemMetrics) => {
                const map = get().nodeMetrics
                let history = map.get(metrics.id)

                if (!history) {
                    const ts = metrics.current.timestamp
                    history = {
                        gpuUtilization: metrics.current.gpuUtilization.map(gpu => ({
                            id: gpu.id,
                            data: createPrefillFor(gpu.value, ts)
                        })),
                        gpuVramUsage: metrics.current.gpuVramUsage.map(gpu => ({
                            id: gpu.id,
                            data: createPrefillFor(gpu.value, ts)
                        })),
                        gpuVramUsedBytes: metrics.current.gpuVramUsedBytes.map(gpu => ({
                            id: gpu.id,
                            data: createPrefillFor(gpu.value, ts)
                        })),
                        cpuUtilization: createPrefill(ts),
                        memoryUsage: createPrefillFor(metrics.current.memoryUsage, ts),
                        memoryUsedBytes: createPrefillFor(metrics.current.memoryUsedBytes, ts),
                        memoryAvailableBytes: createPrefillFor(
                            metrics.current.memoryAvailableBytes,
                            ts
                        )
                    }
                    map.set(metrics.id, history)
                }

                const lastTs = history.cpuUtilization[history.cpuUtilization.length - 1]?.timestamp
                if (lastTs !== undefined && metrics.current.timestamp <= lastTs) return

                const ts = metrics.current.timestamp

                // A changed metric definition means the retained memory points
                // were measured against different ceilings, so only the memory
                // series restart. CPU and GPU utilization percentages stay
                // comparable across a ceiling change, and the guard above reads
                // `cpuUtilization`'s last timestamp — rebuilding that series
                // would replace real observations with synthetic ones derived
                // from this sample. Do not "simplify" this into a whole-node
                // reset. One signature per node also means a GPU-set change (an
                // adapter recovered late) restarts the host memory series with
                // it even though RAM itself did not change; that is deliberate
                // single-rule simplicity, not an oversight.
                // The rebuild also drops any GPU series absent from the
                // triggering frame, while the no-reset path below retains
                // them. Dropping is the better behavior here: the renderer
                // still pairs GPU utilization series with adapters by
                // position (`NodeCardDetails.tsx:101`,
                // `NodePerformance.tsx:66` and `:136`), so pruning keeps
                // these store arrays aligned with the topology's length.
                // The divergence is unreachable-harmful today — any GPU-set
                // change already changes the signature's GPU half, so a
                // frame missing a GPU always takes the reset path — but
                // this is where the alignment guarantee lives.
                const previousSignature = lastSignatures.get(metrics.id)
                if (
                    previousSignature !== undefined &&
                    previousSignature !== metrics.current.signature
                ) {
                    history.gpuVramUsage = metrics.current.gpuVramUsage.map(gpu => ({
                        id: gpu.id,
                        data: createPrefillFor(gpu.value, ts)
                    }))
                    history.gpuVramUsedBytes = metrics.current.gpuVramUsedBytes.map(gpu => ({
                        id: gpu.id,
                        data: createPrefillFor(gpu.value, ts)
                    }))
                    history.memoryUsage = createPrefillFor(metrics.current.memoryUsage, ts)
                    history.memoryUsedBytes = createPrefillFor(metrics.current.memoryUsedBytes, ts)
                    history.memoryAvailableBytes = createPrefillFor(
                        metrics.current.memoryAvailableBytes,
                        ts
                    )
                }
                lastSignatures.set(metrics.id, metrics.current.signature)

                // Each find-or-create loop below is deliberately asymmetric
                // with the fresh-history and reset paths: a GPU that appears
                // later starts with one sample, not a 60-point prefill,
                // because a prefill would render a nonexistent past. Do not
                // unify the two paths.
                for (const gpu of metrics.current.gpuUtilization) {
                    let entry = history.gpuUtilization.find(h => h.id === gpu.id)
                    if (!entry) {
                        entry = { id: gpu.id, data: [] }
                        history.gpuUtilization.push(entry)
                    }
                    pushMetric(entry.data, gpu.value, ts)
                }

                for (const gpu of metrics.current.gpuVramUsage) {
                    let entry = history.gpuVramUsage.find(h => h.id === gpu.id)
                    if (!entry) {
                        entry = { id: gpu.id, data: [] }
                        history.gpuVramUsage.push(entry)
                    }
                    pushMetric(entry.data, gpu.value, ts)
                }

                for (const gpu of metrics.current.gpuVramUsedBytes) {
                    let entry = history.gpuVramUsedBytes.find(h => h.id === gpu.id)
                    if (!entry) {
                        entry = { id: gpu.id, data: [] }
                        history.gpuVramUsedBytes.push(entry)
                    }
                    pushMetric(entry.data, gpu.value, ts)
                }

                pushMetric(history.cpuUtilization, metrics.current.cpuUtilization, ts)
                pushMetric(history.memoryUsage, metrics.current.memoryUsage, ts)
                pushMetric(history.memoryUsedBytes, metrics.current.memoryUsedBytes, ts)
                pushMetric(history.memoryAvailableBytes, metrics.current.memoryAvailableBytes, ts)

                map.set(metrics.id, { ...history })
                set({ generation: get().generation + 1 })
            })
        )
    },

    cleanup: () => {
        unsubs.forEach(u => u())
        unsubs = []
    }
}))
