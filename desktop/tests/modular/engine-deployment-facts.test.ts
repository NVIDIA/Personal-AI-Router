// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it, vi } from 'vitest'

vi.mock('electron', () => ({ BrowserWindow: { getAllWindows: () => [] } }))
vi.mock('@/electron/window', () => ({ createOverviewWindow: vi.fn() }))

import { getModularBridgeState } from '@/electron/service-bridge/modular-state'
import type { JsonObject, JsonValue } from '@/electron/service-bridge/json-rpc-subprocess'
import type { EngineStatusData } from '@/shared/types/engines'

const sparkCluster: JsonObject = { name: 'Spark Cluster', nodes: ['Spark', 'Spark2'] }

// Each case is a `deployment` value that is not a group name with two or more
// machine names, so the status must carry no deployment at all.
const malformedDeployments: [string, JsonValue][] = [
    ['null', null],
    ['a bare string', 'Spark Cluster'],
    ['an array', ['Spark', 'Spark2']],
    ['no name', { nodes: ['Spark', 'Spark2'] }],
    ['an empty name', { name: '', nodes: ['Spark', 'Spark2'] }],
    ['a numeric name', { name: 7, nodes: ['Spark', 'Spark2'] }],
    ['no nodes', { name: 'Spark Cluster' }],
    ['a single node', { name: 'Spark Cluster', nodes: ['Spark'] }],
    ['nodes given as a string', { name: 'Spark Cluster', nodes: 'Spark,Spark2' }],
    ['a numeric node', { name: 'Spark Cluster', nodes: ['Spark', 2] }],
    ['an empty node name', { name: 'Spark Cluster', nodes: ['Spark', ''] }]
]

/** A TensorFold `EngineStatus` as the engine manager reports it, with an optional deployment. */
function tensorFoldEntry(deployment?: JsonValue): JsonObject {
    const entry: JsonObject = {
        engine: 'tensorfold',
        display_name: 'TensorFold',
        installed: true,
        enabled: true,
        running: true,
        healthy: true,
        port: 8090
    }
    if (deployment !== undefined) entry.deployment = deployment
    return entry
}

function tensorFoldStatus(nodeId: string): EngineStatusData | undefined {
    return getModularBridgeState()
        .getEngineInitialState()
        .statuses.find(status => status.nodeId === nodeId && status.engineType === 'tensorfold')
}

/** Make a clustered peer known to the bridge so its engine facts are reported. */
function discoverPeer(peerId: string, ipAddress: string): void {
    getModularBridgeState().handleNotification({
        source: 'broker',
        method: 'discovery:nodes-changed',
        params: {
            nodes: [
                {
                    hostUuid: peerId,
                    name: 'Spark',
                    ipAddress,
                    port: 14318,
                    trusted: true,
                    clustered: true
                }
            ]
        }
    })
}

describe('local engine deployment', () => {
    it('keeps a valid deployment from the engine manager listing', () => {
        const state = getModularBridgeState()
        state.setSelfId('deployment-local-valid')

        state.applyEngineManagerList({ engines: [tensorFoldEntry(sparkCluster)] })

        expect(tensorFoldStatus('deployment-local-valid')?.deployment).toEqual({
            name: 'Spark Cluster',
            nodes: ['Spark', 'Spark2']
        })
    })

    it('reports no deployment when the engine declares none', () => {
        const state = getModularBridgeState()
        state.setSelfId('deployment-local-absent')

        state.applyEngineManagerList({ engines: [tensorFoldEntry()] })

        const status = tensorFoldStatus('deployment-local-absent')
        expect(status?.processStatus).toBe('running')
        expect(status?.deployment).toBeUndefined()
    })

    it.each(malformedDeployments)('ignores a deployment with %s', (_case, deployment) => {
        const state = getModularBridgeState()
        state.setSelfId('deployment-local-malformed')

        state.applyEngineManagerList({ engines: [tensorFoldEntry(deployment)] })

        const status = tensorFoldStatus('deployment-local-malformed')
        expect(status?.processStatus).toBe('running')
        expect(status?.deployment).toBeUndefined()
    })

    it('clears the deployment when a later status omits it', () => {
        const state = getModularBridgeState()
        state.setSelfId('deployment-local-cleared')
        state.applyEngineManagerList({ engines: [tensorFoldEntry(sparkCluster)] })

        state.applyEngineManagerStatus(tensorFoldEntry())

        expect(tensorFoldStatus('deployment-local-cleared')?.deployment).toBeUndefined()
    })
})

describe('peer engine deployment', () => {
    it('keeps a valid deployment from the peer engine listing', () => {
        const state = getModularBridgeState()
        state.setSelfId('deployment-peer-valid-self')
        discoverPeer('deployment-peer-valid', '192.0.2.81')

        state.applyRemoteEngineFacts('deployment-peer-valid', {
            engines: [tensorFoldEntry(sparkCluster)]
        })

        expect(tensorFoldStatus('deployment-peer-valid')?.deployment).toEqual({
            name: 'Spark Cluster',
            nodes: ['Spark', 'Spark2']
        })
    })

    it('reports no deployment when the peer engine declares none', () => {
        const state = getModularBridgeState()
        state.setSelfId('deployment-peer-absent-self')
        discoverPeer('deployment-peer-absent', '192.0.2.82')

        state.applyRemoteEngineFacts('deployment-peer-absent', { engines: [tensorFoldEntry()] })

        const status = tensorFoldStatus('deployment-peer-absent')
        expect(status?.processStatus).toBe('running')
        expect(status?.deployment).toBeUndefined()
    })

    it.each(malformedDeployments)('ignores a deployment with %s', (_case, deployment) => {
        const state = getModularBridgeState()
        state.setSelfId('deployment-peer-malformed-self')
        discoverPeer('deployment-peer-malformed', '192.0.2.83')

        state.applyRemoteEngineFacts('deployment-peer-malformed', {
            engines: [tensorFoldEntry(deployment)]
        })

        const status = tensorFoldStatus('deployment-peer-malformed')
        expect(status?.processStatus).toBe('running')
        expect(status?.deployment).toBeUndefined()
    })

    it('clears a cached deployment when the next peer listing omits it', () => {
        const state = getModularBridgeState()
        state.setSelfId('deployment-peer-cleared-self')
        discoverPeer('deployment-peer-cleared', '192.0.2.84')
        state.applyRemoteEngineFacts('deployment-peer-cleared', {
            engines: [tensorFoldEntry(sparkCluster)]
        })

        state.applyRemoteEngineFacts('deployment-peer-cleared', { engines: [tensorFoldEntry()] })

        expect(tensorFoldStatus('deployment-peer-cleared')?.deployment).toBeUndefined()
    })

    it('replaces a cached deployment from a peer start or stop reply', () => {
        const state = getModularBridgeState()
        state.setSelfId('deployment-peer-toggle-self')
        discoverPeer('deployment-peer-toggle', '192.0.2.85')
        state.applyRemoteEngineFacts('deployment-peer-toggle', {
            engines: [tensorFoldEntry(sparkCluster)]
        })

        state.applyRemoteEngineStatusResult(
            'deployment-peer-toggle',
            'tensorfold',
            tensorFoldEntry({ name: 'Spark Trio', nodes: ['Spark', 'Spark2', 'Spark3'] })
        )

        expect(tensorFoldStatus('deployment-peer-toggle')?.deployment).toEqual({
            name: 'Spark Trio',
            nodes: ['Spark', 'Spark2', 'Spark3']
        })
    })
})
