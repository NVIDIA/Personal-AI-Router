// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, expect, it, vi } from 'vitest'
import type { NodeItemMetrics } from '@/shared/types/metrics'
import { useMetricsStore } from '@/ui/stores/metrics.store'

afterEach(() => {
    useMetricsStore.getState().cleanup()
    useMetricsStore.getState().clearAll()
    vi.unstubAllGlobals()
})

// The renderer independently protects chart history even if duplicate or
// out-of-order events reach it from the main-process bridge.
it('appends only newer observations, including readings with unchanged values', () => {
    let deliver: ((metrics: NodeItemMetrics) => void) | undefined
    const onUpdate = vi.fn<Window['pairApi']['metrics']['onUpdate']>(handler => {
        deliver = handler
        return () => {
            deliver = undefined
        }
    })
    const onRemove = vi.fn<Window['pairApi']['nodes']['onRemove']>(() => () => {})
    vi.stubGlobal('window', { pairApi: { nodes: { onRemove }, metrics: { onUpdate } } })
    useMetricsStore.getState().initialize()

    const sample = (timestamp: number): NodeItemMetrics => ({
        id: 'sampled-node',
        current: {
            timestamp,
            cpuUtilization: 7,
            memoryUsage: 25,
            gpuUtilization: [],
            gpuVramUsage: [],
            gpuVramUsedBytes: [],
            memoryUsedBytes: 0,
            memoryAvailableBytes: undefined,
            signature: 'sampled-definition'
        },
        historical: []
    })
    if (!deliver) throw new Error('metrics subscription was not installed')
    deliver(sample(10_000))
    const generation = useMetricsStore.getState().generation

    deliver(sample(10_000))
    deliver(sample(9_999))
    expect(useMetricsStore.getState().generation).toBe(generation)

    deliver(sample(12_000))
    const history = useMetricsStore.getState().nodeMetrics.get('sampled-node')
    expect(history?.cpuUtilization.slice(-2)).toEqual([
        { timestamp: 10_000, value: 7 },
        { timestamp: 12_000, value: 7 }
    ])
})

// A changed metric definition means the retained memory points were measured
// against different ceilings; the utilization series must survive the restart
// because the out-of-order guard reads `cpuUtilization`'s last timestamp.
it('restarts only the memory series when the metric signature changes', () => {
    let deliver: ((metrics: NodeItemMetrics) => void) | undefined
    const onUpdate = vi.fn<Window['pairApi']['metrics']['onUpdate']>(handler => {
        deliver = handler
        return () => {
            deliver = undefined
        }
    })
    const onRemove = vi.fn<Window['pairApi']['nodes']['onRemove']>(() => () => {})
    vi.stubGlobal('window', { pairApi: { nodes: { onRemove }, metrics: { onUpdate } } })
    useMetricsStore.getState().initialize()

    const gpuId = 'sampled-node:gpu:0'
    const sample = (
        timestamp: number,
        signature: string,
        memoryUsedBytes: number
    ): NodeItemMetrics => ({
        id: 'sampled-node',
        current: {
            timestamp,
            cpuUtilization: 7,
            memoryUsage: 25,
            gpuUtilization: [{ id: gpuId, value: 40 }],
            gpuVramUsage: [{ id: gpuId, value: 50 }],
            gpuVramUsedBytes: [{ id: gpuId, value: memoryUsedBytes * 2 }],
            memoryUsedBytes,
            memoryAvailableBytes: undefined,
            signature
        },
        historical: []
    })
    if (!deliver) throw new Error('metrics subscription was not installed')
    deliver(sample(10_000, 'ceiling-a', 100))
    deliver(sample(11_000, 'ceiling-a', 200))
    deliver(sample(12_000, 'ceiling-a', 300))

    // A same-signature push appends rather than restarts.
    const appended = useMetricsStore.getState().nodeMetrics.get('sampled-node')
    expect(appended?.memoryUsedBytes.slice(-2)).toEqual([
        { timestamp: 11_000, value: 200 },
        { timestamp: 12_000, value: 300 }
    ])

    deliver(sample(13_000, 'ceiling-b', 400))
    const history = useMetricsStore.getState().nodeMetrics.get('sampled-node')

    // Every memory series restarted at the new definition: the new sample is
    // the last point and the point before it is a prefill zero, not an
    // earlier-ceiling sample.
    expect(history?.memoryUsedBytes.slice(-2)).toEqual([
        { timestamp: 12_000, value: 0 },
        { timestamp: 13_000, value: 400 }
    ])
    expect(history?.memoryUsage.slice(-2)).toEqual([
        { timestamp: 12_000, value: 0 },
        { timestamp: 13_000, value: 25 }
    ])
    expect(history?.gpuVramUsedBytes[0].data.slice(-2)).toEqual([
        { timestamp: 12_000, value: 0 },
        { timestamp: 13_000, value: 800 }
    ])
    expect(history?.gpuVramUsage[0].data.slice(-2)).toEqual([
        { timestamp: 12_000, value: 0 },
        { timestamp: 13_000, value: 50 }
    ])

    // The utilization series were never rebuilt: they still carry the
    // earlier-ceiling observations alongside the new sample.
    expect(history?.cpuUtilization).toContainEqual({ timestamp: 10_000, value: 7 })
    expect(history?.cpuUtilization).toContainEqual({ timestamp: 12_000, value: 7 })
    expect(history?.cpuUtilization.slice(-1)).toEqual([{ timestamp: 13_000, value: 7 }])
    expect(history?.gpuUtilization[0].data).toContainEqual({ timestamp: 10_000, value: 40 })
    expect(history?.gpuUtilization[0].data).toContainEqual({ timestamp: 12_000, value: 40 })
    expect(history?.gpuUtilization[0].data.slice(-1)).toEqual([{ timestamp: 13_000, value: 40 }])
})

