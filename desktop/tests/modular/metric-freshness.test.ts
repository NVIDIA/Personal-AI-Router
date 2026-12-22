// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest'
import type { NodeMetricsHistory } from '@/ui/stores/metrics.store'
import { currentFigure, latestFrameTimestamp } from '@/ui/utils/metric-freshness'

function nodeHistory(overrides: Partial<NodeMetricsHistory> = {}): NodeMetricsHistory {
    return {
        gpuUtilization: [],
        gpuVramUsage: [],
        gpuVramUsedBytes: [],
        cpuUtilization: [],
        memoryUsage: [],
        memoryUsedBytes: [],
        memoryAvailableBytes: [],
        ...overrides
    }
}

const clock = (timestamps: number[]) => timestamps.map(timestamp => ({ timestamp, value: 0 }))

describe('latestFrameTimestamp', () => {
    it('reads the newest cpuUtilization point as the node latest accepted frame', () => {
        // The store pushes cpuUtilization on every accepted frame (the bridge
        // always supplies a number), so its newest timestamp is the frame
        // clock — the same one the store's out-of-order guard reads.
        const history = nodeHistory({ cpuUtilization: clock([1_000, 2_000, 3_000]) })

        expect(latestFrameTimestamp(history)).toBe(3_000)
    })

    it('is undefined without a history, before the first frame and after a clear', () => {
        // No clock means nothing to be fresh against: every figure reads as
        // absence rather than being guessed at.
        expect(latestFrameTimestamp(undefined)).toBeUndefined()
        expect(latestFrameTimestamp(nodeHistory())).toBeUndefined()
    })
})

describe('currentFigure', () => {
    it('returns the newest value only when its point came from the latest frame', () => {
        const data = [
            { timestamp: 1_000, value: 10 },
            { timestamp: 2_000, value: 20 }
        ]

        expect(currentFigure(data, 2_000)).toBe(20)
    })

    it('reads a newest point from an earlier frame as absence', () => {
        // The figure is neither true-now nor absent: it is frozen-but-true.
        // Surfaces render it as absence, and the next frame that carries the
        // figure stamps it with the clock and resumes rendering it.
        const data = [
            { timestamp: 1_000, value: 10 },
            { timestamp: 2_000, value: 20 }
        ]

        expect(currentFigure(data, 3_000)).toBeUndefined()
    })

    it('keeps a measured zero as a figure', () => {
        // Zero is a reading, not an absence: the rule gates on the frame the
        // point came from, never on its size.
        const data = [{ timestamp: 2_000, value: 0 }]

        expect(currentFigure(data, 2_000)).toBe(0)
    })

    it('is undefined for an empty series, a missing series, or a missing clock', () => {
        // The three absence shapes the meters meet: nothing measured yet, no
        // entry at all, and no frame clock to judge freshness against.
        expect(currentFigure([], 2_000)).toBeUndefined()
        expect(currentFigure(undefined, 2_000)).toBeUndefined()
        expect(currentFigure([{ timestamp: 2_000, value: 5 }], undefined)).toBeUndefined()
    })
})
