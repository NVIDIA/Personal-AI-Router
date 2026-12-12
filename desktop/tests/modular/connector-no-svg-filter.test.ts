// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
import { readFileSync } from 'node:fs'
import { fileURLToPath } from 'node:url'
import { expect, it } from 'vitest'

/**
 * The connector's job-card stack slides via react-flip-toolkit, and the lines
 * follow the cards every frame. A Gaussian-blur *filter* on those paths then
 * re-rasterizes per frame, which measured as ~70% GPU spikes on job submit
 * (the un-filtered steady cost of the same filter was ~zero - motion is what
 * makes filters expensive). The glow is therefore drawn as a wide translucent
 * stroke under the line, and this file must not reintroduce an SVG filter.
 */
it('draws the connector glow without any SVG filter', () => {
    const source = readFileSync(
        fileURLToPath(
            new URL(
                '../../src/ui/components/Workloads/WorkloadNodeConnections.tsx',
                import.meta.url
            )
        ),
        'utf8'
    )
    expect(source).not.toMatch(/filter=|<filter|feGaussianBlur/)
})
