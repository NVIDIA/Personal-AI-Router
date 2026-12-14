// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { GpuInfo, MemoryPoolInfo, SystemTopology } from '@/shared/types/hardware'
import type { NodeMetricsHistory } from '@/ui/stores/metrics.store'
import { isGpuInferenceReady } from '@/ui/utils/gpu-inference'
import { currentFigure, latestFrameTimestamp } from '@/ui/utils/metric-freshness'

export interface MemoryMeter {
    // The only id read back is the literal 'host' (the host-meter lookup);
    // GPU meters are found by `gpuId`. The `${gpu.id}:memory` form keeps a
    // GPU meter identifiable in isolation — no code parses it.
    id: string
    // 'VRAM' for an adapter on a pool the producer did not publish
    // `unified`, 'GPU' for an adapter drawing on a `unified` pool (its
    // figure is what the GPU holds against the pool, not occupancy of a
    // memory of its own), and 'Memory' for the host meter.
    label: 'VRAM' | 'GPU' | 'Memory'
    // True bytes, never clamped: clamping a measurement in the data layer is a
    // lie about the measurement. Renderers clamp their fills; rows print these
    // figures.
    usedBytes: number
    // A ceiling the producer published, never an invented one. A meter whose
    // ceiling is unknown is omitted, so a row can never print a figure the
    // node never reported.
    ceilingBytes: number
    // Read from the pool's published `kind === 'unified'`, never inferred
    // from byte figures: true on the host meter of a unified host and on a
    // GPU meter for an adapter drawing on a `unified` pool; false everywhere
    // else.
    unified: boolean
    // Set on GPU meters; the host meter is per node and carries no gpuId.
    gpuId?: string
}

/**
 * Builds the node's memory meters: one per GPU with a published ceiling —
 * the adapter's own VRAM, or for a pool published `unified` the memory the
 * GPU may draw from that pool (see `unifiedGpuCeilingBytes`) — plus at most
 * one host meter.
 *
 * A meter is a measurement or it is absent — nothing in between. A GPU meter
 * needs a published ceiling AND a current measured numerator: the byte series
 * must exist and its newest point must come from the node's latest frame (see
 * metric-freshness.ts). A measured `0` stays `0` (an idle GPU is a reading);
 * a missing or empty series — or one whose newest point predates the latest
 * frame — is absence, so the meter is omitted and the row prints "no data
 * reported" instead of a fabricated `0 B`.
 *
 * An adapter on a pool published `unified` meters against the pool rather
 * than a ceiling of its own: its byte figure is not GPU occupancy on either
 * unified platform — on macOS it is the driver's retained-allocation ledger
 * against its budget (measured at 49.2 GiB on a 64 GiB host running no
 * inference engine), and on a Linux unified host the producer carries the
 * host's used figure as the adapter's (nvpair-node-info main.go: one figure,
 * one provenance). Its meter's ceiling is therefore the memory the GPU may
 * draw: the pool's published GPU budget where one exists, the pool's total
 * where none does. A figure above that ceiling is legal and stays unclamped
 * here — the budget is a purging threshold, not a cap, and renderers clamp
 * their fills. The host meter still measures the pool itself with the
 * occupancy figure: one meter per figure, and nothing is drawn as contained
 * by anything else.
 *
 * The host meter's fallback to the published pool figure (`pool.usedBytes`)
 * is deliberate and asymmetric with the GPU path: that figure is published by
 * the producer, not invented, so a host row may carry it where a GPU row
 * cannot fall back to anything. The fallback stands in only while the store's
 * host series holds no point at all — once the series has points the frame
 * clock decides, and a stale point is absence (see metric-freshness.ts). The
 * asymmetry ends where the published figures end: with no current sample and
 * no pool figure the meter is absent like a GPU meter's, never a fabricated
 * `0 B`.
 *
 * Two invariants the callers depend on:
 * - One meter per figure, never one meter per pool: each published figure
 *   meters exactly once. A GPU commitment may legitimately exceed the pool's
 *   GPU budget because the budget is a purging threshold, not a cap, but the
 *   budget is not a second pool nested inside the first.
 * - The host meter is per node, never per GPU: exactly one `id: 'host'`
 *   meter per node, beside one meter per adapter figure — so a payload
 *   claiming two unified adapters still produces one host meter and one
 *   meter per adapter, never two host meters.
 */
