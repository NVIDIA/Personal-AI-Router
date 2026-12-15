// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { handleServiceBridgeInvoke } from '@/electron/service-bridge/empty-handlers'
import { getModularBridgeState } from '@/electron/service-bridge/modular-state'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import { subscribeEngineUpdateNotifications } from '@/electron/updater/engine-update-notification'
import { dismissOverviewMessage, showOverviewMessage } from '@/electron/window'
import type { EngineUpdateNoticeTarget } from '@/shared/types/engines'

vi.mock('electron', () => ({
    app: { isPackaged: false, getAppPath: () => process.cwd() },
    BrowserWindow: { getAllWindows: () => [] }
}))
vi.mock('@/electron/window', () => ({
    dismissOverviewMessage: vi.fn(),
    showOverviewMessage: vi.fn()
}))

describe('engine update notice dismissal', () => {
    const state = getModularBridgeState()
    const update = {
        currentVersion: '1.0',
        latestVersion: '1.1',
        installType: 'managed',
        releaseUrl: 'https://example.com/release'
    }
    const status = { engine: 'ollama', installed: true, update }
    let unsubscribe: () => void

    beforeEach(() => {
        state.setSelfId('self')
        state.setClusterPeerIds(new Set(['peer']))
        unsubscribe = subscribeEngineUpdateNotifications(id => id)
    })
    afterEach(() => {
        unsubscribe()
        state.clearEngineUpdates()
        state.setClusterPeerIds(new Set())
        vi.restoreAllMocks()
        vi.clearAllMocks()
    })

    it('withdraws the acknowledged notice and keeps independent offers available', () => {
        const otherEngine = { ...status, engine: 'lmstudio', updateNoticeDismissed: false }
        state.applyRemoteEngineFacts('peer', {
            engines: [{ ...status, updateNoticeDismissed: false }, otherEngine]
        })
        expect(showOverviewMessage).toHaveBeenCalledWith(
            expect.objectContaining({
                dismissUpdate: { nodeId: 'peer', engineType: 'ollama', latestVersion: '1.1' }
            })
        )
        state.applyEngineManagerStatus({ ...status, updateNoticeDismissed: false })
        state.applyRemoteEngineFacts('peer', {
            engines: [{ ...status, updateNoticeDismissed: true }, otherEngine]
        })
        expect(dismissOverviewMessage).toHaveBeenCalledExactlyOnceWith(
            'engine-update:peer:ollama:1.1'
        )
        expect(state.getEngineInitialState().updateAvailable).toEqual(
            expect.arrayContaining([
                expect.objectContaining({
                    nodeId: 'peer',
                    engineType: 'lm-studio',
                    noticeDismissed: false
                }),
                expect.objectContaining({
                    nodeId: 'peer',
                    latestVersion: '1.1',
                    noticeDismissed: true
                }),
                expect.objectContaining({
                    nodeId: 'self',
                    latestVersion: '1.1',
                    noticeDismissed: false
                })
            ])
        )
        state.applyRemoteEngineFacts('peer', {
            engines: [
                {
                    ...status,
                    update: { ...update, latestVersion: '1.2' },
                    updateNoticeDismissed: false
                }
            ]
        })
        expect(showOverviewMessage).toHaveBeenLastCalledWith(
            expect.objectContaining({ id: 'engine-update:peer:ollama:1.2' })
        )
    })

    it('suppresses a previously acknowledged offer on reconnect and keeps older peers locally dismissible', () => {
        state.applyRemoteEngineFacts('peer', {
            engines: [{ ...status, updateNoticeDismissed: true }]
        })
        expect(showOverviewMessage).not.toHaveBeenCalled()
        state.applyEngineManagerStatus(status)
        expect(showOverviewMessage).toHaveBeenCalledTimes(1)
        expect(vi.mocked(showOverviewMessage).mock.calls[0][0].dismissUpdate).toBeUndefined()
    })

    it('sends the selected version to its owner and reports a failed acknowledgment', async () => {
        const rpc = vi.spyOn(getModularSupervisor(), 'callProcess').mockResolvedValue(null)
        const request: EngineUpdateNoticeTarget = {
            nodeId: 'self',
            engineType: 'ollama',
            latestVersion: '1.1'
        }
        await handleServiceBridgeInvoke('engines:dismiss-update-notice', request)
        expect(rpc).toHaveBeenLastCalledWith('broker', 'engine:dismiss-update-notice', {
            engine: 'ollama',
            latestVersion: '1.1'
        })
        rpc.mockRejectedValueOnce(new Error('peer offline'))
        await expect(
            handleServiceBridgeInvoke('engines:dismiss-update-notice', {
                ...request,
                nodeId: 'peer'
            })
        ).rejects.toThrow('peer offline')
        expect(rpc).toHaveBeenLastCalledWith('broker', 'engine:remote-dismiss-update-notice', {
            engine: 'ollama',
            latestVersion: '1.1',
            node: 'peer'
        })
        await expect(
            handleServiceBridgeInvoke('engines:dismiss-update-notice', {
                ...request,
                nodeId: 'departed'
            })
        ).rejects.toThrow('no longer in the cluster')
        expect(rpc).toHaveBeenCalledTimes(2)
    })
})
