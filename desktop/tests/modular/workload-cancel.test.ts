// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it, vi } from 'vitest'

vi.mock('electron', () => ({
    app: { isPackaged: false, getAppPath: () => process.cwd() },
    BrowserWindow: { getAllWindows: () => [] }
}))

import { parseWorkloadsInitial } from '@/electron/service-bridge/modular-state'
import type { Workload, WorkloadState } from '@/shared/types/workloads'
import { WorkloadCancelMenu } from '@/ui/components/Workloads/WorkloadCancelMenu'
import WorkloadItemCard from '@/ui/components/Workloads/WorkloadItemCard'
import { workloadCancelRequest } from '@/ui/utils/workload-cancel'

const SELF = 'self-node'

function workload(overrides: Partial<Workload> = {}): Workload {
    return {
        id: '7',
        model: 'demo-model',
        engine: 'lm-studio',
        runId: 'run-1',
        state: 'running',
        originatedFrom: SELF,
        createdAt: 1_700_000_000_000,
        startedAt: 1_700_000_001_000,
        completedAt: null,
        error: null,
        requesterId: null,
        ...overrides
    }
}

describe('workloadCancelRequest', () => {
    it.each<WorkloadState>(['queued', 'running'])(
        'offers a cancel for a %s job this node received',
        state => {
            expect(workloadCancelRequest(workload({ state }), SELF)).toEqual({
                originatedFrom: SELF,
                engine: 'lm-studio',
                runId: 'run-1',
                id: '7'
            })
        }
    )

    it.each<WorkloadState>(['completed', 'failed', 'cancelled'])(
        'offers no cancel for a %s job',
        state => {
            expect(workloadCancelRequest(workload({ state }), SELF)).toBeNull()
        }
    )

    it('offers no cancel for a job another node received', () => {
        expect(workloadCancelRequest(workload({ originatedFrom: 'other-node' }), SELF)).toBeNull()
    })

    it('offers no cancel before this node knows its own id', () => {
        expect(workloadCancelRequest(workload(), null)).toBeNull()
    })

    // Without the runId the id could name a job from an earlier proxy run.
    it('offers no cancel for a record without a runId', () => {
        expect(workloadCancelRequest(workload({ runId: '' }), SELF)).toBeNull()
    })
})

describe('parseWorkloadsInitial', () => {
    it('keeps the runId a cancel needs', () => {
        const [parsed] = parseWorkloadsInitial({
            workloads: [
                {
                    id: '7',
                    engine: 'lmstudio',
                    runId: 'run-1',
                    state: 'running',
                    model: 'demo-model',
                    originatedFrom: SELF,
                    createdAt: 100
                }
            ]
        })
        expect(parsed).toMatchObject({ id: '7', engine: 'lm-studio', runId: 'run-1' })
    })
})

describe('job card menu', () => {
    // A static render reads each store's initial state, where this node's own
    // id is not yet known, so the card must offer no cancel. Which jobs are
    // cancellable once it is known is workloadCancelRequest's job, tested above.
    it('shows no job menu before this node knows its own id', () => {
        const html = renderToStaticMarkup(createElement(WorkloadItemCard, { workload: workload() }))
        expect(html).not.toContain('job menu')
    })

    it('names the job in the menu button', () => {
        const html = renderToStaticMarkup(
            createElement(WorkloadCancelMenu, {
                request: { originatedFrom: SELF, engine: 'lm-studio', runId: 'run-1', id: '7' },
                modelName: 'demo-model',
                onError: () => {}
            })
        )
        expect(html).toContain('aria-label="Open demo-model job menu"')
    })
})