function buildMeters(
    topology: SystemTopology,
    nodeMetrics: NodeMetricsHistory | undefined,
    inferenceReadyOnly: boolean
): MemoryMeter[] {
    const meters: MemoryMeter[] = []
    // The node's latest accepted frame: a memory figure counts as current only
    // when its newest point came from it. The clock is `cpuUtilization`'s
    // newest timestamp — the store's own out-of-order guard reads the same
    // one — not a wall clock and not a timeout of our invention.
    const frameTimestamp = latestFrameTimestamp(nodeMetrics)

    const gpuMeter = (gpu: GpuInfo): MemoryMeter | null => {
        // The same readiness selection the charts make: the UI classifies
        // nothing of its own.
        if (inferenceReadyOnly && !isGpuInferenceReady(gpu, topology.inferenceHardwareIds)) {
            return null
        }
        // Ceiling-first: a meter's visibility keys off the published ceiling,
        // never off a zero usage figure — `usedBytes === 0` cannot distinguish
        // idle memory from memory this node does not report. The ceiling's
        // source follows the pool's published kind, resolved before the gate:
        // an adapter on a pool published `unified` draws on the pool and has
        // no ceiling of its own — a Linux unified host publishes no
        // `vram_bytes` at all — so its ceiling is the memory the GPU may
        // draw: the pool's published budget where one exists, the pool's
        // total where none does (`unifiedGpuCeilingBytes`), and absence when
        // the pool publishes no capacity at all. An adapter on any other pool
        // keeps its own published ceiling: `gpu.vramTotal`, absent when the
        // producer published none. The kind is the producer's classification,
        // never a platform inferred from the byte figures.
        const pool = topology.pools.find(candidate => candidate.id === gpu.poolId)
        const unified = pool?.kind === 'unified'
        const ceilingBytes = unified
            ? unifiedGpuCeilingBytes(pool)
            : gpu.vramTotal > 0
              ? gpu.vramTotal
              : undefined
        if (ceilingBytes === undefined) return null
        // The store keys GPU series by the same ids the topology carries, so
        // find by id; never pair a GPU with a series by array position.
        const sample = nodeMetrics?.gpuVramUsedBytes.find(series => series.id === gpu.id)
        // The numerator is held to the ceiling's standard: no series, or an
        // empty one, means nothing was measured — before the first frame or
        // after a store clear there is no entry at all, and a frame that
        // carries no usage figure for this GPU leaves the entry empty. The
        // reset path rebuilds the series from its triggering frame, and that
        // rebuild is empty for exactly the frames that carry no value
        // (`createPrefillFor`), which is the absence this standard wants. A
        // series that stops receiving figures keeps its last point forever
        // (`pushMetric` skips `undefined` without aging anything), so the
        // newest point must also come from the node's latest frame: a
        // frozen-but-true figure is neither true-now nor absent, and this is
        // a figure placement decisions get made on. A measured zero, by
        // contrast, is a real reading and stays one.
        const usedBytes = currentFigure(sample?.data, frameTimestamp)
        if (usedBytes === undefined) return null
        return {
            id: `${gpu.id}:memory`,
            // 'GPU' for an adapter on a `unified` pool: the figure is what the
            // GPU holds against the pool — the driver's retained-allocation
            // ledger on macOS, the host's used figure on a Linux unified host
            // (nvpair-node-info main.go) — not occupancy of a memory of its
            // own. 'VRAM' elsewhere.
            label: unified ? 'GPU' : 'VRAM',
            usedBytes,
            ceilingBytes,
            // The flag is the pool's published kind read above, never inferred
            // from the ceiling's source or the byte figures.
            unified,
            gpuId: gpu.id
        }
    }

    // GPU meters in published pool order: the pools decide the sequence, so a
    // topology that publishes its pools out of GPU order keeps that order here
    // and nothing re-sorts what the producer published. GPUs whose attachment
    // names no published pool follow, in topology order. This is the builder's
    // own order — surfaces look meters up by `gpuId` or `'host'`, so no
    // surface renders this sequence (the panel's rows follow topology order).
    for (const pool of topology.pools) {
        for (const gpu of topology.gpus) {
            if (gpu.poolId !== pool.id) continue
            const meter = gpuMeter(gpu)
            if (meter) meters.push(meter)
        }
    }
    // GPUs whose pool id names a published pool were emitted above — skip
    // them whatever the id, emptiness included, or a payload with an empty
    // pool id on both sides would emit the meter twice.
    for (const gpu of topology.gpus) {
        if (topology.pools.some(pool => pool.id === gpu.poolId)) continue
        const meter = gpuMeter(gpu)
        if (meter) meters.push(meter)
    }

    // The host meter: at most one, per node, last. The ceiling is the host
    // pool's published total, falling back to the published top-level RAM
    // figure; omitted when both are zero — absence, never `0 GB`. The
    // numerator follows the same current-or-absent standard as every GPU
    // meter's: the store's sample when its newest point came from the latest
    // frame, else the host pool's published figure while the series holds no
    // point at all. The fallback's limit matters: the topology's figure is
    // whatever the last structural push carried (usage churn does not
    // re-push), so once the series has a point and then stops receiving them,
    // the newest frame's silence wins — absence, never the stale figure
    // painted as current. When neither source carries a figure the meter is
    // absent too: a `0 B` there would claim a usage the node never reported,
    // the same lie the GPU path refuses.
    const hostPool = topology.pools.find(pool => pool.id === 'host')
    const ceilingBytes = hostPool && hostPool.totalBytes > 0 ? hostPool.totalBytes : topology.ram
    if (ceilingBytes > 0) {
        const sample = nodeMetrics?.memoryUsedBytes
        const current = currentFigure(sample, frameTimestamp)
        const neverSampled = sample === undefined || sample.length === 0
        const usedBytes = current ?? (neverSampled ? hostPool?.usedBytes : undefined)
        if (usedBytes !== undefined) {
            meters.push({
                id: 'host',
                label: 'Memory',
                usedBytes,
                ceilingBytes,
                unified: hostPool?.kind === 'unified'
            })
        }
    }

    return meters
}

