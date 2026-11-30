// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import fs from 'fs'
import path from 'path'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { loadUiConfig } from '@/electron/config/ui-config'
import { initPlatform } from '@/electron/globals'
import type { IpcResult } from '@/shared/types/ipc-channels'
import { registerServiceIpc } from '@/electron/ipc/service.ipc'
import { assertIsolated } from '../fixtures/isolation'
import { createTmpUserData } from '../fixtures/tmpdir'

/**
 * The two performance-mode handlers run here for real: `ipcMain.handle` is
 * captured, `registerServiceIpc()` registers the whole service surface into
 * the capture, and the test invokes the two channels through the `safeHandle`
 * envelope — the strict-payload guard and the stored-value response are the
 * contracts under test.
 */
const captured = vi.hoisted(
    () => new Map<string, (event: unknown, ...args: unknown[]) => Promise<unknown>>()
)

vi.mock('electron', () => ({
    __esModule: true,
    ipcMain: {
        handle: (
            channel: string,
            handler: (event: unknown, ...args: unknown[]) => Promise<unknown>
        ) => captured.set(channel, handler)
    },
    BrowserWindow: {
        fromWebContents: () => ({ getURL: () => 'file:///pair/index.html' })
    },
    app: {
        getPath: () => '/mock-app-data',
        getName: () => 'nvpair-test',
        getVersion: () => '0.0.0',
        whenReady: () => Promise.resolve()
    },
    shell: {
        openPath: vi.fn(),
        openExternal: vi.fn(),
        showItemInFolder: vi.fn()
    },
    dialog: {
        showMessageBox: vi.fn(),
        showOpenDialog: vi.fn()
    },
    Menu: { buildFromTemplate: vi.fn(), setApplicationMenu: vi.fn() },
    nativeImage: { createFromPath: vi.fn() }
}))
// The connector graph reaches window.ts (broker-crash notifications), whose
// @electron-toolkit/utils import loads the real electron binary module from
// outside the mock graph. Nothing here opens windows, so the module is cut.
vi.mock('@/electron/window', () => ({
    showOverviewMessage: vi.fn(),
    openOverviewWindow: vi.fn(),
    createOverviewWindow: vi.fn()
}))

const tmp = createTmpUserData()

function launchWith(contents: { performanceMode?: unknown }): void {
    const file = path.join(tmp.dir, 'configs', 'ui-config.json')
    fs.mkdirSync(path.dirname(file), { recursive: true })
    fs.writeFileSync(file, JSON.stringify(contents), 'utf8')
    loadUiConfig()
}

const isEnvelope = (value: unknown): value is IpcResult<boolean> =>
    typeof value === 'object' && value !== null && 'success' in value

async function invoke(channel: string, ...args: unknown[]): Promise<IpcResult<boolean>> {
    const handler = captured.get(channel)
    if (!handler) throw new Error(`no handler registered for ${channel}`)
    const result = await handler({ sender: { getURL: () => 'file:///pair/index.html' } }, ...args)
    if (!isEnvelope(result)) throw new Error('handler did not return an IpcResult envelope')
    return result
}

describe('performance mode IPC handlers', () => {
    beforeEach(() => {
        assertIsolated()
        fs.rmSync(tmp.dir, { recursive: true, force: true })
        fs.mkdirSync(tmp.dir, { recursive: true })
        initPlatform({
            getUserData: () => tmp.dir,
            getTemp: () => tmp.dir,
            getResourcesPath: () => process.cwd()
        })
        captured.clear()
        registerServiceIpc()
    })

    it('reports the stored flag, off when nothing was ever written', async () => {
        launchWith({})
        const result = await invoke('service:get-performance-mode')
        expect(result).toEqual({ success: true, data: false })
    })

    it('stores true and answers with the stored value', async () => {
        launchWith({})
        const write = await invoke('service:set-performance-mode', true)
        expect(write).toEqual({ success: true, data: true })

        loadUiConfig() // stands in for the next launch reading the saved file
        const read = await invoke('service:get-performance-mode')
        expect(read).toEqual({ success: true, data: true })
    })

    it('stores the off default for a payload that is not the boolean true', async () => {
        launchWith({})
        for (const payload of ['yes', 1, null, { on: true }]) {
            const write = await invoke('service:set-performance-mode', payload)
            expect(write).toEqual({ success: true, data: false })
        }
    })
})