// The bridge preserves absence: a GPU the node never sampled arrives with
// `value: undefined`. The store must keep that absence visible — one entry per
// GPU for the positional alignment, but no points until a real value arrives,
// and never a synthetic zero standing in for a figure the node did not report.
it('keeps series empty while their frames carry no value, and records values when they arrive', () => {
    let deliver: ((metrics: NodeItemMetrics) => void) | undefined
    const onUpdate = vi.fn<Window['pairApi']['metrics']['onUpdate']>(handler => {
        deliver = handler
        return () => {
            deliver = undefined
        }
    })
    const onRemove = vi.fn<Window['pairApi']['nodes']['onRemove']>(() => () => {})
    vi.stubGlobal('window', { pairApi: { nodes: { onRemove }, metrics: { onUpdate } } })
    useMetricsStore.getState().initialize()

    const gpuId = 'absent-node:gpu:0'
    const frame = (
        timestamp: number,
        values: {
            gpuVramUsage: number | undefined
            gpuVramUsedBytes: number | undefined
            memoryUsage: number | undefined
            memoryUsedBytes: number | undefined
        }
    ): NodeItemMetrics => ({
        id: 'absent-node',
        current: {
            timestamp,
            cpuUtilization: 7,
            memoryUsage: values.memoryUsage,
            gpuUtilization: [{ id: gpuId, value: 40 }],
            gpuVramUsage: [{ id: gpuId, value: values.gpuVramUsage }],
            gpuVramUsedBytes: [{ id: gpuId, value: values.gpuVramUsedBytes }],
            memoryUsedBytes: values.memoryUsedBytes,
            memoryAvailableBytes: undefined,
            signature: 'absent-definition'
        },
        historical: []
    })
    if (!deliver) throw new Error('metrics subscription was not installed')

    // The first frames carry no usage figure for the GPU or the host.
    deliver(
        frame(10_000, {
            gpuVramUsage: undefined,
            gpuVramUsedBytes: undefined,
            memoryUsage: undefined,
            memoryUsedBytes: undefined
        })
    )
    let history = useMetricsStore.getState().nodeMetrics.get('absent-node')
    // The entries exist — positional alignment intact — but hold no points:
    // absence, not fabricated zeros. The utilization series is unaffected:
    // the bridge always supplies it.
    expect(history?.gpuVramUsage).toEqual([{ id: gpuId, data: [] }])
    expect(history?.gpuVramUsedBytes).toEqual([{ id: gpuId, data: [] }])
    expect(history?.memoryUsage).toEqual([])
    expect(history?.memoryUsedBytes).toEqual([])
    expect(history?.gpuUtilization[0].data.slice(-1)).toEqual([{ timestamp: 10_000, value: 40 }])

    // A later frame carries the figures: the series start empty and receive
    // the real points — the prefill path did not restart history, and the
    // empty stretch is not backfilled with zeros.
    deliver(
        frame(11_000, {
            gpuVramUsage: 50,
            gpuVramUsedBytes: 1024,
            memoryUsage: 25,
            memoryUsedBytes: 2048
        })
    )
    history = useMetricsStore.getState().nodeMetrics.get('absent-node')
    expect(history?.gpuVramUsedBytes[0].data).toEqual([{ timestamp: 11_000, value: 1024 }])
    expect(history?.gpuVramUsage[0].data).toEqual([{ timestamp: 11_000, value: 50 }])
    expect(history?.memoryUsedBytes).toEqual([{ timestamp: 11_000, value: 2048 }])
    expect(history?.memoryUsage).toEqual([{ timestamp: 11_000, value: 25 }])
})

