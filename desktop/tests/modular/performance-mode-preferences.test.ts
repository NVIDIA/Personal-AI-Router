// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import fs from 'fs'
import path from 'path'
import { beforeEach, describe, expect, it } from 'vitest'
import { getPerformanceMode, loadUiConfig, setPerformanceMode } from '@/electron/config/ui-config'
import { initPlatform } from '@/electron/globals'
import { assertIsolated } from '../fixtures/isolation'
import { createTmpUserData } from '../fixtures/tmpdir'

/**
 * What `ui-config.json` can hold on disk. The performance key is wider than its
 * runtime type on purpose: a hand-edited file can carry any JSON scalar there.
 */
interface UiConfigFile {
    firstRun?: boolean
    modularLogLevel?: string
    performanceMode?: boolean | string | number | null | { on: boolean }
}

describe('performance mode preference in ui-config', () => {
    const tmp = createTmpUserData()
    const configFile = (): string => path.join(tmp.dir, 'configs', 'ui-config.json')

    /**
     * Stand in for a launch whose config file holds `contents`.
     *
     * `loadUiConfig()` replaces the in-process config wholesale when a file
     * exists, so writing a file and loading it is also how every case starts from
     * a known state without re-importing the module.
     */
    function launchWith(contents: UiConfigFile): void {
        fs.mkdirSync(path.dirname(configFile()), { recursive: true })
        fs.writeFileSync(configFile(), JSON.stringify(contents), 'utf8')
        loadUiConfig()
    }

    beforeEach(() => {
        // This suite writes a real ui-config.json, so it has to resolve to a
        // tmpdir even when a developer has set PAIR_USER_DATA.
        assertIsolated()
        fs.rmSync(tmp.dir, { recursive: true, force: true })
        fs.mkdirSync(tmp.dir, { recursive: true })
        initPlatform({
            getUserData: () => tmp.dir,
            getTemp: () => tmp.dir,
            getResourcesPath: () => process.cwd()
        })
    })

    it('defaults to off when the config file has no performanceMode key', () => {
        // The animations-are-on default is today's shipped behavior; performance
        // mode is something a person opts into, never into on their behalf.
        launchWith({ firstRun: false, modularLogLevel: 'info' })
        expect(getPerformanceMode()).toBe(false)
    })

    it('reads a stored true back after reload', () => {
        launchWith({ firstRun: false, performanceMode: true })
        expect(getPerformanceMode()).toBe(true)
    })

    it('rejects a hand-edited non-boolean and falls back to the default', () => {
        for (const garbage of ['true', null, 1, { on: true }]) {
            launchWith({ firstRun: false, performanceMode: garbage })
            expect(getPerformanceMode()).toBe(false)
        }
    })

    it('persists setPerformanceMode so the next load sees it', () => {
        launchWith({ firstRun: false })
        setPerformanceMode(true)

        const saved: UiConfigFile = JSON.parse(fs.readFileSync(configFile(), 'utf8'))
        expect(saved.performanceMode).toBe(true)
        loadUiConfig()
        expect(getPerformanceMode()).toBe(true)
    })
})
