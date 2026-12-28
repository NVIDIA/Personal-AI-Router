// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest'
import type { RadialMetric } from '@/ui/components/GpuRadialChartSvg'
import { syncAnimatedRings } from '@/ui/utils/ring-animation'

function ring(id: string, value: number): RadialMetric {
    return { id, value, color: '#000000', shown: true }
}

describe('syncAnimatedRings', () => {
    it('keeps a surviving ring in-flight value when a neighbour is withdrawn', () => {
        // The rings array is keyed by identity, and VRAM rings enter and
        // leave with their meters. The in-flight animation must carry each
        // ring's own value under its own key: a position-indexed array would
        // let the host ring start painting the departed VRAM ring's angle.
        const current = new Map([
            ['gpu-0', 40],
            ['gpu-0:memory', 70],
            ['host', 55]
        ])

        // The GPU lost its meter mid-session; utilization and host survive.
        syncAnimatedRings([ring('gpu-0', 10), ring('host', 20)], current)

        // Survivors keep their own in-flight values — not the departed
        // ring's, and not the new targets yet (the frame loop eases there).
        expect(current.get('gpu-0')).toBe(40)
        expect(current.get('host')).toBe(55)
        // The departed ring's entry is pruned so no later ring can pick it up.
        expect(current.has('gpu-0:memory')).toBe(false)
    })

    it('seeds a new ring at its own value', () => {
        // A ring that appears with its meter starts from its own angle: the
        // previous occupant of that position, if any, belonged to another id.
        const current = new Map([['cpu', 30]])

        syncAnimatedRings([ring('cpu', 30), ring('gpu-0:memory', 62.5)], current)

        expect(current.get('cpu')).toBe(30)
        expect(current.get('gpu-0:memory')).toBe(62.5)
    })

    it('prunes every entry when the last ring leaves', () => {
        // A node clear empties the array; nothing may linger under an id
        // that no surface draws, where a later different ring could inherit
        // its angle.
        const current = new Map([
            ['cpu', 12],
            ['host', 88]
        ])

        syncAnimatedRings([], current)

        expect(current.size).toBe(0)
    })
})
