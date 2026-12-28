// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest'
import type { PerformanceMetric } from '@/ui/types/types'
import {
    formatBytesAtPercent,
    formatMetricPercent,
    latestMetricValue
} from '@/ui/utils/metric-value'

// The node reports what it measured and stays silent about what it did not, so a
// missing reading has to stay missing on the way to the screen. Rendered as a
// zero, an unmeasured GPU looks like the idlest card in the cluster.
describe('latest metric value', () => {
    const reading = (value: number | undefined, timestamp = 1_000): PerformanceMetric[] => [
        { timestamp: timestamp - 1000, value: 55 },
        { timestamp, value }
    ]

    it('returns a measured reading, including a measured zero', () => {
        expect(latestMetricValue(reading(34))).toBe(34)
        expect(latestMetricValue(reading(0))).toBe(0)
    })

    it('returns nothing when the newest reading was never measured', () => {
        expect(latestMetricValue(reading(undefined))).toBeUndefined()
    })

    it('returns nothing when no reading arrived yet', () => {
        expect(latestMetricValue([])).toBeUndefined()
    })
})

describe('percentage display', () => {
    it('prints a measured reading as a whole percentage', () => {
        expect(formatMetricPercent(7.4)).toBe('7%')
        expect(formatMetricPercent(0)).toBe('0%')
    })

    // '—' is the placeholder this app already uses for values nothing reported,
    // as in the cluster member's joined-at column.
    it('prints a placeholder instead of zero for an unmeasured reading', () => {
        expect(formatMetricPercent(undefined)).toBe('—')
    })
})

describe('bytes derived from a percentage', () => {
    it('converts a measured percentage against the device total', () => {
        expect(formatBytesAtPercent(50, 8 * 1024 ** 3)).toBe('4 GB')
        expect(formatBytesAtPercent(0, 8 * 1024 ** 3)).toBe('0 B')
    })

    it('prints a placeholder instead of a used amount that was never measured', () => {
        expect(formatBytesAtPercent(undefined, 8 * 1024 ** 3)).toBe('—')
    })
})
