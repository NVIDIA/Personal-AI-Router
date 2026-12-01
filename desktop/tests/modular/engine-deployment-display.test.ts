// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { EngineDeployment, EngineStatusData, EngineType } from '@/shared/types/engines'
import type { NodeItem } from '@/shared/types/nodes'
import type { BackendInfo } from '@/ui/types/engine-info'
import NodeCardDetails from '@/ui/components/NodeList/NodeCardDetails'
import { ModelManager } from '@/ui/components/ModelManager/ModelManager'
import { useEngineStatusStore } from '@/ui/stores/engine-status.store'

const sparkCluster: EngineDeployment = { name: 'Spark Cluster', nodes: ['Spark', 'Spark2'] }

const sparkNode: NodeItem = {
    id: 'spark-node',
    name: 'spark',
    status: 'active',
    ipAddress: '192.0.2.40',
    port: 14318,
    allIpAddresses: ['192.0.2.40'],
    topology: {
        cpu: { model: 'Grace', cores: 20, threads: 20 },
        gpus: [{ id: 'gpu-0', name: 'NVIDIA GB10', vramTotal: 128 * 1024 ** 3 }],
        ram: 128 * 1024 ** 3,
        storage: []
    },
    os: 'Linux'
}

// jsdom has no layout engine, so the card's size observers get an inert stand-in.
class InertResizeObserver implements ResizeObserver {
    observe = vi.fn<ResizeObserver['observe']>()
    unobserve = vi.fn<ResizeObserver['unobserve']>()
    disconnect = vi.fn<ResizeObserver['disconnect']>()
}

let host: HTMLDivElement
let root: Root

beforeEach(() => {
    Object.defineProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT', {
        configurable: true,
        value: true
    })
    vi.stubGlobal('ResizeObserver', InertResizeObserver)
    host = document.createElement('div')
    document.body.append(host)
    root = createRoot(host)
})

afterEach(async () => {
    await act(() => root.unmount())
    host.remove()
    useEngineStatusStore.setState({ statusByNode: new Map() })
    vi.unstubAllGlobals()
    Reflect.deleteProperty(globalThis, 'IS_REACT_ACT_ENVIRONMENT')
})

function runningStatus(engineType: EngineType, deployment?: EngineDeployment): EngineStatusData {
    return {
        engineType,
        nodeId: sparkNode.id,
        processStatus: 'running',
        enginePort: 8090,
        proxyPort: 8091,
        ...(deployment ? { deployment } : {})
    }
}

async function renderCardWith(...statuses: EngineStatusData[]): Promise<void> {
    const byEngine = new Map(statuses.map(status => [status.engineType, status]))
    useEngineStatusStore.setState({ statusByNode: new Map([[sparkNode.id, byEngine]]) })
    await act(() => root.render(createElement(NodeCardDetails, { node: sparkNode })))
}

function elementsWithText(text: string): HTMLElement[] {
    return Array.from(host.querySelectorAll<HTMLElement>('span, p, div')).filter(
        element => element.children.length === 0 && element.textContent === text
    )
}

function onlyElementWithText(text: string): HTMLElement {
    const found = elementsWithText(text)
    if (found.length !== 1) {
        throw new Error(`Expected one element reading "${text}", found ${found.length}`)
    }
    return found[0]
}

describe('node card deployment badge', () => {
    it('names the group and its machine count beside the node name', async () => {
        await renderCardWith(runningStatus('ollama'), runningStatus('tensorfold', sparkCluster))

        const badge = onlyElementWithText('Spark Cluster · 2 nodes')
        const nodeName = onlyElementWithText('SPARK')

        expect(badge.title).toBe('TensorFold runs across Spark, Spark2')
        // Uppercased by CSS, as the Local badge is, so it reads "SPARK CLUSTER · 2 NODES".
        expect(badge.classList.contains('uppercase')).toBe(true)
        expect(badge.parentElement).toBe(nodeName.parentElement)
    })

    it('shows no badge when no engine reports a deployment', async () => {
        await renderCardWith(runningStatus('ollama'), runningStatus('tensorfold'))

        expect(onlyElementWithText('SPARK').parentElement?.textContent).toBe('SPARK')
        expect(host.querySelector('[title*="runs across"]')).toBeNull()
    })

    it('shows one badge per distinct group name', async () => {
        const sparkTrio: EngineDeployment = {
            name: 'Spark Trio',
            nodes: ['Spark', 'Spark2', 'Spark3']
        }
        await renderCardWith(
            runningStatus('vllm', sparkTrio),
            runningStatus('tensorfold', sparkCluster),
            runningStatus('llama-cpp', sparkCluster)
        )

        expect(onlyElementWithText('Spark Cluster · 2 nodes').title).toBe(
            'llama.cpp and TensorFold run across Spark, Spark2'
        )
        expect(onlyElementWithText('Spark Trio · 3 nodes').title).toBe(
            'vLLM runs across Spark, Spark2, Spark3'
        )
    })
})

describe('node card engine toggle deployment', () => {
    it('names the group on the TensorFold toggle only', async () => {
        await renderCardWith(runningStatus('ollama'), runningStatus('tensorfold', sparkCluster))

        expect(onlyElementWithText('TensorFold').title).toBe('Runs on Spark Cluster: Spark, Spark2')
        expect(onlyElementWithText('Ollama').title).toBe('')
    })
})

describe('model row deployment', () => {
    function tensorFoldEngine(deployment?: EngineDeployment): BackendInfo {
        return {
            type: 'tensorfold',
            displayName: 'TensorFold',
            source: 'installed',
            processStatus: 'running',
            port: 8090,
            proxyPort: 8091,
            modelsKnown: true,
            models: [
                {
                    name: 'GLM-5.3-Flash-EXL3',
                    size: 0,
                    downloaded: true,
                    status: 'loaded',
                    parameterSize: '',
                    quantization: '',
                    family: '',
                    digest: '',
                    sizeVram: null,
                    expiresAt: null,
                    expiry: '10m',
                    capabilities: []
                }
            ],
            ...(deployment ? { deployment } : {})
        }
    }

    async function renderModels(backend: BackendInfo): Promise<void> {
        await act(() => root.render(createElement(ModelManager, { backend, nodeId: sparkNode.id })))
    }

    it('names the machines a served model runs across', async () => {
        await renderModels(tensorFoldEngine(sparkCluster))

        expect(onlyElementWithText('GLM-5.3-Flash-EXL3')).toBeDefined()
        expect(onlyElementWithText('on Spark Cluster (Spark + Spark2)').className).toContain(
            'text-subtle-color'
        )
    })

    it('adds no machine list for an engine on one machine', async () => {
        await renderModels(tensorFoldEngine())

        expect(onlyElementWithText('GLM-5.3-Flash-EXL3')).toBeDefined()
        expect(host.textContent).not.toContain('Spark Cluster')
    })
})
