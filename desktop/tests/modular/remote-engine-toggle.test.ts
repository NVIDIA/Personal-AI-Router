// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import type { JsonValue } from '@/electron/service-bridge/json-rpc-subprocess'
import { getModularBridgeState } from '@/electron/service-bridge/modular-state'
import { getModularSupervisor } from '@/electron/service-bridge/modular-supervisor'
import { subscribePush } from '@/electron/service-bridge/push-bus'
import type { EngineStatePatch } from '@/shared/types/engine-api'
import NodeEnginesInline from '@/ui/components/NodeList/NodeEnginesInline'
import { useEngineStatusStore } from '@/ui/stores/engine-status.store'

vi.mock('electron', () => ({ BrowserWindow: { getAllWindows: () => [] } }))
vi.mock('@/electron/window', () => ({ createOverviewWindow: vi.fn() }))
vi.mock('@/electron/config/ui-config', () => ({ isFirstRun: () => false }))

const state = getModularBridgeState()
const supervisor = getModularSupervisor()
const nodeId = 'peer'
const stopped = { engine: 'ollama', installed: true, running: false, port: 11434 }
const running = { ...stopped, running: true }
const lmStudio = { engine: 'lmstudio', installed: true, running: true, port: 1235 }
let host: HTMLDivElement
let root: Root

beforeEach(async () => {
    supervisor['brokerReady'] = true
    state.setSelfId('self')
    state.handleNotification({
        source: 'broker',
        method: 'discovery:nodes-changed',
        params: {
            nodes: [
                {
                    hostUuid: nodeId,
                    name: 'Peer',
                    ipAddress: '192.0.2.71',
                    port: 14318,
                    trusted: true,
                    clustered: true
                }
            ]
        }
    })
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
    vi.stubGlobal('pairApi', {
        engines: {
            onStateChanged: (report: (patch: EngineStatePatch) => void) =>
                subscribePush(event => {
                    if (event.channel === 'engines:state-changed') report(event.payload)
                })
        },
        nodes: { onRemove: () => () => {} }
    })
    await useEngineStatusStore.getState().initialize(state.getEngineInitialState())
    host = document.createElement('div')
    root = createRoot(host)
    await act(() => root.render(createElement(NodeEnginesInline, { nodeId })))
})

afterEach(async () => {
    await act(() => root.unmount())
    useEngineStatusStore.getState().cleanup()
    supervisor['brokerReady'] = false
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
})

function expectControl(label: string) {
    expect(host.querySelector(`[aria-label="${label}"]`), label).not.toBeNull()
}

it.each([
    { action: 'Stop', before: running, reply: stopped, control: 'Start Ollama' },
    { action: 'Start', before: stopped, reply: running, control: 'Stop Ollama' }
])(
    'keeps the Ollama $action result when the LM Studio install refresh arrives late',
    async ({ action, before, reply, control }) => {
        const missing = { engine: 'lmstudio', installed: false, running: false }
        await act(() => state.applyRemoteEngineFacts(nodeId, { engines: [before, missing] }))
        expectControl(`${action} Ollama`)
        expectControl('Install LM Studio')

        const requested = Promise.withResolvers<void>()
        const list = Promise.withResolvers<JsonValue>()
        vi.spyOn(supervisor, 'callProcess')
            .mockResolvedValueOnce({ opId: 'install-lm', status: lmStudio })
            .mockImplementationOnce(() => {
                requested.resolve()
                return list.promise
            })
            .mockResolvedValueOnce(reply)
            .mockResolvedValueOnce({ engines: [before, lmStudio] })

        let install: Promise<void>
        await act(async () => {
            install = supervisor.installOrUpdateEngineRemote(
                nodeId,
                'lmstudio',
                'lm-studio',
                'install',
                true
            )
            await requested.promise
        })
        await act(() => supervisor.toggleEngineRemote(nodeId, 'ollama', 'ollama', before.running))
        expectControl(control)

        list.resolve({ engines: [before, lmStudio] })
        await act(() => install)
        expectControl('Stop LM Studio')
        expectControl(control)
        expect(state.isRemoteEngineEnabled(nodeId, 'ollama')).toBe(reply.running)

        // A refresh requested after the toggle can report a real change on the peer.
        await act(() => supervisor.refreshRemoteEngineStatus(nodeId))
        expectControl(`${action} Ollama`)
    }
)

it.each(['before', 'after'])(
    'keeps an engine omitted from a list delivered %s Start finishes',
    async order => {
        await act(() => state.applyRemoteEngineFacts(nodeId, { engines: [stopped, lmStudio] }))
        const older = Promise.withResolvers<JsonValue>()
        const reply = Promise.withResolvers<JsonValue>()
        vi.spyOn(supervisor, 'callProcess')
            .mockReturnValueOnce(older.promise)
            .mockReturnValueOnce(reply.promise)
            .mockResolvedValueOnce({ engines: [lmStudio] })
        const poll = supervisor.refreshRemoteEngineStatus(nodeId)
        await act(async () => {
            const start = supervisor.toggleEngineRemote(nodeId, 'ollama', 'ollama', false)
            if (order === 'before') {
                older.resolve({ engines: [lmStudio] })
                await poll
            }
            reply.resolve(running)
            await start
            if (order === 'after') {
                older.resolve({ engines: [lmStudio] })
                await poll
            }
        })
        expectControl('Stop Ollama')

        await act(() => supervisor.refreshRemoteEngineStatus(nodeId))
        expect(host.querySelector('[aria-label="Stop Ollama"]')).toBeNull()
        expect(useEngineStatusStore.getState().getStatus(nodeId, 'ollama').processStatus).toBe(
            'unsupported'
        )
    }
)

it('keeps both controls if a pending list contains no recognized engine', async () => {
    await act(() => state.applyRemoteEngineFacts(nodeId, { engines: [running, lmStudio] }))
    const older = Promise.withResolvers<JsonValue>()
    vi.spyOn(supervisor, 'callProcess')
        .mockReturnValueOnce(older.promise)
        .mockResolvedValueOnce(stopped)
    const poll = supervisor.refreshRemoteEngineStatus(nodeId)
    await act(() => supervisor.toggleEngineRemote(nodeId, 'ollama', 'ollama', true))

    older.resolve({ engines: [] })
    await act(() => poll)
    expectControl('Start Ollama')
    expectControl('Stop LM Studio')
})

it.each([
    { reason: 'missing run state', result: { engine: 'ollama', installed: true } },
    { reason: 'wrong engine', result: lmStudio }
])('accepts the pending list after a malformed Start reply with $reason', async ({ result }) => {
    await act(() => state.applyRemoteEngineFacts(nodeId, { engines: [stopped, lmStudio] }))
    const older = Promise.withResolvers<JsonValue>()
    vi.spyOn(supervisor, 'callProcess')
        .mockReturnValueOnce(older.promise)
        .mockResolvedValueOnce(result)
    const poll = supervisor.refreshRemoteEngineStatus(nodeId)
    await act(() => supervisor.toggleEngineRemote(nodeId, 'ollama', 'ollama', false))
    expectControl('Start Ollama')

    older.resolve({ engines: [running, lmStudio] })
    await act(() => poll)
    expectControl('Stop Ollama')
})
