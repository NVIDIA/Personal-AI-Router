// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

/**
 * Performance mode store — one persisted boolean that tells the renderer to
 * drop the animations which keep it compositing frames (job beads, ring
 * spin/pulse, card slides, chart tweens).
 *
 * Node-local and `windowApi`-backed like the inference-demo store: it is
 * initialized outside the cluster-connection reset cycle so a service restart
 * does not clear it, and components read it live.
 */
import { create } from 'zustand'

interface PerformanceModeState {
    enabled: boolean
    /** Read the persisted flag from the main process. Safe to call again on a re-initialize. */
    initialize(): Promise<void>
    /**
     * Show the new value immediately, then adopt whatever the main process
     * stored. On IPC failure the previous value is restored and the rejection
     * re-thrown so the caller can react.
     */
    setEnabled(next: boolean): Promise<void>
}

/**
 * Writes are chained onto a tail so responses are adopted in click order: a
 * fast double toggle whose first round trip resolves last must not overwrite
 * the newer choice. (Same shape as `resyncTail` in stores/init.ts.)
 */
let writeTail: Promise<unknown> = Promise.resolve()

export const usePerformanceModeStore = create<PerformanceModeState>(set => ({
    enabled: false,

    initialize: async () => {
        try {
            const stored = await window.windowApi.service.getPerformanceMode()
            set({ enabled: stored })
        } catch (error) {
            // Boot fires this without awaiting, so a rejection has to end here
            // or it becomes an unhandled renderer error. Animations stay on —
            // the shipped default is the safe answer to a failed read.
            console.error('performance-mode: could not read stored setting', error)
        }
    },

    setEnabled: next => {
        const previous = usePerformanceModeStore.getState().enabled
        if (previous === next) return Promise.resolve()
        set({ enabled: next })
        const attempt = writeTail.then(async () => {
            try {
                const stored = await window.windowApi.service.setPerformanceMode(next)
                set({ enabled: stored })
            } catch (error) {
                // Restore only if the user has not toggled again while this
                // write was in flight — a newer intent outranks this rollback.
                if (usePerformanceModeStore.getState().enabled === next) {
                    set({ enabled: previous })
                }
                throw error
            }
        })
        writeTail = attempt.catch(() => {})
        return attempt
    }
}))