// Headroom moves every tick without touching the metric signature, so it
// gets its own retained series and must age the way usage does: a frame
// carrying a figure appends a point, a frame carrying none records nothing
// (the stalled figure ages out on the frame clock instead of persisting),
// and a signature change restarts the series prefilled from the triggering
// frame — exactly the contract the other memory series live by.
it('retains memory headroom per frame, records nothing when a frame carries none, and restarts with the signature', () => {
    let deliver: ((metrics: NodeItemMetrics) => void) | undefined
    const onUpdate = vi.fn<Window['pairApi']['metrics']['onUpdate']>(handler => {
        deliver = handler
        return () => {
            deliver = undefined
        }
    })
    const onRemove = vi.fn<Window['pairApi']['nodes']['onRemove']>(() => () => {})
    vi.stubGlobal('window', { pairApi: { nodes: { onRemove }, metrics: { onUpdate } } })
    useMetricsStore.getState().initialize()

    const frame = (
        nodeId: string,
        timestamp: number,
        signature: string,
        memoryAvailableBytes: number | undefined
    ): NodeItemMetrics => ({
        id: nodeId,
        current: {
            timestamp,
            cpuUtilization: 7,
            memoryUsage: 25,
            gpuUtilization: [],
            gpuVramUsage: [],
            gpuVramUsedBytes: [],
            memoryUsedBytes: 0,
            memoryAvailableBytes,
            signature
        },
        historical: []
    })
    if (!deliver) throw new Error('metrics subscription was not installed')

    // The first frame carries a figure: the fresh history is prefilled from
    // it, with the frame's value as the newest point.
    deliver(frame('headroom-node', 10_000, 'ceiling-a', 8192))
    let history = useMetricsStore.getState().nodeMetrics.get('headroom-node')
    expect(history?.memoryAvailableBytes.slice(-2)).toEqual([
        { timestamp: 9_000, value: 0 },
        { timestamp: 10_000, value: 8192 }
    ])

    // A same-signature frame with a new figure appends.
    deliver(frame('headroom-node', 11_000, 'ceiling-a', 4096))
    history = useMetricsStore.getState().nodeMetrics.get('headroom-node')
    expect(history?.memoryAvailableBytes.slice(-1)).toEqual([{ timestamp: 11_000, value: 4096 }])

    // A frame carrying no figure records nothing: the last point keeps its
    // timestamp, so the freshness rule ages the stalled figure out instead
    // of the store persisting a fresh zero.
    deliver(frame('headroom-node', 12_000, 'ceiling-a', undefined))
    history = useMetricsStore.getState().nodeMetrics.get('headroom-node')
    expect(history?.memoryAvailableBytes.slice(-1)).toEqual([{ timestamp: 11_000, value: 4096 }])

    // A changed metric definition restarts the series prefilled from the
    // triggering frame, exactly as the other memory series are: the point
    // before the new sample is a prefill zero, not the older definition's
    // last figure.
    deliver(frame('headroom-node', 13_000, 'ceiling-b', 2048))
    history = useMetricsStore.getState().nodeMetrics.get('headroom-node')
    expect(history?.memoryAvailableBytes.slice(-2)).toEqual([
        { timestamp: 12_000, value: 0 },
        { timestamp: 13_000, value: 2048 }
    ])

    // A restart whose triggering frame carries no figure empties the series:
    // absence, not the earlier definition's points and not 60 zeros.
    deliver(frame('headroom-node', 14_000, 'ceiling-c', undefined))
    history = useMetricsStore.getState().nodeMetrics.get('headroom-node')
    expect(history?.memoryAvailableBytes).toEqual([])

    // A node whose first frame carries no figure starts empty as well: the
    // prefill stands in for a past the node did not report, and headroom it
    // never published gets no synthetic zeros.
    deliver(frame('silent-node', 10_000, 'ceiling-a', undefined))
    history = useMetricsStore.getState().nodeMetrics.get('silent-node')
    expect(history?.memoryAvailableBytes).toEqual([])
})