/**
 * The ceiling for an adapter on a pool published `unified`: the memory the
 * GPU may draw from that pool. The published GPU budget where the producer
 * publishes one (the wire signals "none" with 0 — that sentinel stops here),
 * else the pool's total, the only other published capacity. `undefined` when
 * neither is positive: absence ends in no meter, never a meter ceilinged at
 * 0 whose row would print a `0 GB` denominator. This selects between two
 * published figures; it computes nothing. Unexported on purpose — the
 * builder is the tested surface.
 */
function unifiedGpuCeilingBytes(pool: MemoryPoolInfo | undefined): number | undefined {
    if (pool === undefined) return undefined
    if (pool.gpuBudgetBytes > 0) return pool.gpuBudgetBytes
    if (pool.totalBytes > 0) return pool.totalBytes
    return undefined
}

/**
 * Meters for the routing surfaces — the radial rings and the collapsed card's
 * legend. Only inference-ready GPUs get meters there: those surfaces mirror
 * the backend's routing decision, and a GPU the router will not use has no
 * business being charted as routable.
 */
export function buildRoutingMemoryMeters(
    topology: SystemTopology,
    nodeMetrics: NodeMetricsHistory | undefined
): MemoryMeter[] {
    return buildMeters(topology, nodeMetrics, true)
}

/**
 * Meters for the hardware surfaces — the expanded performance panel. Every
 * GPU with a published ceiling gets a meter, ready or not: the panel inspects
 * hardware, and routing readiness says nothing about whether the node reports
 * a GPU's memory. An adapter on a pool published `unified` carries the
 * pool-derived ceiling from `unifiedGpuCeilingBytes` like every other
 * surface; only the readiness filter differs.
 */
export function buildHardwareMemoryMeters(
    topology: SystemTopology,
    nodeMetrics: NodeMetricsHistory | undefined
): MemoryMeter[] {
    return buildMeters(topology, nodeMetrics, false)
}

/**
 * Whether this adapter draws on a pool the producer published `unified` —
 * the producer's classification, read from the pool this GPU names, never
 * inferred from byte figures and never from the absence of a meter. The
 * panel uses it to keep the two absences distinct: a unified adapter's VRAM
 * percentage dataset is never built (its figure is the one form a
 * proportion may never take), so its selection check omits the `vram-<id>`
 * key, while a discrete adapter whose meter is missing still reports the
 * gap — a true claim about a real absence of measurement.
 */
export function isGpuOnUnifiedPool(gpu: GpuInfo, topology: SystemTopology): boolean {
    const pool = topology.pools.find(candidate => candidate.id === gpu.poolId)
    return pool?.kind === 'unified'
}

/**
 * The shared pool's published capacity, for the unified tag's tooltip: the
 * host pool's own `totalBytes`, guarded positive, or absence. This is sourced
 * from the topology and never from a meter's ceiling: a host meter can be
 * absent because *usage* went unreported while the pool's `total_bytes` is
 * published in the same payload, and a tooltip sourced from the meter would
 * then claim the capacity has not been reported while it sits right there.
 * The `host` meter's ceiling may additionally fall back to the top-level RAM
 * figure, which is not a pool capacity — the tooltip must name what the pool
 * itself published, or say the capacity has not been reported.
 */
export function hostPoolPublishedBytes(topology: SystemTopology): number | undefined {
    const hostPool = topology.pools.find(pool => pool.id === 'host')
    return hostPool && hostPool.totalBytes > 0 ? hostPool.totalBytes : undefined
}
