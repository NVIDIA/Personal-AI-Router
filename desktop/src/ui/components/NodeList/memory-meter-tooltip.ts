// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { formatBytes } from '@/ui/utils/formatters'

/**
 * The unified tag's tooltip copy, in a module beside the row so the collapsed
 * card and the expanded section cannot disagree. Capacities are interpolated
 * from the published pool figure, never hardcoded. `MemoryMeterRow` is its
 * only production consumer; the copy test imports it from here.
 *
 * The `surface` parameter picks the row the copy describes: the host row
 * shows the pool's own figure (`'system'`), the gpuId row shows what the GPU
 * holds of that pool (`'gpu'`). Each surface still shows one figure — the
 * copy never claims two figures are on screen — and the two rows' figures
 * are never added: the host row measures the pool's occupancy, the adapter's
 * row measures what it holds of the pool, and on a Linux unified host the
 * producer publishes the same figure in both places. (This module once
 * carried a `'gpu'` surface that was deleted as dead code because the meter
 * builder emitted no meter for an adapter on a `unified` pool; the builder
 * now emits one, and the card renders the adapter's row, its ring, and this
 * copy together — so the surface is live again, keyed off the row's meter's
 * gpuId.)
 *
 * No sentence here may claim a mechanism as fact without naming the platform
 * that has it: the tag renders on every unified node's rows, including a
 * Linux one whose producer publishes no GPU ceiling at all — and publishes
 * the host's figure as the GPU's — and the renderer has no OS field on the
 * wire to branch on. See the copy notes below.
 *
 * The unknown-capacity branch is reachable, not defensive: callers source the
 * figure from the host pool's published `totalBytes`, and a unified meter's
 * own ceiling can come from the top-level RAM figure when the pool publishes
 * no total. A row can therefore carry the tag in a topology whose pool
 * published no capacity, and the sentence must say so — "has not been
 * reported" — rather than name a figure the pool never gave.
 */
export function unifiedMemoryTooltip(
    sharedPoolBytes: number | undefined,
    surface: 'system' | 'gpu'
): string {
    const opening =
        sharedPoolBytes === undefined
            ? 'The system and the GPUs draw on one memory pool whose capacity has not been reported.'
            : `The system and the GPUs draw on the same ${formatBytes(sharedPoolBytes, 1)} of memory.`
    if (surface === 'gpu') {
        // The gpuId row's figure: what the GPU holds of the pool. Both
        // mechanism sentences name their platform before claiming anything,
        // and neither restates the denominator or the budget — the copy
        // describes the figure, not the arithmetic. On a Linux unified host
        // the producer carries the host's used figure as the adapter's
        // (nvpair-node-info main.go), so both rows read the same number.
        return `${opening} This figure is what the GPU holds of that pool — not a memory of its own, and never added to the system figure. On macOS it counts memory the driver holds against its own limit and gives back only under pressure, so it can exceed the system figure. On a Linux unified host the producer publishes the system figure here, so both lines read the same number.`
    }
    // The host row's figure: the pool's own occupancy, counted by the OS.
    // The producer marks the host pool `unified` when at least one GPU draws
    // on it (services/nvpair-node-info/pools.go) while device pools serve the
    // rest, so no sentence may claim what "each GPU" or "every GPU" does —
    // the TUI's hasUnifiedGPU keeps the same discipline. The macOS-specific
    // claim survives as an explicit conditional, which is true everywhere.
    return `${opening} This figure is what this OS counts as used. On macOS the GPU figure counts memory the driver holds against its budget and gives back only under pressure, so it can exceed the system figure.`
}
