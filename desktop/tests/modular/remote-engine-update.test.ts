// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { JsonValue } from '@/electron/service-bridge/json-rpc-subprocess'
import { JsonRpcResponseError } from '@/electron/service-bridge/json-rpc-subprocess'
import { getModularBridgeState } from '@/electron/service-bridge/modular-state'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import { subscribePush } from '@/electron/service-bridge/push-bus'
import type { EngineType } from '@/shared/types/engines'

vi.mock('electron', () => ({
    app: { isPackaged: false, getAppPath: () => process.cwd() },
    BrowserWindow: { getAllWindows: () => [] }
}))
vi.mock('@/electron/window', () => ({ createOverviewWindow: vi.fn() }))

describe('applying a managed update on a peer', () => {
    const state = getModularBridgeState()
    const supervisor = getModularSupervisor()
    const offer = {
        installType: 'managed',
        currentVersion: '0.4.0',
        latestVersion: '0.5.0',
        releaseUrl: 'https://lmstudio.ai/changelog/lmstudio'
    }
    const status = { engine: 'lmstudio', installed: true, running: true, port: 1235 }
    const peerStatus = () =>
        state
            .getEngineInitialState()
            .statuses.find(s => s.nodeId === 'peer' && s.engineType === 'lm-studio')?.processStatus

    beforeEach(() => {
        state.setSelfId('self')
        state.setClusterPeerIds(new Set(['peer']))
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: {
                nodes: [
                    {
                        hostUuid: 'peer',
                        name: 'Peer',
                        ipAddress: '192.0.2.71',
                        port: 14318,
                        trusted: true,
                        clustered: true
                    }
                ]
            }
        })
        state.applyRemoteEngineFacts('peer', { engines: [status] })
        state.applyEngineUpdateCheck('peer', 'lm-studio', { updateAvailable: offer })
    })

    afterEach(() => {
        state.setEngineUpdateRefresher(undefined)
        state.setClusterPeerIds(new Set())
        state.replaceErrors([])
        vi.restoreAllMocks()
    })

    it('sends the update to the peer and rechecks its offer after completion', async () => {
        const refresh = vi.fn<(engineType?: EngineType, nodeId?: string) => void>()
        state.setEngineUpdateRefresher(refresh)
        const reply = Promise.withResolvers<JsonValue>()
        const call = vi.spyOn(supervisor, 'callProcess').mockReturnValue(reply.promise)
        vi.spyOn(supervisor, 'hasProcess').mockReturnValue(true)

        const applying = supervisor.installOrUpdateEngineRemote(
            'peer',
            'lmstudio',
            'lm-studio',
            'update'
        )
        expect(call).toHaveBeenCalledWith(
            'broker',
            'engine:remote-update',
            { node: 'peer', engine: 'lmstudio' },
            expect.any(Number)
        )
        expect(peerStatus()).toBe('installing')

        reply.resolve({ opId: 'update-1', status: { ...status, running: false } })
        await applying
        expect(peerStatus()).toBe('stopped')
        expect(state.getEngineInitialState().updateAvailable).toEqual([])
        expect(refresh).toHaveBeenCalledWith('lm-studio', 'peer')
        expect(call).toHaveBeenCalledWith('broker', 'errors:clear', {
            id: 'pair-ui:remote-update:lm-studio:peer'
        })
    })

    it('clears only the controller’s timeout after retry without waiting for peer error sync', async ({
        onTestFinished
    }) => {
        const push = vi.fn<Parameters<typeof subscribePush>[0]>()
        onTestFinished(subscribePush(push))
        const call = vi
            .spyOn(supervisor, 'callProcess')
            .mockRejectedValueOnce(new JsonRpcResponseError(-32000, 'response timed out'))
            .mockResolvedValue({ status })
        const peerFailure = {
            id: 'engine-manager:update-failed:lmstudio',
            nodeId: 'peer',
            engineType: 'lm-studio',
            operation: 'update',
            message: 'Engine failed readiness',
            timestamp: 1
        }
        const otherControllerFailure = {
            id: 'pair-ui:remote-update:lm-studio:peer',
            nodeId: 'other-controller',
            engineType: 'lm-studio',
            operation: 'remote-update',
            message: 'Connection lost',
            timestamp: 2
        }
        state.replaceErrors([peerFailure, otherControllerFailure])

        await supervisor.installOrUpdateEngineRemote('peer', 'lmstudio', 'lm-studio', 'update')

        expect(peerStatus()).toBe('running')
        expect(push).toHaveBeenCalledWith({
            channel: 'engines:progress-cleared',
            payload: { key: 'peer:lm-studio:install' }
        })
        expect(state.getEngineInitialState().updateAvailable).toEqual([
            { ...offer, engineType: 'lm-studio', nodeId: 'peer' }
        ])
        expect(state.getErrors()).toEqual([
            expect.objectContaining({
                id: 'pair-ui:remote-update:lm-studio:peer',
                message: expect.stringContaining('response timed out'),
                severity: 'error',
                nodeId: 'self',
                engineType: 'lm-studio',
                operation: 'remote-update',
                action: 'retry'
            }),
            peerFailure,
            otherControllerFailure
        ])

        await supervisor.installOrUpdateEngineRemote('peer', 'lmstudio', 'lm-studio', 'update')
        expect(call).toHaveBeenNthCalledWith(
            2,
            'broker',
            'engine:remote-update',
            {
                node: 'peer',
                engine: 'lmstudio'
            },
            expect.any(Number)
        )
        expect(state.getErrors()).toEqual([peerFailure, otherControllerFailure])
    })

    it('retires a controller timeout when the peer reports its own terminal failure', async () => {
        const peerFailure = {
            id: 'engine-manager:update-failed:lmstudio',
            nodeId: 'peer',
            operation: 'update',
            message: 'Engine failed readiness',
            timestamp: 1
        }
        state.replaceErrors([peerFailure])
        vi.spyOn(supervisor, 'callProcess')
            .mockRejectedValueOnce(new Error('response timed out'))
            .mockRejectedValueOnce(new JsonRpcResponseError(-32001, peerFailure.message))

        await supervisor.installOrUpdateEngineRemote('peer', 'lmstudio', 'lm-studio', 'update')
        expect(state.getErrors()).toHaveLength(2)
        await supervisor.installOrUpdateEngineRemote('peer', 'lmstudio', 'lm-studio', 'update')
        expect(state.getErrors()).toEqual([peerFailure])
    })

    it('publishes the peer’s update download progress and clears it on completion', ({
        onTestFinished
    }) => {
        const push = vi.fn<Parameters<typeof subscribePush>[0]>()
        onTestFinished(subscribePush(push))
        const frame = { node: 'peer', engine: 'lmstudio', op: 'update' }

        state.applyRemoteEngineProgress({ ...frame, stage: 'downloading', percent: 42 })
        expect(push).toHaveBeenCalledWith({
            channel: 'engines:progress-changed',
            payload: expect.objectContaining({
                nodeId: 'peer',
                engineType: 'lm-studio',
                operation: 'install',
                status: 'downloading',
                percent: 42
            })
        })

        state.applyRemoteEngineProgress({ ...frame, stage: 'done' })
        expect(push).toHaveBeenCalledWith({
            channel: 'engines:progress-cleared',
            payload: { key: 'peer:lm-studio:install' }
        })
    })
})
