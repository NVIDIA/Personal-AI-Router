// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, expect, it, vi } from 'vitest'
import type { NodeItemMetrics } from '@/shared/types/metrics'
import type { PerformanceMetric } from '@/ui/types/types'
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
            gpuVramUsage: []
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

// Chart history is where an absent reading is either preserved or lost: recorded
// as a zero it renders a GPU the node could not measure as flat idle, and the
// renderer has no way to tell that apart from a card that is genuinely idle.
it('records a GPU reading the node did not measure as a gap, not as zero', () => {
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
        id: 'partly-unmeasured-node',
        current: {
            timestamp,
            cpuUtilization: 7,
            memoryUsage: 25,
            gpuUtilization: [{ id: 'measured-gpu', value: 60 }, { id: 'unread-gpu' }],
            gpuVramUsage: [{ id: 'measured-gpu', value: 25 }, { id: 'unread-gpu' }]
        },
        historical: []
    })
    if (!deliver) throw new Error('metrics subscription was not installed')
    deliver(sample(10_000))

    const history = useMetricsStore.getState().nodeMetrics.get('partly-unmeasured-node')
    const latest = (gpuId: string): PerformanceMetric | undefined => {
        const data = history?.gpuUtilization.find(entry => entry.id === gpuId)?.data
        return data && data.length > 0 ? data[data.length - 1] : undefined
    }
    expect(latest('measured-gpu')?.value).toBe(60)
    expect(latest('unread-gpu')?.value).toBeUndefined()
})

// A node's 60-point window opens the moment it is first seen, so almost all of it
// describes time nobody observed. Filled with zeros it plots a confident flat idle
// line for a minute after every reconnect, node re-add, and app restart, which is
// the claim this change set exists to stop making.
it('leaves the unobserved part of a new series unmeasured rather than zero', () => {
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
        id: 'newly-seen-node',
        current: {
            timestamp,
            cpuUtilization: 7,
            memoryUsage: 25,
            gpuUtilization: [{ id: 'measured-gpu', value: 60 }],
            gpuVramUsage: [{ id: 'measured-gpu', value: 25 }]
        },
        historical: []
    })
    if (!deliver) throw new Error('metrics subscription was not installed')
    deliver(sample(10_000))

    const history = useMetricsStore.getState().nodeMetrics.get('newly-seen-node')
    const cpu = history?.cpuUtilization ?? []
    const gpu = history?.gpuUtilization.find(entry => entry.id === 'measured-gpu')?.data ?? []

    expect(cpu).toHaveLength(60)
    expect(cpu[cpu.length - 1]).toEqual({ timestamp: 10_000, value: 7 })
    expect(cpu.slice(0, -1).every(entry => entry.value === undefined)).toBe(true)

    expect(gpu[gpu.length - 1]).toEqual({ timestamp: 10_000, value: 60 })
    expect(gpu.slice(0, -1).every(entry => entry.value === undefined)).toBe(true)
})
