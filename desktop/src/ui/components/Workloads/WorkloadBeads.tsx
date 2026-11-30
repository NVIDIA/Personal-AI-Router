// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
import { memo, type CSSProperties } from 'react'
import type { Connection } from './WorkloadNodeConnections'
import { usePerformanceModeStore } from '@/ui/stores/performance-mode.store'
import './WorkloadBeads.css'

interface WorkloadBeadsProps {
    readonly connections: readonly Connection[]
}

type BeadStyle = CSSProperties & {
    '--bead-path': string
    '--bead-color': string
    '--bead-dur': string
}

/** Matches the dur="1s" of the SMIL bead animation this replaces. */
const BEAD_DURATION_MS = 1000

/** computeConnections can emit a placeholder path before layout settles. */
function hasUsablePath(path: string): boolean {
    return path.length > 0 && !path.includes('NaN')
}

/**
 * One composited div per running connection, travelling the same connector
 * path the SVG lines draw. Purely presentational: geometry arrives through
 * props, nothing is scheduled here.
 */
function WorkloadBeads({ connections }: WorkloadBeadsProps) {
    // Performance mode skips the layer entirely — not just the animation — so
    // the per-connection `--bead-path` style computation never runs either.
    const performanceMode = usePerformanceModeStore(state => state.enabled)
    if (performanceMode) {
        return null
    }
    const beads = connections.filter(
        connection => connection.isRunning && hasUsablePath(connection.path)
    )
    if (beads.length === 0) {
        return null
    }
    return (
        <div className="workload-bead-layer" aria-hidden="true">
            {beads.map(connection => {
                const style: BeadStyle = {
                    '--bead-path': `path("${connection.path}")`,
                    '--bead-color': connection.color,
                    '--bead-dur': `${BEAD_DURATION_MS}ms`
                }
                return (
                    <div
                        key={`${connection.workloadId}-${connection.nodeId}`}
                        className={
                            connection.animateForward
                                ? 'workload-bead'
                                : 'workload-bead workload-bead--reverse'
                        }
                        style={style}
                    />
                )
            })}
        </div>
    )
}

export default memo(WorkloadBeads)
