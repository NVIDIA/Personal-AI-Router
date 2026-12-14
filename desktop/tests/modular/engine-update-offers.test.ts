// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { getModularBridgeState } from '@/electron/service-bridge/modular-state'
import { subscribePush } from '@/electron/service-bridge/push-bus'

vi.mock('electron', () => ({ BrowserWindow: { getAllWindows: () => [] } }))

const available = {
    currentVersion: '1.0.0',
    latestVersion: '1.2.0',
    releaseUrl: 'https://github.com/ollama/ollama/releases/tag/v1.2.0',
    installType: 'managed'
}

describe('engine update offers reported by an engine manager', () => {
    const state = getModularBridgeState()
    let unsubscribe: (() => void) | undefined

    beforeEach(() => {
        state.setClusterPeerIds(new Set())
        state.setSelfId('local')
        state.applyEngineManagerList({ engines: [{ engine: 'ollama', installed: true }] })
    })
    afterEach(() => {
        unsubscribe?.()
        unsubscribe = undefined
        state.clearEngineUpdates()
    })

    it('publishes an offer once and clears it when a later status carries none', () => {
        const patches: (string | null)[] = []
        unsubscribe = subscribePush(event => {
            if (
                event.channel === 'engines:state-changed' &&
                event.payload.updateAvailable !== undefined
            ) {
                patches.push(event.payload.updateAvailable?.latestVersion ?? null)
            }
        })
        const status = { engine: 'ollama', installed: true, update: available }

        state.applyEngineManagerStatus(status)
        state.applyEngineManagerStatus(status)
        expect(state.getEngineInitialState().updateAvailable).toEqual([
            { ...available, nodeId: 'local', engineType: 'ollama' }
        ])
        expect(patches).toEqual(['1.2.0'])

        state.applyEngineManagerStatus({ engine: 'ollama', installed: true })
        expect(state.getEngineInitialState().updateAvailable).toEqual([])
        expect(patches).toEqual(['1.2.0', null])
    })

    it('publishes a failed check separately from the confirmed offer and clears it on recovery', () => {
        const failure = {
            reason: 'github-rate-limit',
            lastSuccessAt: 1796810400000,
            nextRetryAt: 1796814000000
        }
        const status = { engine: 'ollama', installed: true, update: available }
        const reasons: (string | undefined)[] = []
        unsubscribe = subscribePush(event => {
            if (
                event.channel === 'engines:state-changed' &&
                event.payload.status?.engineType === 'ollama'
            ) {
                reasons.push(event.payload.status.updateCheckFailure?.reason)
            }
        })
        state.applyEngineManagerStatus({ ...status, updateCheckFailure: failure })
        const initial = state.getEngineInitialState()
        expect(
            initial.statuses.find(item => item.engineType === 'ollama')?.updateCheckFailure
        ).toEqual(failure)
        expect(initial.updateAvailable).toHaveLength(1)
        state.applyEngineManagerStatus(status)
        expect(reasons).toEqual(['github-rate-limit', undefined])
        expect(
            state.getEngineInitialState().statuses.find(item => item.engineType === 'ollama')
                ?.updateCheckFailure
        ).toBeUndefined()
    })

    it('keeps offers independent per engine and drops the offer of an engine that is no longer listed', () => {
        const lmStudio = {
            currentVersion: '0.4.0',
            latestVersion: '0.4.1',
            releaseUrl: 'https://lmstudio.ai/changelog',
            downloadUrl: 'https://lmstudio.ai/download',
            installType: 'external'
        }
        state.applyEngineManagerList({
            engines: [
                { engine: 'ollama', installed: true, update: available },
                { engine: 'lmstudio', installed: true, update: lmStudio },
                { engine: 'llamacpp', installed: true }
            ]
        })
        expect(state.getEngineInitialState().updateAvailable).toEqual([
            { ...available, nodeId: 'local', engineType: 'ollama' },
            { ...lmStudio, nodeId: 'local', engineType: 'lm-studio' }
        ])

        state.applyEngineManagerList({
            engines: [{ engine: 'ollama', installed: true, update: available }]
        })
        expect(state.getEngineInitialState().updateAvailable).toEqual([
            { ...available, nodeId: 'local', engineType: 'ollama' }
        ])
    })

    it('scopes a peer’s offer to that peer and drops it when the peer leaves the cluster', () => {
        state.setClusterPeerIds(new Set(['peer']))
        state.applyRemoteEngineFacts('peer', {
            engines: [{ engine: 'ollama', installed: true, update: available }]
        })
        expect(state.getEngineInitialState().updateAvailable).toEqual([
            { ...available, nodeId: 'peer', engineType: 'ollama' }
        ])

        state.setClusterPeerIds(new Set())
        expect(state.getEngineInitialState().updateAvailable).toEqual([])
    })

    it('ignores an offer from a status that arrives after its peer left the cluster', () => {
        state.setClusterPeerIds(new Set(['peer']))
        state.setClusterPeerIds(new Set())

        state.applyRemoteEngineFacts('peer', {
            engines: [{ engine: 'ollama', installed: true, update: available }]
        })
        state.applyRemoteEngineStatusResult('peer', 'ollama', {
            engine: 'ollama',
            installed: true,
            update: available
        })

        expect(state.getEngineInitialState().updateAvailable).toEqual([])
    })

    it('requires a valid vendor download link for external installations', () => {
        const external = { ...available, installType: 'external' }
        state.applyEngineManagerStatus({ engine: 'ollama', installed: true, update: external })
        expect(state.getEngineInitialState().updateAvailable).toEqual([])

        state.applyEngineManagerStatus({
            engine: 'ollama',
            installed: true,
            update: { ...external, downloadUrl: 'file:///installer' }
        })
        expect(state.getEngineInitialState().updateAvailable).toEqual([])
    })

    it('re-attributes the local offer to a new local identity', () => {
        state.applyEngineManagerStatus({ engine: 'ollama', installed: true, update: available })
        state.setSelfId('replacement')

        expect(state.getEngineInitialState().updateAvailable).toEqual([
            { ...available, nodeId: 'replacement', engineType: 'ollama' }
        ])
    })

    it('keeps the offer when the installer finds Ollama already installed', () => {
        state.applyEngineManagerStatus({ engine: 'ollama', installed: true, update: available })

        state.applyEngineManagerProgress({ engine: 'ollama', stage: 'already-installed' })

        expect(state.getEngineInitialState().updateAvailable).toEqual([
            { ...available, nodeId: 'local', engineType: 'ollama' }
        ])
    })
})
