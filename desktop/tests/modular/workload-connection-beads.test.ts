// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import WorkloadBeads from '@/ui/components/Workloads/WorkloadBeads'
import { usePerformanceModeStore } from '@/ui/stores/performance-mode.store'
import type { Connection } from '@/ui/components/Workloads/WorkloadNodeConnections'

let container: HTMLDivElement
let root: Root

/** One connection with every field explicit; tests override only what they are about. */
function conn(overrides: Partial<Connection> = {}): Connection {
    return {
        workloadId: 'workload-1',
        nodeId: 'node-1',
        color: '#4A90E2FF',
        path: 'M0,0 Q10,10 20,0',
        isRunning: true,
        animateForward: true,
        ...overrides
    }
}

function mount(connections: readonly Connection[]): HTMLDivElement {
    act(() => {
        root.render(createElement(WorkloadBeads, { connections }))
    })
    return container
}

beforeEach(() => {
    Object.defineProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT', {
        value: true,
        configurable: true
    })
    container = document.createElement('div')
    document.body.appendChild(container)
    root = createRoot(container)
})

afterEach(() => {
    act(() => {
        root.unmount()
    })
    // After unmount: no component is listening, so the reset cannot produce
    // an out-of-act update warning.
    usePerformanceModeStore.setState({ enabled: false })
    container.remove()
    Reflect.deleteProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT')
})

it('renders one bead per running connection', () => {
    mount([
        conn({ workloadId: 'a' }),
        conn({ workloadId: 'b' }),
        conn({ workloadId: 'c', isRunning: false })
    ])
    expect(container.querySelectorAll('.workload-bead')).toHaveLength(2)
})

it('renders no bead when no connection is running', () => {
    mount([conn({ isRunning: false })])
    expect(container.querySelectorAll('.workload-bead')).toHaveLength(0)
    // The overlay itself must unmount: an idle page carries no layers and no
    // infinite animations.
    expect(container.querySelector('.workload-bead-layer')).toBeNull()
})

it('omits a bead whose path is empty or not a number', () => {
    mount([conn({ path: '' }), conn({ workloadId: 'b', path: 'MNaN,0 Q0,0 0,0' })])
    expect(container.querySelectorAll('.workload-bead')).toHaveLength(0)
})

it('puts the connection path on the bead as a motion path', () => {
    mount([conn({ path: 'M230,40 Q0,26 -230,40' })])
    // jsdom serialises custom properties with a space after the colon, so match
    // loosely around the separator instead of pinning its style attribute format.
    expect(container.querySelector('.workload-bead')?.getAttribute('style')).toMatch(
        /--bead-path:\s*path\("M230,40 Q0,26 -230,40"\)/
    )
})

it('passes the eight-digit connection colour through without appending alpha', () => {
    // Connection.color already carries alpha (#4A90E2FF). Concatenating more
    // alpha yields a 9-digit colour, which silently invalidates the whole
    // background declaration and renders the bead invisible.
    mount([conn({ color: '#4A90E2FF' })])
    const style = container.querySelector('.workload-bead')?.getAttribute('style') ?? ''
    expect(style).toMatch(/--bead-color:\s*#4A90E2FF/)
    expect(style).not.toMatch(/#4A90E2FF[0-9A-F]{2}/i)
})

it('marks a bead travelling backwards with the reverse class', () => {
    mount([conn({ animateForward: false })])
    expect(container.querySelector('.workload-bead')?.className).toContain('workload-bead--reverse')
})

it('gives every bead the shared one-second travel duration', () => {
    mount([conn(), conn({ workloadId: 'b', animateForward: false })])
    for (const bead of container.querySelectorAll('.workload-bead')) {
        expect(bead.getAttribute('style')).toMatch(/--bead-dur:\s*1000ms/)
    }
})

it('marks the overlay as hidden from assistive technology', () => {
    mount([conn()])
    expect(container.querySelector('.workload-bead-layer')?.getAttribute('aria-hidden')).toBe(
        'true'
    )
})

it('follows new geometry from props alone without scheduling work', () => {
    const rafSpy = vi.spyOn(globalThis, 'requestAnimationFrame')
    mount([conn({ path: 'M1,1 Q2,2 3,3' })])
    act(() => {
        root.render(
            createElement(WorkloadBeads, { connections: [conn({ path: 'M9,9 Q8,8 7,7' })] })
        )
    })
    expect(container.querySelector('.workload-bead')?.getAttribute('style')).toMatch(
        /--bead-path:\s*path\("M9,9 Q8,8 7,7"\)/
    )
    expect(rafSpy).not.toHaveBeenCalled()
    rafSpy.mockRestore()
})

it('renders no bead layer at all while performance mode is on', () => {
    // The whole point of the gate is that neither the DOM nor the per-bead
    // custom-property styles exist, so the compositor has nothing to animate.
    usePerformanceModeStore.setState({ enabled: true })
    mount([conn(), conn({ workloadId: 'b' })])
    expect(container.querySelector('.workload-bead-layer')).toBeNull()
    expect(container.querySelectorAll('.workload-bead')).toHaveLength(0)
})
