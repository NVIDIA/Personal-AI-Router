// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// @vitest-environment jsdom

import { act, createElement, type ReactNode } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { Workload } from '@/shared/types/workloads'
import { workloadKey } from '@/shared/utils/workloads'
import WorkloadListView from '@/ui/components/Workloads/WorkloadListView'
import { useWorkloadsStore } from '@/ui/stores/workloads.store'
import { usePerformanceModeStore } from '@/ui/stores/performance-mode.store'

const flipSpy = vi.hoisted(() => ({ Flipper: 0 }))

// The library itself is not under test: the mocks record whether the view
// chose to render the FLIP wrapper at all, while keeping children mounted.
// `vi.mock` hoists above the imports, so the static SUT import above already
// sees these fakes.
vi.mock('react-flip-toolkit', () => ({
    Flipper: ({ children }: { children?: ReactNode }) => {
        flipSpy.Flipper++
        return createElement('div', { 'data-flipper': '' }, children)
    },
    Flipped: ({ children, flipId }: { children?: ReactNode; flipId?: string }) =>
        createElement('div', { 'data-flip-id': flipId }, children)
}))
vi.mock('@/ui/components/Workloads/WorkloadItemCard', () => ({
    default: ({ workload }: { workload: Workload }) =>
        createElement('div', { 'data-card': workload.id })
}))
vi.mock('@/ui/components/JobsFilter', () => ({ default: () => null }))

const runningWorkload: Workload = {
    id: 'job-1',
    model: 'some-model',
    engine: 'vllm',
    state: 'running',
    originatedFrom: 'node-1',
    createdAt: 1,
    startedAt: 2,
    completedAt: null,
    error: null,
    requesterId: null
}

let container: HTMLDivElement
let root: Root

function mountView(): void {
    act(() => {
        root.render(
            createElement(WorkloadListView, {
                filter: { active: true, completed: false, failed: false, cancelled: false },
                setFilter: () => {}
            })
        )
    })
}

beforeEach(() => {
    Object.defineProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT', {
        value: true,
        configurable: true
    })
    container = document.createElement('div')
    document.body.appendChild(container)
    root = createRoot(container)
    flipSpy.Flipper = 0
    usePerformanceModeStore.setState({ enabled: false })
    useWorkloadsStore.setState({
        workloads: new Map([[workloadKey('node-1', 'job-1'), runningWorkload]])
    })
})

afterEach(() => {
    act(() => {
        root.unmount()
    })
    container.remove()
    Reflect.deleteProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT')
    useWorkloadsStore.setState({ workloads: new Map() })
})

describe('WorkloadListView FLIP wrapper in performance mode', () => {
    it('renders the job list without the FLIP wrapper when performance mode is on', () => {
        usePerformanceModeStore.setState({ enabled: true })
        mountView()
        expect(flipSpy.Flipper).toBe(0)
        expect(container.querySelector('[data-card="job-1"]')).not.toBeNull()
        // Orphaned Flipped would still stamp data-flip-id and register with the
        // library's module context on every render: the cards must not carry it.
        expect(container.querySelector('[data-flip-id]')).toBeNull()
    })

    it('keeps the FLIP wrapper and per-card Flipped when performance mode is off', () => {
        mountView()
        expect(flipSpy.Flipper).toBe(1)
        expect(container.querySelector('[data-card="job-1"]')).not.toBeNull()
        expect(container.querySelector('[data-flip-id]')).not.toBeNull()
    })
})
