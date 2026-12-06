// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import * as fs from 'fs'
import * as path from 'path'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { EngineStatusData, EngineType } from '@/shared/types/engines'
import type { PreloadServiceTransport } from '@/shared/types/service-bridge'
import { EngineManagerNames, EngineTypes } from '@/shared/constants/engines'
import { EngineCapabilities } from '@/ui/constants/engine-capabilities'
import { createEngineApi } from '@/ui/api/engine-api'
import { useEngineStatusStore } from '@/ui/stores/engine-status.store'
import { useOverviewUiStore } from '@/ui/stores/overview-ui.store'
import { usePendingActionsStore } from '@/ui/stores/pending-actions.store'

/**
 * Turning an engine on remembers that the user asked for it, so the model picker
 * can open once the engine says it is waiting for a model. Only an engine that
 * can be enabled with nothing chosen ever says that: `nvpair-engine-manager`
 * reports `awaiting-model` only for a manifest whose runtime sets
 * `wait_for_model`. Two independent decisions have to agree, in different trees:
 *
 * - the engine-manager manifest decides whether the backend holds the engine
 *   enabled but stopped, waiting for a model;
 * - `EngineCaps.startsAwaitingModel` decides whether the renderer remembers the
 *   click so that state can open `EngineModelSelectionModal`.
 *
 * A mismatch is not harmless: remembering a click for an engine that starts on a
 * model leaves an intent no backend report ever clears.
 */

const MANIFEST_DIR = path.resolve(process.cwd(), '../services/nvpair-engine-manager/manifests')

interface ManifestRuntime {
    wait_for_model?: boolean
}

interface Manifest {
    engine: string
    runtime?: ManifestRuntime
    platforms?: Record<string, { runtime?: ManifestRuntime }>
}

function readManifests(): Manifest[] {
    const manifests: Manifest[] = []
    for (const name of fs.readdirSync(MANIFEST_DIR).filter(name => name.endsWith('.json'))) {
        const parsed: Manifest = JSON.parse(fs.readFileSync(path.join(MANIFEST_DIR, name), 'utf8'))
        manifests.push(parsed)
    }
    return manifests
}

/** Whether any runtime block in the manifest — the base or a platform override — waits on a model. */
function declaresWaitForModel(manifest: Manifest): boolean {
    return (
        manifest.runtime?.wait_for_model === true ||
        Object.values(manifest.platforms ?? {}).some(
            platform => platform.runtime?.wait_for_model === true
        )
    )
}

function manifestFor(engineType: EngineType): Manifest {
    const manifest = readManifests().find(m => m.engine === EngineManagerNames[engineType])
    if (!manifest) throw new Error(`Missing engine-manager manifest for ${engineType}`)
    return manifest
}

describe('the model picker follows the engine-manager manifest', () => {
    it('is asked for by exactly one manifest, vLLM', () => {
        expect(
            readManifests()
                .filter(declaresWaitForModel)
                .map(m => m.engine)
        ).toEqual(['vllm'])
    })

    // Strata is command mode and its start command names a family and
    // quantization, so a started Strata already serves a model: no manifest
    // `wait_for_model`, no `awaiting-model`, nothing for PAIR to ask about.
    it.each(EngineTypes)('%s capability matches its manifest', engineType => {
        expect(EngineCapabilities[engineType].startsAwaitingModel).toBe(
            declaresWaitForModel(manifestFor(engineType))
        )
    })
})

const nodeId = 'picker-node'
const transport: PreloadServiceTransport = {
    connected: true,
    invoke: vi
        .fn<PreloadServiceTransport['invoke']>()
        .mockRejectedValue(new Error('No service response')),
    subscribePush: vi.fn<PreloadServiceTransport['subscribePush']>(() => () => {}),
    onConnect: vi.fn<PreloadServiceTransport['onConnect']>(() => () => {}),
    onDisconnect: vi.fn<PreloadServiceTransport['onDisconnect']>(() => () => {}),
    onAuthFailure: vi.fn<PreloadServiceTransport['onAuthFailure']>(() => () => {}),
    destroy: vi.fn<PreloadServiceTransport['destroy']>()
}
const engines = createEngineApi(transport)

function reportStatus(engineType: EngineType, processStatus: EngineStatusData['processStatus']) {
    const status: EngineStatusData = {
        engineType,
        nodeId,
        processStatus,
        enginePort: 47832,
        proxyPort: 8000
    }
    useEngineStatusStore.setState({
        statusByNode: new Map([
            [nodeId, new Map<EngineType, EngineStatusData>([[engineType, status]])]
        ])
    })
}

function requestedSelectionFor(): string | null {
    return useOverviewUiStore.getState().modelSelectionNodeId
}

beforeEach(() => {
    // Vitest's global `restoreMocks` resets a module-level `vi.fn` between tests,
    // so each one re-arms the rejection the command API swallows.
    vi.mocked(transport.invoke).mockReset().mockRejectedValue(new Error('No service response'))
    reportStatus('vllm', 'stopped')
})

afterEach(() => {
    useEngineStatusStore.setState({ statusByNode: new Map() })
    useOverviewUiStore.setState({ modelSelectionNodeId: null })
    usePendingActionsStore.setState({ pending: new Map() })
})

describe('remembering a turn-on that may need a model chosen', () => {
    it('remembers turning a stopped vLLM on, for its awaiting-model report', () => {
        engines.toggle('vllm', nodeId)

        expect(requestedSelectionFor()).toBe(nodeId)
    })

    it('remembers installing vLLM, whose first start has no model yet', () => {
        engines.install('vllm', nodeId)

        expect(requestedSelectionFor()).toBe(nodeId)
    })

    it.each(['toggle', 'install'] as const)(
        'forgets %s Strata, which starts on a model of its own',
        command => {
            reportStatus('strata', 'stopped')

            if (command === 'toggle') engines.toggle('strata', nodeId)
            else engines.install('strata', nodeId)

            expect(requestedSelectionFor()).toBeNull()
            // Only the picker intent is withheld; the command still fires.
            expect(transport.invoke).toHaveBeenCalledWith('engine:command', {
                command,
                engineType: 'strata',
                nodeId
            })
        }
    )

    it('leaves an engine already running out of it, vLLM included', () => {
        reportStatus('vllm', 'running')

        engines.toggle('vllm', nodeId)

        expect(requestedSelectionFor()).toBeNull()
    })
})
