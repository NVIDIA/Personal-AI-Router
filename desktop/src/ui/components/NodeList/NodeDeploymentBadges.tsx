// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useMemo } from 'react'
import { Text } from '@nvidia/foundations-react-core'
import { useEngineStatusStore } from '@/ui/stores/engine-status.store'
import {
    deploymentBadgeLabel,
    deploymentBadgeTitle,
    nodeDeploymentGroups
} from '@/ui/utils/engine-deployment'

/**
 * One pill per multi-machine group this node's engines report, shown beside
 * the node name like the Local badge, such as "SPARK CLUSTER · 2 NODES" for a
 * TensorFold endpoint split across two machines. Its own subscription keeps
 * engine status pushes from re-rendering the whole node card.
 */
export default function NodeDeploymentBadges({ nodeId }: { nodeId: string }) {
    const statuses = useEngineStatusStore(state => state.statusByNode.get(nodeId))
    const groups = useMemo(() => nodeDeploymentGroups(statuses), [statuses])

    return (
        <>
            {groups.map(group => (
                <Text
                    key={group.name}
                    kind="body/regular/xs"
                    className="shrink-0 max-w-[14rem] truncate rounded-full px-1.5 py-0.5 uppercase"
                    title={deploymentBadgeTitle(group)}
                    style={{
                        color: 'var(--text-color-secondary)',
                        backgroundColor:
                            'color-mix(in srgb, var(--text-color-secondary) 18%, transparent)',
                        letterSpacing: '0.04em',
                        lineHeight: 1
                    }}
                >
                    {deploymentBadgeLabel(group)}
                </Text>
            ))}
        </>
    )
}
