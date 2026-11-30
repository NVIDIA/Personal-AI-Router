// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it } from 'vitest'
import NodeActive from '@/ui/components/NodeActive/NodeActive'
import { usePerformanceModeStore } from '@/ui/stores/performance-mode.store'

let container: HTMLDivElement
let root: Root

function mount(show: boolean): HTMLDivElement {
    act(() => {
        root.render(createElement(NodeActive, { show, color: '#4A90E2' }))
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
    usePerformanceModeStore.setState({ enabled: false })
})

afterEach(() => {
    act(() => {
        root.unmount()
    })
    container.remove()
    Reflect.deleteProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT')
})

describe('NodeActive rings in performance mode', () => {
    it('renders no rings at all when performance mode is on for an active node', () => {
        // A frozen wedge of an arc reads as broken art; the honest frozen
        // state of a spinning ring is not on screen.
        usePerformanceModeStore.setState({ enabled: true })
        mount(true)
        expect(container.querySelector('.ring-outer-container')).toBeNull()
        expect(container.childElementCount).toBe(0)
    })

    it('renders no rings when performance mode is on for a node with no jobs', () => {
        usePerformanceModeStore.setState({ enabled: true })
        mount(false)
        expect(container.querySelector('.ring-outer-container')).toBeNull()
    })

    it('renders the six animated rings when performance mode is off', () => {
        mount(true)
        const outer = container.querySelector('.ring-outer-container')
        expect(outer).not.toBeNull()
        expect(outer?.getAttribute('style')).toContain('opacity: 1')
        expect(container.querySelectorAll('.ring-item')).toHaveLength(6)
    })

    it('keeps the hidden fade state when performance mode is off and the node has no jobs', () => {
        mount(false)
        const outer = container.querySelector('.ring-outer-container')
        expect(outer?.getAttribute('style')).toContain('opacity: 0')
    })
})
