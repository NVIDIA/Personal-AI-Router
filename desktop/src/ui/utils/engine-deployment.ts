// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { EnabledEngineTypes, EngineDisplayNames } from '@/shared/constants/engines'
import type { EngineDeployment, EngineStatusData, EngineType } from '@/shared/types/engines'

/** One multi-machine group a node's engines report, with the engines that name it. */
interface NodeDeploymentGroup {
    name: string
    /** Every machine the group's engines name, in first-reported order. */
    nodes: string[]
    engines: EngineType[]
}

/**
 * The distinct multi-machine groups a node's engines report, one per group
 * name, in engine display order. Engines naming the same group share an entry
 * that lists each of them and every machine any of them names.
 */
export function nodeDeploymentGroups(
    statuses: ReadonlyMap<EngineType, EngineStatusData> | undefined
): NodeDeploymentGroup[] {
    if (!statuses) return []
    const groups = new Map<string, NodeDeploymentGroup>()
    for (const engineType of EnabledEngineTypes) {
        const deployment = statuses.get(engineType)?.deployment
        if (!deployment) continue
        const group = groups.get(deployment.name)
        if (!group) {
            groups.set(deployment.name, {
                name: deployment.name,
                nodes: [...deployment.nodes],
                engines: [engineType]
            })
            continue
        }
        group.engines.push(engineType)
        for (const node of deployment.nodes) {
            if (!group.nodes.includes(node)) group.nodes.push(node)
        }
    }
    return Array.from(groups.values())
}

/** The node badge's text, such as "Spark Cluster · 2 nodes". */
export function deploymentBadgeLabel(group: NodeDeploymentGroup): string {
    return `${group.name} · ${group.nodes.length} nodes`
}

/** The node badge's tooltip, such as "TensorFold runs across Spark, Spark2". */
export function deploymentBadgeTitle(group: NodeDeploymentGroup): string {
    const engines = group.engines.map(engineType => EngineDisplayNames[engineType])
    const subject =
        engines.length === 1
            ? `${engines[0]} runs`
            : `${engines.slice(0, -1).join(', ')} and ${engines[engines.length - 1]} run`
    return `${subject} across ${group.nodes.join(', ')}`
}

/** An engine toggle's tooltip, such as "Runs on Spark Cluster: Spark, Spark2". */
export function engineDeploymentTitle(deployment: EngineDeployment): string {
    return `Runs on ${deployment.name}: ${deployment.nodes.join(', ')}`
}

/** A served model's secondary text, such as "on Spark Cluster (Spark + Spark2)". */
export function modelDeploymentLabel(deployment: EngineDeployment): string {
    return `on ${deployment.name} (${deployment.nodes.join(' + ')})`
}
