// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { IServiceApi } from '@/preload/api/service.api'
import { usePerformanceModeStore } from '@/ui/stores/performance-mode.store'

/**
 * The store talks to main through `window.windowApi.service`; every case only
 * needs the two performance-mode methods, so the fake window carries nothing
 * else. `get` is fixed; `set` is per-case because that is where the interesting
 * responses live (stored value back, or rejection).
 */
function stubWindow(opts: { stored: boolean; set?: IServiceApi['setPerformanceMode'] }): {
    set: ReturnType<typeof vi.fn>
} {
    // Typed through the real bridge interface so a signature drift in
    // service.api.ts breaks this file at compile time.
    const set: IServiceApi['setPerformanceMode'] =
        opts.set ?? ((enabled: boolean) => Promise.resolve(enabled))
    const setSpy = vi.fn(set)
    const get: IServiceApi['getPerformanceMode'] = vi.fn(async () => opts.stored)
    vi.stubGlobal('window', {
        windowApi: { service: { getPerformanceMode: get, setPerformanceMode: setSpy } }
    })
    return { set: setSpy }
}

describe('performance mode store', () => {
    beforeEach(() => {
        usePerformanceModeStore.setState({ enabled: false })
    })

    afterEach(() => {
        vi.unstubAllGlobals()
        // The failed-read case spies on console.error: restore it so later
        // cases cannot lose a real log line behind the mock.
        vi.restoreAllMocks()
    })

    it('initialize reads the persisted value from the main process', async () => {
        stubWindow({ stored: true })
        await usePerformanceModeStore.getState().initialize()
        expect(usePerformanceModeStore.getState().enabled).toBe(true)
    })

    it('setEnabled updates immediately without waiting for the round trip', async () => {
        const deferred = Promise.withResolvers<boolean>()
        const { set } = stubWindow({
            stored: false,
            set: vi.fn().mockImplementation(() => deferred.promise)
        })

        const pending = usePerformanceModeStore.getState().setEnabled(true)
        expect(usePerformanceModeStore.getState().enabled).toBe(true)
        // The switch moves synchronously; the write itself is chained onto the
        // store's tail, so it lands on a later microtask.
        await vi.waitFor(() => expect(set).toHaveBeenCalledWith(true))

        deferred.resolve(true)
        await pending
        expect(usePerformanceModeStore.getState().enabled).toBe(true)
    })

    it('setEnabled adopts the stored value returned by the main process', async () => {
        // A write main did not take comes back as the old value; the store must
        // end on what main has, not on what the switch asked for.
        stubWindow({ stored: false, set: vi.fn().mockResolvedValue(false) })
        await usePerformanceModeStore.getState().setEnabled(true)
        expect(usePerformanceModeStore.getState().enabled).toBe(false)
    })

    it('setEnabled restores the previous value and rejects when the IPC fails', async () => {
        stubWindow({ stored: true, set: vi.fn().mockRejectedValue(new Error('ipc down')) })
        usePerformanceModeStore.setState({ enabled: true })

        await expect(usePerformanceModeStore.getState().setEnabled(false)).rejects.toThrow(
            'ipc down'
        )
        expect(usePerformanceModeStore.getState().enabled).toBe(true)
    })

    it('initialize keeps animations on and reports when the stored read fails', async () => {
        // A rejection must not become an unhandled promise rejection: the boot
        // caller fires initialize without awaiting it.
        const log = vi.spyOn(console, 'error').mockImplementation(() => {})
        vi.stubGlobal('window', {
            windowApi: {
                service: {
                    getPerformanceMode: vi.fn().mockRejectedValue(new Error('ipc down')),
                    setPerformanceMode: vi.fn()
                }
            }
        })
        await usePerformanceModeStore.getState().initialize()
        expect(usePerformanceModeStore.getState().enabled).toBe(false)
        expect(log).toHaveBeenCalled()
    })

    it('serializes writes so the last toggle wins even if an earlier response arrives late', async () => {
        // Toggle on, immediately toggle off: the first write's response lands
        // after the second's. Adopting responses in order means the switch
        // ends where the user left it.
        const late = Promise.withResolvers<boolean>()
        const set = vi.fn().mockReturnValueOnce(late.promise).mockResolvedValueOnce(false)
        stubWindow({ stored: false, set })

        const first = usePerformanceModeStore.getState().setEnabled(true)
        const second = usePerformanceModeStore.getState().setEnabled(false)
        late.resolve(true)
        await Promise.allSettled([first, second])

        expect(usePerformanceModeStore.getState().enabled).toBe(false)
    })

    it('initialize keeps the setting across repeated initialize calls', async () => {
        // Models a service restart re-running boot init: the value survives
        // because main still reports it, without the store flickering off.
        stubWindow({ stored: true })
        await usePerformanceModeStore.getState().initialize()
        await usePerformanceModeStore.getState().initialize()
        expect(usePerformanceModeStore.getState().enabled).toBe(true)
    })
})
