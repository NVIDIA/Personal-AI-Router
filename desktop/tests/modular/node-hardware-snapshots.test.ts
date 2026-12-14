// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from 'vitest'
import type { NodeIdentityVerification } from '@/shared/types/cluster'
import type { NodeItemMetrics } from '@/shared/types/metrics'

vi.mock('electron', () => ({ BrowserWindow: { getAllWindows: () => [] } }))
vi.mock('@/electron/window', () => ({ createOverviewWindow: vi.fn() }))
vi.mock('@/electron/service-bridge/broadcaster', () => ({
    emitBridgePush: vi.fn<typeof emitBridgePush>()
}))

import { emitBridgePush } from '@/electron/service-bridge/broadcaster'
import { getModularBridgeState } from '@/electron/service-bridge/modular-state'
import { useMetricsStore } from '@/ui/stores/metrics.store'
import { CHART_COLORS } from '@/ui/constants/colors'
import { formatBytes } from '@/ui/utils/formatters'
import { buildRadialChartMetrics } from '@/ui/utils/build-radial-chart-metrics'
import { buildRoutingMemoryMeters, hostPoolPublishedBytes } from '@/ui/utils/memory-meters'

afterEach(() => {
    // The bridge-to-store composition test below stubs `window` and
    // initializes the metrics store; the rest of this file never touches
    // either, but keep the lifecycle tight regardless.
    useMetricsStore.getState().cleanup()
    useMetricsStore.getState().clearAll()
    vi.unstubAllGlobals()
    vi.restoreAllMocks()
})

describe('broker hardware snapshots', () => {
    const test = (name: string, verification: NodeIdentityVerification): void => {
        it(name, () => {
            const state = getModularBridgeState()
            const hostUuid = `baseline-${verification}`
            const discoveryRecordId = `record:${hostUuid}`
            const key = verification === 'unverified' ? discoveryRecordId : hostUuid

            // Public hardware may claim another host or name. The bridge must
            // use the broker record's identity while still showing its preview.
            state.handleNotification({
                source: 'broker',
                method: 'discovery:nodes-changed',
                params: [
                    {
                        hostUuid,
                        discoveryRecordId,
                        identityVerification: verification,
                        name: 'Hardware host',
                        ipAddress: '192.0.2.30',
                        port: 14318,
                        info: {
                            hostUuid:
                                verification === 'unverified' ? 'another-public-claim' : hostUuid,
                            GPUs: [{ name: 'Baseline GPU', vram_bytes: 8192 }],
                            cpu: { name: 'Baseline CPU', cores: 8 },
                            memory: { total_bytes: 16384 },
                            peer: { name: 'Untrusted display name' }
                        }
                    }
                ]
            })

            expect(state.getNodesInitial().nodes[key]).toMatchObject({
                name: 'Hardware host',
                topology: {
                    gpus: [{ name: 'Baseline GPU', vramTotal: 8192 }],
                    cpu: { model: 'Baseline CPU', cores: 8 },
                    ram: 16384
                }
            })

            expect(state.getAvailableNodes().find(node => node.id === key)).toMatchObject({
                discoveryRecordId,
                identityVerification: verification,
                name: 'Hardware host'
            })
        })
    }

    test('shows local hardware from the initial broker snapshot', 'local')
    test('shows paired hardware from the initial broker snapshot', 'pinned')
    test('shows an unpaired preview under its discovery record', 'unverified')

    it('clears cached hardware when a replacement broker record has no sample', () => {
        const state = getModularBridgeState()
        const node = {
            hostUuid: 'withdrawn-hardware',
            discoveryRecordId: 'record:withdrawn-hardware',
            identityVerification: 'pinned',
            name: 'Hardware host',
            ipAddress: '192.0.2.31',
            port: 14318
        }
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: { hostUuid: node.hostUuid, GPUs: [{ name: 'Old GPU' }] } }]
        })
        expect(state.getNodesInitial().nodes[node.hostUuid].topology.gpus).toHaveLength(1)

        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, discoveryRecordId: 'record:renewed-proof' }]
        })

        expect(state.getNodesInitial().nodes[node.hostUuid].topology.gpus).toEqual([])
    })

    it('ignores replayed and older observations across snapshots and hardware pushes', () => {
        vi.spyOn(Date, 'now').mockReturnValue(100_000)
        const state = getModularBridgeState()
        const hostUuid = 'aged-hardware'
        const discoveryRecordId = 'record:aged-hardware'
        const info = {
            hostUuid,
            GPUs: [{ name: 'Cached GPU', utilization_percent: 25 }],
            telemetryValid: true,
            msSince: 7000,
            observedAt: 100_000
        }
        const node = {
            hostUuid,
            discoveryRecordId,
            identityVerification: 'pinned'
        }
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info }]
        })
        expect(emitBridgePush).toHaveBeenCalledWith(
            'metrics:update',
            expect.objectContaining({
                id: hostUuid,
                current: expect.objectContaining({ timestamp: 100_000 })
            })
        )

        // Delivery age can differ by a millisecond. Neither replay is a new
        // observation, even though reconstructing its timestamp would drift.
        vi.mocked(emitBridgePush).mockClear()
        vi.mocked(Date.now).mockReturnValue(102_000)
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: { ...info, msSince: 8999 } }]
        })

        state.handleNotification({
            source: 'broker',
            method: 'discovery:node-info',
            params: {
                hostUuid,
                discoveryRecordId,
                identityVerification: 'pinned',
                info: { ...info, msSince: 9001 }
            }
        })

        // A delayed observation must not move chart history backward either.
        state.handleNotification({
            source: 'broker',
            method: 'discovery:node-info',
            params: {
                hostUuid,
                discoveryRecordId,
                identityVerification: 'pinned',
                info: { ...info, observedAt: 99_999 }
            }
        })

        expect(emitBridgePush).not.toHaveBeenCalled()
    })

    // CPU and memory keep updating while GPU collection is stalled. A new
    // observation must reach charts without structural node or engine changes.
    it('updates CPU and memory metrics while the GPU sample grows stale', () => {
        const state = getModularBridgeState()
        const hostUuid = 'system-with-stale-gpu'
        const node = {
            hostUuid,
            discoveryRecordId: 'record:system-with-stale-gpu',
            identityVerification: 'pinned'
        }
        const info = {
            hostUuid,
            GPUs: [{ name: 'Cached GPU', utilization_percent: 25 }],
            cpu: { name: 'CPU', utilization_percent: 7 },
            memory: { total_bytes: 1024, used_bytes: 256 },
            telemetryValid: true,
            msSince: 7000,
            observedAt: 100_000
        }
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info }]
        })
        vi.mocked(emitBridgePush).mockClear()

        state.handleNotification({
            source: 'broker',
            method: 'discovery:node-info',
            params: {
                ...node,
                info: {
                    ...info,
                    cpu: { name: 'CPU', utilization_percent: 40 },
                    memory: { total_bytes: 1024, used_bytes: 512 },
                    msSince: 9000,
                    observedAt: 102_000
                }
            }
        })

        expect(emitBridgePush).toHaveBeenCalledTimes(1)
        expect(emitBridgePush).toHaveBeenCalledWith(
            'metrics:update',
            expect.objectContaining({
                id: hostUuid,
                current: expect.objectContaining({
                    timestamp: 102_000,
                    cpuUtilization: 40,
                    memoryUsage: 50,
                    gpuUtilization: [{ id: `${hostUuid}:gpu:0`, value: 25 }]
                })
            })
        )
    })

    // Owned hardware arrives through IPC even before a node-info endpoint is
    // advertised. A CPU-only host still needs updates when its readings hold steady.
    it('refreshes unchanged hardware without an advertised node-info endpoint', () => {
        vi.spyOn(Date, 'now').mockReturnValue(100_000)
        const state = getModularBridgeState()
        const hostUuid = 'hardware-without-endpoint'
        const discoveryRecordId = 'local:hardware-without-endpoint'
        const info = {
            hostUuid,
            GPUs: [],
            cpu: { name: 'CPU', utilization_percent: 7 },
            telemetryValid: false,
            msSince: 0,
            observedAt: 100_000
        }
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ hostUuid, discoveryRecordId, identityVerification: 'local', info }]
        })
        vi.mocked(emitBridgePush).mockClear()
        vi.mocked(Date.now).mockReturnValue(102_000)

        state.handleNotification({
            source: 'broker',
            method: 'discovery:node-info',
            params: {
                hostUuid,
                discoveryRecordId,
                identityVerification: 'local',
                info: { ...info, observedAt: 102_000 }
            }
        })

        expect(emitBridgePush).toHaveBeenCalledWith(
            'metrics:update',
            expect.objectContaining({
                id: hostUuid,
                current: expect.objectContaining({ timestamp: 102_000, cpuUtilization: 7 })
            })
        )
        expect(emitBridgePush).toHaveBeenCalledTimes(1)
    })

    it('withdraws broker hardware without creating metrics while a proxy keeps the row', () => {
        vi.spyOn(Date, 'now').mockReturnValue(100_000)
        const state = getModularBridgeState()
        const hostUuid = 'proxy-withdrawn-hardware'
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [
                {
                    hostUuid,
                    discoveryRecordId: 'local:proxy-withdrawn-hardware',
                    identityVerification: 'local',
                    name: 'Local host',
                    ipAddress: '192.0.2.33',
                    port: 14318,
                    info: {
                        hostUuid,
                        GPUs: [{ name: 'Owned GPU' }],
                        inference_hardware_ids: ['gpu:owned'],
                        telemetryValid: true,
                        msSince: 7000,
                        observedAt: 100_000
                    }
                }
            ]
        })
        expect(emitBridgePush).toHaveBeenCalledWith(
            'metrics:update',
            expect.objectContaining({
                id: hostUuid,
                current: expect.objectContaining({ timestamp: 100_000 })
            })
        )
        state.handleNotification({
            source: 'ollama-proxy',
            method: 'node/discovered',
            params: { id: hostUuid, host: 'Local host', port: 11434, addresses: ['192.0.2.33'] }
        })
        expect(state.getNodesInitial().nodes[hostUuid].topology.inferenceHardwareIds).toEqual([
            'gpu:owned'
        ])
        vi.mocked(emitBridgePush).mockClear()
        vi.mocked(Date.now).mockReturnValue(105_000)

        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: []
        })

        const remaining = state.getNodesInitial().nodes[hostUuid]
        expect(remaining).toBeDefined()

        // Proxy presence keeps the row, but cannot preserve hardware readiness
        // or measurements withdrawn by the authoritative discovery record.
        expect(remaining.topology.gpus).toEqual([])
        expect(remaining.topology.inferenceHardwareIds).toBeUndefined()

        // Withdrawal changes the row, but must not fabricate a chart sample.
        expect(emitBridgePush).not.toHaveBeenCalledWith('metrics:update', expect.anything())
    })
})

// Fixtures follow the current producer vocabulary (services/nvpair-node-info/
// pools.go, pinned cross-process by services/tests/broker_test.go): device
// pools are `device:N`, the single host pool is `host`, and a unified host
// pool carries the GPU budget. Pool ids are response-local labels.
describe('memory pools in broker snapshots', () => {
    it('projects memory pools and GPU pool attachment onto topology', () => {
        const state = getModularBridgeState()
        const hostUuid = 'apple-unified-memory'
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [
                {
                    hostUuid,
                    discoveryRecordId: `record:${hostUuid}`,
                    identityVerification: 'pinned',
                    info: {
                        hostUuid,
                        // The measured 64 GiB M2 Max shape: the unified GPU
                        // names the host pool, and the single host pool is
                        // `unified` and carries the wired limit (57344 MiB =
                        // 87.5 % of RAM) as its GPU budget.
                        GPUs: [
                            {
                                name: 'Apple M2 Max',
                                vram_bytes: 60129542144,
                                vram_used_bytes: 48758800384,
                                pool_id: 'host'
                            }
                        ],
                        memory: {
                            total_bytes: 68719476736,
                            used_bytes: 46552981504,
                            pools: [
                                {
                                    id: 'host',
                                    kind: 'unified',
                                    total_bytes: 68719476736,
                                    used_bytes: 46552981504,
                                    gpu_budget_bytes: 60129542144
                                }
                            ]
                        }
                    }
                }
            ]
        })

        const topology = state.getNodesInitial().nodes[hostUuid].topology
        expect(topology.gpus[0]).toMatchObject({
            id: `${hostUuid}:gpu:0`,
            name: 'Apple M2 Max',
            vramTotal: 60129542144,
            poolId: 'host'
        })
        expect(topology.ram).toBe(68719476736)
        expect(topology.pools).toEqual([
            {
                id: 'host',
                kind: 'unified',
                totalBytes: 68719476736,
                usedBytes: 46552981504,
                gpuBudgetBytes: 60129542144
            }
        ])
    })

    it('parses memory pools on an unverified hardware preview', () => {
        const state = getModularBridgeState()
        const hostUuid = 'unverified-apple-preview'
        const discoveryRecordId = `record:${hostUuid}`
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [
                {
                    hostUuid,
                    discoveryRecordId,
                    identityVerification: 'unverified',
                    info: {
                        // The preview route relaxes the UUID match: the public
                        // claim may name another host, and the pools must still
                        // parse through the same single hardware parse.
                        hostUuid: 'another-public-claim',
                        GPUs: [
                            {
                                name: 'Apple M2 Max',
                                vram_bytes: 60129542144,
                                vram_used_bytes: 48758800384,
                                pool_id: 'host'
                            }
                        ],
                        memory: {
                            total_bytes: 68719476736,
                            used_bytes: 46552981504,
                            pools: [
                                {
                                    id: 'host',
                                    kind: 'unified',
                                    total_bytes: 68719476736,
                                    used_bytes: 46552981504,
                                    gpu_budget_bytes: 60129542144
                                }
                            ]
                        }
                    }
                }
            ]
        })

        // Unverified hardware is keyed by the discovery record, not the UUID.
        const topology = state.getNodesInitial().nodes[discoveryRecordId].topology
        expect(topology.gpus[0]).toMatchObject({
            name: 'Apple M2 Max',
            vramTotal: 60129542144,
            poolId: 'host'
        })
        expect(topology.pools).toEqual([
            {
                id: 'host',
                kind: 'unified',
                totalBytes: 68719476736,
                usedBytes: 46552981504,
                gpuBudgetBytes: 60129542144
            }
        ])
    })

    it('keeps RAM absent when only the device pool carries a total', () => {
        const state = getModularBridgeState()
        const hostUuid = 'host-pool-without-total'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        // `buildMemoryPools` appends the host pool whenever a device pool
        // exists, so the wire shape is [device:0, host]. A host that cannot
        // read its own RAM publishes the host pool with no `total_bytes`
        // (zero is omitted), and the device pool carries the only capacity:
        // the top-level figure is absent and the bridge must not fabricate one
        // from the pool.
        const devicePool = { id: 'device:0', kind: 'device', total_bytes: 25757220864 }
        const hostPool = { id: 'host', kind: 'host' }
        const info = {
            hostUuid,
            GPUs: [{ name: 'Discrete GPU', vram_bytes: 25757220864, pool_id: 'device:0' }],
            memory: { pools: [devicePool, hostPool] }
        }
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info }]
        })

        const topology = state.getNodesInitial().nodes[hostUuid].topology
        expect(topology.ram).toBe(0)
        // The pools publish no `used_bytes` on either frame: the usage figure
        // travels as absence, never as a coerced 0.
        expect(topology.pools).toEqual([
            {
                id: 'device:0',
                kind: 'device',
                totalBytes: 25757220864,
                usedBytes: undefined,
                gpuBudgetBytes: 0
            },
            {
                id: 'host',
                kind: 'host',
                totalBytes: 0,
                usedBytes: undefined,
                gpuBudgetBytes: 0
            }
        ])

        // The pre-change case must count as equal — an identical snapshot may
        // not repaint — and the insert push above proves a repaint is
        // observable, so the assertion after the change is not vacuous.
        expect(emitBridgePush).toHaveBeenCalledWith(
            'nodes:upsert',
            expect.objectContaining({ id: hostUuid })
        )
        vi.mocked(emitBridgePush).mockClear()
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info }]
        })
        expect(emitBridgePush).not.toHaveBeenCalled()

        // A capacity change inside the pool set while `total_bytes` stays
        // absent must still repaint: the pools are the only published capacity.
        const grown = {
            hostUuid,
            GPUs: [{ name: 'Discrete GPU', vram_bytes: 25757220864, pool_id: 'device:0' }],
            memory: { pools: [{ ...devicePool, total_bytes: 17179869184 }, hostPool] }
        }
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: grown }]
        })
        expect(emitBridgePush).toHaveBeenCalledWith(
            'nodes:upsert',
            expect.objectContaining({
                id: hostUuid,
                topology: expect.objectContaining({
                    ram: 0,
                    pools: [
                        {
                            id: 'device:0',
                            kind: 'device',
                            totalBytes: 17179869184,
                            usedBytes: undefined,
                            gpuBudgetBytes: 0
                        },
                        {
                            id: 'host',
                            kind: 'host',
                            totalBytes: 0,
                            usedBytes: undefined,
                            gpuBudgetBytes: 0
                        }
                    ]
                })
            })
        )
    })

    it('keeps an unrecognized pool kind visible as unknown', () => {
        const state = getModularBridgeState()
        const hostUuid = 'future-pool-kind'
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [
                {
                    hostUuid,
                    discoveryRecordId: `record:${hostUuid}`,
                    identityVerification: 'pinned',
                    info: {
                        hostUuid,
                        GPUs: [],
                        // A kind no current producer publishes: a peer running
                        // a newer Go build. The byte figures are real
                        // measurements, so the pool survives with its
                        // relationship marked 'unknown' — dropping it would
                        // blind the memory meter, and defaulting it to 'host'
                        // would assert a label the producer never gave.
                        // The `gpu_budget_bytes` on this unrecognized kind is
                        // deliberate: the node-info spec reserves the field for
                        // `unified` pools, but the desktop never gates the
                        // budget figure on kind, and keeping it here pins that
                        // — do not "fix" the fixture toward producer realism
                        // and quietly delete the pin.
                        memory: {
                            total_bytes: 34359738368,
                            used_bytes: 17179869184,
                            pools: [
                                {
                                    id: 'numa:0',
                                    kind: 'numa',
                                    total_bytes: 17179869184,
                                    used_bytes: 8589934592,
                                    gpu_budget_bytes: 2147483648
                                }
                            ]
                        }
                    }
                }
            ]
        })

        const pools = state.getNodesInitial().nodes[hostUuid].topology.pools
        expect(pools).toHaveLength(1)
        expect(pools[0]).toEqual({
            id: 'numa:0',
            kind: 'unknown',
            totalBytes: 17179869184,
            usedBytes: 8589934592,
            gpuBudgetBytes: 2147483648
        })
    })

    it('repaints when a unified pool GPU budget changes', () => {
        const state = getModularBridgeState()
        const hostUuid = 'unified-budget-change'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        const gpu = {
            name: 'Apple M2 Max',
            vram_bytes: 60129542144,
            vram_used_bytes: 48758800384,
            pool_id: 'host'
        }
        const memory = {
            total_bytes: 68719476736,
            used_bytes: 46552981504,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    total_bytes: 68719476736,
                    used_bytes: 46552981504,
                    gpu_budget_bytes: 60129542144
                }
            ]
        }
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: { hostUuid, GPUs: [gpu], memory } }]
        })
        // The insert pushes, so a later repaint is observable; the identical
        // re-delivery below proves the change detector is not unconditional.
        expect(emitBridgePush).toHaveBeenCalledWith(
            'nodes:upsert',
            expect.objectContaining({ id: hostUuid })
        )
        vi.mocked(emitBridgePush).mockClear()
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: { hostUuid, GPUs: [gpu], memory } }]
        })
        expect(emitBridgePush).not.toHaveBeenCalled()

        // The wired limit moved (57344 MiB -> 49152 MiB) while every other
        // figure held still. The budget is a capacity figure — what the GPU
        // may draw — so the card must repaint carrying the new one.
        const rebudgeted = {
            total_bytes: 68719476736,
            used_bytes: 46552981504,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    total_bytes: 68719476736,
                    used_bytes: 46552981504,
                    gpu_budget_bytes: 51539607552
                }
            ]
        }
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: { hostUuid, GPUs: [gpu], memory: rebudgeted } }]
        })
        expect(emitBridgePush).toHaveBeenCalledWith(
            'nodes:upsert',
            expect.objectContaining({
                id: hostUuid,
                topology: expect.objectContaining({
                    pools: [
                        {
                            id: 'host',
                            kind: 'unified',
                            totalBytes: 68719476736,
                            usedBytes: 46552981504,
                            gpuBudgetBytes: 51539607552
                        }
                    ]
                })
            })
        )
    })

    it('repaints when the published pool count changes', () => {
        const state = getModularBridgeState()
        const hostUuid = 'pool-count-change'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        // A peer running a pre-pools build publishes memory with no `pools`;
        // after that node upgrades, the same host figures arrive carrying the
        // host pool. The GPU list is identical (empty) and the top-level total
        // is unchanged across the frames, so the pool count alone must gate
        // the repaint.
        const infoWithoutPools = {
            hostUuid,
            GPUs: [],
            memory: { total_bytes: 16384, used_bytes: 4096 }
        }
        const infoWithPools = {
            hostUuid,
            GPUs: [],
            memory: {
                total_bytes: 16384,
                used_bytes: 4096,
                pools: [{ id: 'host', kind: 'host', total_bytes: 16384, used_bytes: 4096 }]
            }
        }
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: infoWithoutPools }]
        })
        expect(emitBridgePush).toHaveBeenCalledWith(
            'nodes:upsert',
            expect.objectContaining({ id: hostUuid })
        )
        vi.mocked(emitBridgePush).mockClear()
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: infoWithoutPools }]
        })
        expect(emitBridgePush).not.toHaveBeenCalled()

        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: infoWithPools }]
        })
        expect(emitBridgePush).toHaveBeenCalledWith(
            'nodes:upsert',
            expect.objectContaining({
                id: hostUuid,
                topology: expect.objectContaining({
                    ram: 16384,
                    pools: [
                        {
                            id: 'host',
                            kind: 'host',
                            totalBytes: 16384,
                            usedBytes: 4096,
                            gpuBudgetBytes: 0
                        }
                    ]
                })
            })
        )
    })

    it('repaints when a GPU gains or loses its pool attachment', () => {
        const state = getModularBridgeState()
        const hostUuid = 'linux-unified-attachment'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        // The Linux unified case the attachment predicate exists for: two
        // GB10-class adapters publish no GPU capacity (no `vram_bytes`, so
        // both parse to zero) and `vram_used_bytes` carries the system used
        // figure. One adapter drops out of classification and names no pool;
        // because the sibling still draws on the host pool, that pool keeps
        // `kind: unified` with identical totals, and this platform publishes
        // no `gpu_budget_bytes`, so the field stays identically absent. All
        // three frames share one memory fixture, so `sameMemory` is equal by
        // construction and only the second GPU's attachment presence differs.
        const memory = {
            total_bytes: 137438953472,
            used_bytes: 36507222016,
            pools: [
                {
                    id: 'host',
                    kind: 'unified',
                    total_bytes: 137438953472,
                    used_bytes: 36507222016
                }
            ]
        }
        const attached = { name: 'NVIDIA GB10', vram_used_bytes: 36507222016, pool_id: 'host' }
        const unattached = { name: 'NVIDIA GB10', vram_used_bytes: 36507222016 }
        const expectedPools = [
            {
                id: 'host',
                kind: 'unified',
                totalBytes: 137438953472,
                usedBytes: 36507222016,
                gpuBudgetBytes: 0
            }
        ]
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: { hostUuid, GPUs: [attached, attached], memory } }]
        })
        // The insert pushes, so silence or a repaint later is observable.
        expect(emitBridgePush).toHaveBeenCalledWith(
            'nodes:upsert',
            expect.objectContaining({ id: hostUuid })
        )
        vi.mocked(emitBridgePush).mockClear()

        // Losing the attachment repaints, with the memory side of the push
        // byte-for-byte unchanged — only the attachment told the story.
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: { hostUuid, GPUs: [attached, unattached], memory } }]
        })
        expect(emitBridgePush).toHaveBeenCalledWith(
            'nodes:upsert',
            expect.objectContaining({
                id: hostUuid,
                topology: expect.objectContaining({
                    gpus: [
                        expect.objectContaining({ poolId: 'host' }),
                        expect.objectContaining({ poolId: '' })
                    ],
                    pools: expectedPools
                })
            })
        )
        vi.mocked(emitBridgePush).mockClear()

        // The symmetric third frame pins the other direction: regaining the
        // attachment repaints too.
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: { hostUuid, GPUs: [attached, attached], memory } }]
        })
        expect(emitBridgePush).toHaveBeenCalledWith(
            'nodes:upsert',
            expect.objectContaining({
                id: hostUuid,
                topology: expect.objectContaining({
                    gpus: [
                        expect.objectContaining({ poolId: 'host' }),
                        expect.objectContaining({ poolId: 'host' })
                    ],
                    pools: expectedPools
                })
            })
        )
    })

    it('does not repaint when pool ids renumber or used bytes churn', () => {
        const state = getModularBridgeState()
        const hostUuid = 'pool-id-renumbering'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        const info = {
            hostUuid,
            // The device pool's `used_bytes` is the GPU's `vram_used_bytes`
            // (spec §7.1: a response where they disagree is a bug in that
            // ordering), so the GPU carries the matching figure. The two frames
            // keep different used values, so the churn this test is about still
            // happens.
            GPUs: [
                {
                    name: 'Discrete GPU',
                    vram_bytes: 8192,
                    vram_used_bytes: 2048,
                    pool_id: 'device:0'
                }
            ],
            memory: {
                total_bytes: 16384,
                used_bytes: 4096,
                pools: [
                    { id: 'device:0', kind: 'device', total_bytes: 8192, used_bytes: 2048 },
                    { id: 'host', kind: 'host', total_bytes: 16384, used_bytes: 4096 }
                ]
            }
        }
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info }]
        })
        // The insert pushes, so silence after the next snapshot is meaningful.
        expect(emitBridgePush).toHaveBeenCalledWith(
            'nodes:upsert',
            expect.objectContaining({ id: hostUuid })
        )
        vi.mocked(emitBridgePush).mockClear()

        // The collector appended a recovered adapter: the device ordinal
        // renumbers (with the GPU's attachment label and its `vram_used_bytes`,
        // which must track the pool's used figure) and the used figures move.
        // Capacity is unchanged and both frames name a pool, so neither a pool
        // `id`, a used figure, nor the attachment label may repaint the card.
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [
                {
                    ...node,
                    info: {
                        hostUuid,
                        GPUs: [
                            {
                                name: 'Discrete GPU',
                                vram_bytes: 8192,
                                vram_used_bytes: 3072,
                                pool_id: 'device:1'
                            }
                        ],
                        memory: {
                            total_bytes: 16384,
                            used_bytes: 6144,
                            pools: [
                                {
                                    id: 'device:1',
                                    kind: 'device',
                                    total_bytes: 8192,
                                    used_bytes: 3072
                                },
                                { id: 'host', kind: 'host', total_bytes: 16384, used_bytes: 8192 }
                            ]
                        }
                    }
                }
            ]
        })
        expect(emitBridgePush).not.toHaveBeenCalled()
    })

    it('carries published headroom into pool state and mirrors it on the host metric', () => {
        const state = getModularBridgeState()
        const hostUuid = 'pool-headroom-presence'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        // The producer publishes `available_bytes` only when it has a figure:
        // the host pool's usage was sampled, so it carries the figure; the
        // device pool's usage was never sampled, so the wire omits the field
        // there even though the pool publishes its ceiling.
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [
                {
                    ...node,
                    info: {
                        hostUuid,
                        GPUs: [
                            { name: 'Discrete GPU', vram_bytes: 25757220864, pool_id: 'device:0' }
                        ],
                        memory: {
                            total_bytes: 34359738368,
                            used_bytes: 2466824192,
                            pools: [
                                { id: 'device:0', kind: 'device', total_bytes: 25757220864 },
                                {
                                    id: 'host',
                                    kind: 'host',
                                    total_bytes: 34359738368,
                                    used_bytes: 2466824192,
                                    available_bytes: 31892914176
                                }
                            ]
                        },
                        observedAt: 100_000
                    }
                }
            ]
        })

        const pools = state.getNodesInitial().nodes[hostUuid].topology.pools
        // The unsampled pool's headroom travels as absence — never a computed
        // 0, and never "all of it free" just because a ceiling is published.
        expect(pools[0].availableBytes).toBeUndefined()
        expect(pools[1].availableBytes).toBe(31892914176)

        const metricsUpdates = vi
            .mocked(emitBridgePush)
            .mock.calls.flatMap(([, payload]) =>
                typeof payload === 'object' && payload !== null && 'current' in payload
                    ? [payload]
                    : []
            )
        expect(metricsUpdates).toHaveLength(1)
        // The metric mirrors the host pool's figure, absence included.
        expect(metricsUpdates[0].current.memoryAvailableBytes).toBe(31892914176)
    })

    it('refuses to invent a headroom figure the host pool never published', () => {
        const state = getModularBridgeState()
        // The mirror's absence gap, pinned at the metric level: a `?? 0` or a
        // `total_bytes - used_bytes` fallback would pass every
        // presence-side test. Two silences, one per shape the wire can
        // leave: (a) a host pool that publishes ceiling and usage but no
        // `available_bytes`, and (b) device-only pools — no host pool to
        // source at all. Frame (b) deliberately carries a device-pool
        // figure and published top-level totals: device headroom is VRAM
        // headroom, and a reconstruction from the ceiling is not headroom
        // either. Both metrics must carry absence — never a coerced 0.
        const figureless = 'headroom-metric-figureless-host'
        const deviceOnly = 'headroom-metric-device-only'
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [
                {
                    hostUuid: figureless,
                    discoveryRecordId: `record:${figureless}`,
                    identityVerification: 'pinned',
                    info: {
                        hostUuid: figureless,
                        GPUs: [],
                        memory: {
                            total_bytes: 34359738368,
                            used_bytes: 2466824192,
                            pools: [
                                {
                                    id: 'host',
                                    kind: 'host',
                                    total_bytes: 34359738368,
                                    used_bytes: 2466824192
                                }
                            ]
                        },
                        observedAt: 100_000
                    }
                }
            ]
        })
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [
                {
                    hostUuid: deviceOnly,
                    discoveryRecordId: `record:${deviceOnly}`,
                    identityVerification: 'pinned',
                    info: {
                        hostUuid: deviceOnly,
                        GPUs: [
                            {
                                name: 'Discrete GPU',
                                vram_bytes: 25757220864,
                                pool_id: 'device:0'
                            }
                        ],
                        memory: {
                            total_bytes: 34359738368,
                            used_bytes: 2466824192,
                            pools: [
                                {
                                    id: 'device:0',
                                    kind: 'device',
                                    total_bytes: 25757220864,
                                    used_bytes: 8589934592,
                                    available_bytes: 17167286272
                                }
                            ]
                        },
                        observedAt: 100_000
                    }
                }
            ]
        })

        const metricsUpdates = vi
            .mocked(emitBridgePush)
            .mock.calls.flatMap(([, payload]) =>
                typeof payload === 'object' && payload !== null && 'current' in payload
                    ? [payload]
                    : []
            )
        expect(metricsUpdates).toHaveLength(2)
        // (a) The withheld figure travels as absence: never a coerced 0, and
        // never "all of it free" inferred from the published ceiling.
        expect(metricsUpdates[0].current.memoryAvailableBytes).toBeUndefined()
        // (b) No host pool means no source: the metric stays absent rather
        // than borrowing the device pool's figure or the top-level totals.
        expect(metricsUpdates[1].current.memoryAvailableBytes).toBeUndefined()
    })

    it('keeps pools in wire order because the desktop never re-sorts the producer', () => {
        const state = getModularBridgeState()
        const hostUuid = 'pool-wire-order'
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [
                {
                    hostUuid,
                    discoveryRecordId: `record:${hostUuid}`,
                    identityVerification: 'pinned',
                    info: {
                        hostUuid,
                        GPUs: [
                            {
                                name: 'Discrete GPU',
                                vram_bytes: 25757220864,
                                pool_id: 'device:0'
                            }
                        ],
                        memory: {
                            total_bytes: 34359738368,
                            used_bytes: 17179869184,
                            pools: [
                                {
                                    id: 'device:0',
                                    kind: 'device',
                                    total_bytes: 25757220864,
                                    used_bytes: 8589934592
                                },
                                {
                                    id: 'host',
                                    kind: 'host',
                                    total_bytes: 34359738368,
                                    used_bytes: 17179869184
                                }
                            ]
                        }
                    }
                }
            ]
        })

        // The parsed topology must stay a faithful projection of what the
        // producer published: pools arrive in wire order and nothing here
        // re-sorts them. Rows do not follow pool order — the panel lists
        // topology GPUs and looks meters up by id — but a parse that sorted
        // would still misrepresent the producer's report.
        const pools = state.getNodesInitial().nodes[hostUuid].topology.pools
        expect(pools[0].id).toBe('device:0')
        expect(pools[1].id).toBe('host')
    })

    it('keeps pool order when the wire order differs from id order', () => {
        // The fixture above cannot pin a sorting parse: its wire order is
        // already lexicographic. Here the wire arrives device:1-first — the
        // opposite of what a sort would produce — so a parse that sorted
        // pools would fail this.
        const state = getModularBridgeState()
        const hostUuid = 'pool-wire-order-vs-id'
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [
                {
                    hostUuid,
                    discoveryRecordId: `record:${hostUuid}`,
                    identityVerification: 'pinned',
                    info: {
                        hostUuid,
                        GPUs: [
                            {
                                name: 'Discrete GPU 0',
                                vram_bytes: 8192,
                                pool_id: 'device:0'
                            },
                            {
                                name: 'Discrete GPU 1',
                                vram_bytes: 16384,
                                pool_id: 'device:1'
                            }
                        ],
                        memory: {
                            total_bytes: 24576,
                            used_bytes: 12288,
                            pools: [
                                {
                                    id: 'device:1',
                                    kind: 'device',
                                    total_bytes: 16384,
                                    used_bytes: 8192
                                },
                                {
                                    id: 'device:0',
                                    kind: 'device',
                                    total_bytes: 8192,
                                    used_bytes: 4096
                                },
                                {
                                    id: 'host',
                                    kind: 'host',
                                    total_bytes: 24576,
                                    used_bytes: 12288
                                }
                            ]
                        }
                    }
                }
            ]
        })

        const pools = state.getNodesInitial().nodes[hostUuid].topology.pools
        expect(pools.map(pool => pool.id)).toEqual(['device:1', 'device:0', 'host'])
    })
})

// The metrics surface publishes absolute bytes next to the percentages, plus
// the metric definition (the signature) the bytes were measured under. Fixtures
// follow the current producer vocabulary (services/nvpair-node-info/pools.go).
describe('absolute memory bytes and the metrics signature', () => {
    it('reports absolute GPU and system memory bytes instead of requiring reconstruction', () => {
        const state = getModularBridgeState()
        const hostUuid = 'absolute-memory-bytes'
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [
                {
                    hostUuid,
                    discoveryRecordId: `record:${hostUuid}`,
                    identityVerification: 'pinned',
                    info: {
                        hostUuid,
                        // The measured 64 GiB M2 Max shape, with a telemetry
                        // timestamp so the metrics surface actually emits.
                        GPUs: [
                            {
                                name: 'Apple M2 Max',
                                vram_bytes: 60129542144,
                                vram_used_bytes: 48758800384,
                                pool_id: 'host'
                            }
                        ],
                        memory: {
                            total_bytes: 68719476736,
                            used_bytes: 46552981504,
                            pools: [
                                {
                                    id: 'host',
                                    kind: 'unified',
                                    total_bytes: 68719476736,
                                    used_bytes: 46552981504,
                                    gpu_budget_bytes: 60129542144
                                }
                            ]
                        },
                        observedAt: 100_000
                    }
                }
            ]
        })

        // The absolute figures and the percent path are published together:
        // the percent must not drift while the byte fields are added. The
        // exact signature string pins the format across the boundary — the
        // store only ever compares it, so no other assertion would notice a
        // reformat.
        expect(emitBridgePush).toHaveBeenCalledWith(
            'metrics:update',
            expect.objectContaining({
                id: hostUuid,
                current: expect.objectContaining({
                    gpuVramUsedBytes: [{ id: `${hostUuid}:gpu:0`, value: 48758800384 }],
                    memoryUsedBytes: 46552981504,
                    gpuVramUsage: [
                        { id: `${hostUuid}:gpu:0`, value: (48758800384 / 60129542144) * 100 }
                    ],
                    signature:
                        'gpu:absolute-memory-bytes:gpu:0:60129542144;memory:68719476736|unified:68719476736'
                })
            })
        )
    })

    it('changes the metrics signature when a GPU ceiling changes', () => {
        const state = getModularBridgeState()
        const hostUuid = 'signature-ceiling-change'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        // The wired limit moved under the same GPU id; every other figure in
        // the frame holds still.
        const info = (vramBytes: number, observedAt: number) => ({
            hostUuid,
            GPUs: [
                {
                    name: 'Apple M2 Max',
                    vram_bytes: vramBytes,
                    vram_used_bytes: 48758800384,
                    pool_id: 'host'
                }
            ],
            memory: {
                total_bytes: 68719476736,
                used_bytes: 46552981504,
                pools: [
                    {
                        id: 'host',
                        kind: 'unified',
                        total_bytes: 68719476736,
                        used_bytes: 46552981504,
                        gpu_budget_bytes: 60129542144
                    }
                ]
            },
            observedAt
        })

        vi.mocked(emitBridgePush).mockClear()
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: info(68719476736, 100_000) }]
        })
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: info(60129542144, 101_000) }]
        })

        const signatures = vi
            .mocked(emitBridgePush)
            .mock.calls.flatMap(([, payload]) =>
                typeof payload === 'object' && payload !== null && 'current' in payload
                    ? [payload.current.signature]
                    : []
            )
        expect(signatures).toHaveLength(2)
        expect(signatures[0]).not.toBe(signatures[1])
    })

    it('keeps the metrics signature stable when only a pool id changes', () => {
        const state = getModularBridgeState()
        const hostUuid = 'signature-pool-id-stability'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        // The collector appended a recovered adapter: the device ordinal
        // renumbers — with the GPU's attachment label, which is the same
        // response-local label — while every capacity and usage figure holds
        // still. The signature names the metric definition, and a renumbering
        // changes no measurement, so this test fails if a pool id (or the
        // attachment label) ever participates in it.
        const info = (poolId: string, observedAt: number) => ({
            hostUuid,
            GPUs: [
                {
                    name: 'Discrete GPU',
                    vram_bytes: 25757220864,
                    vram_used_bytes: 8589934592,
                    pool_id: poolId
                }
            ],
            memory: {
                total_bytes: 34359738368,
                used_bytes: 17179869184,
                pools: [
                    {
                        id: poolId,
                        kind: 'device',
                        total_bytes: 25757220864,
                        used_bytes: 8589934592
                    },
                    { id: 'host', kind: 'host', total_bytes: 8589934592, used_bytes: 8589934592 }
                ]
            },
            observedAt
        })

        vi.mocked(emitBridgePush).mockClear()
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: info('device:0', 100_000) }]
        })
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: info('device:1', 101_000) }]
        })

        const signatures = vi
            .mocked(emitBridgePush)
            .mock.calls.flatMap(([, payload]) =>
                typeof payload === 'object' && payload !== null && 'current' in payload
                    ? [payload.current.signature]
                    : []
            )
        expect(signatures).toHaveLength(2)
        expect(signatures[0]).toBe(signatures[1])
    })

    it('keeps the metrics signature stable when only headroom moves', () => {
        const state = getModularBridgeState()
        const hostUuid = 'signature-headroom-churn'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        // Headroom moves every tick — that is what it measures. The two frames
        // differ only in the host pool's `available_bytes`: every structural
        // figure holds. If either change detector watched the field, frame 2
        // would re-push topology and restart retained history on a healthy
        // node, and the pool comparison would repaint a card nothing changed.
        const info = (availableBytes: number, observedAt: number) => ({
            hostUuid,
            GPUs: [
                {
                    name: 'Discrete GPU',
                    vram_bytes: 25757220864,
                    vram_used_bytes: 8589934592,
                    pool_id: 'device:0'
                }
            ],
            memory: {
                total_bytes: 34359738368,
                used_bytes: 2466824192,
                pools: [
                    {
                        id: 'device:0',
                        kind: 'device',
                        total_bytes: 25757220864,
                        used_bytes: 8589934592,
                        available_bytes: 17167286272
                    },
                    {
                        id: 'host',
                        kind: 'host',
                        total_bytes: 34359738368,
                        used_bytes: 2466824192,
                        available_bytes: availableBytes
                    }
                ]
            },
            observedAt
        })

        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: info(31892914176, 100_000) }]
        })
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: info(21474836480, 101_000) }]
        })

        const updates = vi
            .mocked(emitBridgePush)
            .mock.calls.flatMap(([, payload]) =>
                typeof payload === 'object' && payload !== null && 'current' in payload
                    ? [payload]
                    : []
            )
        expect(updates).toHaveLength(2)
        // The headroom moved and reached the metric...
        expect(updates[0].current.memoryAvailableBytes).toBe(31892914176)
        expect(updates[1].current.memoryAvailableBytes).toBe(21474836480)
        // ...without touching the metric definition...
        expect(updates[0].current.signature).toBe(updates[1].current.signature)
        // ...and without re-pushing topology: frame 1's insert is the only
        // `nodes:upsert`, so the pool comparison ignores the field too.
        expect(
            vi.mocked(emitBridgePush).mock.calls.filter(([method]) => method === 'nodes:upsert')
        ).toHaveLength(1)
    })
})

// The producer omits `vram_used_bytes` for an adapter it never sampled
// (services/nvpair-node-info/main.go `buildResponseAt` sets it only when the
// stats snapshot has an entry for that adapter), so a GPU can carry a
// published ceiling and no usage at all. The bridge must carry that absence
// through the metrics payload instead of converting it to `0`: a zero sample
// here is what let the UI print `0 B / 24 GB` for a node that never measured.
describe('GPU usage presence in broker snapshots', () => {
    it('preserves absent GPU usage as absence and keeps an explicit zero measured', () => {
        const state = getModularBridgeState()
        const hostUuid = 'gpu-usage-presence'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        // Three adapters share one published ceiling: one the node never
        // sampled, one with a measured figure, and one publishing an explicit
        // 0. The explicit zero is a reading and stays one; only the absence
        // travels as absence.
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [
                {
                    ...node,
                    info: {
                        hostUuid,
                        GPUs: [
                            { name: 'Unsampled GPU', vram_bytes: 25757220864 },
                            {
                                name: 'Sampled GPU',
                                vram_bytes: 25757220864,
                                vram_used_bytes: 8589934592
                            },
                            { name: 'Idle GPU', vram_bytes: 25757220864, vram_used_bytes: 0 }
                        ],
                        observedAt: 100_000
                    }
                }
            ]
        })

        const metricsUpdates = vi
            .mocked(emitBridgePush)
            .mock.calls.flatMap(([, payload]) =>
                typeof payload === 'object' && payload !== null && 'current' in payload
                    ? [payload]
                    : []
            )
        expect(metricsUpdates).toHaveLength(1)
        const current = metricsUpdates[0].current
        // One entry per GPU, ids and order intact: the series arrays stay
        // positionally aligned with the topology.
        expect(current.gpuVramUsedBytes.map(sample => sample.id)).toEqual([
            `${hostUuid}:gpu:0`,
            `${hostUuid}:gpu:1`,
            `${hostUuid}:gpu:2`
        ])
        expect(current.gpuVramUsedBytes.map(sample => sample.value)).toEqual([
            undefined,
            8589934592,
            0
        ])
        // The percentage series carries no point for the unmeasured GPU: a
        // percent of 0 over an unmeasured numerator is the same fabrication
        // in a different unit.
        expect(current.gpuVramUsage.map(sample => sample.value)).toEqual([
            undefined,
            (8589934592 / 25757220864) * 100,
            0
        ])
    })

    it('keeps the metrics signature stable when a usage figure first appears', () => {
        const state = getModularBridgeState()
        const hostUuid = 'gpu-usage-presence-signature'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        // The stats snapshot fills in late: the ceiling is published from the
        // first frame, the usage figure only later. Presence is not part of
        // the metric definition, so both frames must carry one signature —
        // a history restart here would discard the points that preceded it.
        const info = (vramUsedBytes: number | undefined, observedAt: number) => ({
            hostUuid,
            GPUs: [
                {
                    name: 'Discrete GPU',
                    vram_bytes: 25757220864,
                    ...(vramUsedBytes === undefined ? {} : { vram_used_bytes: vramUsedBytes })
                }
            ],
            memory: {
                total_bytes: 34359738368,
                pools: [
                    { id: 'device:0', kind: 'device', total_bytes: 25757220864 },
                    { id: 'host', kind: 'host', total_bytes: 34359738368 }
                ]
            },
            observedAt
        })

        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: info(undefined, 100_000) }]
        })
        state.handleNotification({
            source: 'broker',
            method: 'discovery:node-info',
            params: { ...node, info: info(8589934592, 101_000) }
        })

        const signatures = vi
            .mocked(emitBridgePush)
            .mock.calls.flatMap(([, payload]) =>
                typeof payload === 'object' && payload !== null && 'current' in payload
                    ? [payload.current.signature]
                    : []
            )
        expect(signatures).toHaveLength(2)
        expect(signatures[0]).toBe(signatures[1])
    })

    it('starts an unmeasured GPU series empty and fills it when the figure arrives', () => {
        let deliver: ((metrics: NodeItemMetrics) => void) | undefined
        const onUpdate = vi.fn<Window['pairApi']['metrics']['onUpdate']>(handler => {
            deliver = handler
            return () => {
                deliver = undefined
            }
        })
        const onRemove = vi.fn<Window['pairApi']['nodes']['onRemove']>(() => () => {})
        vi.stubGlobal('window', { pairApi: { nodes: { onRemove }, metrics: { onUpdate } } })
        useMetricsStore.getState().initialize()

        const state = getModularBridgeState()
        const hostUuid = 'gpu-usage-presence-store'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        const info = (vramUsedBytes: number | undefined, observedAt: number) => ({
            hostUuid,
            GPUs: [
                {
                    name: 'Discrete GPU',
                    vram_bytes: 25757220864,
                    ...(vramUsedBytes === undefined ? {} : { vram_used_bytes: vramUsedBytes })
                }
            ],
            observedAt
        })

        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: info(undefined, 100_000) }]
        })
        state.handleNotification({
            source: 'broker',
            method: 'discovery:node-info',
            params: { ...node, info: info(8589934592, 101_000) }
        })

        const metricsUpdates = vi
            .mocked(emitBridgePush)
            .mock.calls.flatMap(([, payload]) =>
                typeof payload === 'object' && payload !== null && 'current' in payload
                    ? [payload]
                    : []
            )
        expect(metricsUpdates).toHaveLength(2)
        if (!deliver) throw new Error('metrics subscription was not installed')
        deliver(metricsUpdates[0])

        // The entry exists for positional alignment, but its series holds no
        // points: the node has not measured this GPU's usage, and no synthetic
        // zero stands in for the absence.
        const afterFirstFrame = useMetricsStore.getState().nodeMetrics.get(hostUuid)
        expect(afterFirstFrame?.gpuVramUsedBytes).toEqual([{ id: `${hostUuid}:gpu:0`, data: [] }])
        expect(afterFirstFrame?.gpuVramUsage).toEqual([{ id: `${hostUuid}:gpu:0`, data: [] }])

        deliver(metricsUpdates[1])
        // The figure arrives later: the series starts empty and receives the
        // real point — no prefill restart, no fabricated zero before it.
        const history = useMetricsStore.getState().nodeMetrics.get(hostUuid)
        expect(history?.gpuVramUsedBytes[0].data).toEqual([
            { timestamp: 101_000, value: 8589934592 }
        ])
        expect(history?.gpuVramUsage[0].data).toEqual([
            { timestamp: 101_000, value: (8589934592 / 25757220864) * 100 }
        ])
    })
})

// The bridge (main process) and the store (renderer) sit behind IPC in
// production; this composes them the way the app does: wire frames drive the
// bridge, and the payloads the bridge emits drive the store.
//
// Fixture honesty: today's producer cannot emit pools-unchanged with a
// different top-level total — pools.go appends the host pool carrying
// TotalBytes: hostTotal, the same figure main.go publishes as total_bytes,
// and that pool is the RAM percent series' denominator in practice. This
// test pins skew robustness, not current-producer behavior: the bridge parses
// totalBytes and pools independently from the wire, so a newer or different
// producer can desynchronize them, and this branch already decided (the
// `unknown` pool kind) that the desktop stays correct across producer skew.
// The test is not claiming today's producer can emit this frame pair.
describe('bridge output feeds the store', () => {
    it('restarts the memory percent series when its own denominator changes', () => {
        let deliver: ((metrics: NodeItemMetrics) => void) | undefined
        const onUpdate = vi.fn<Window['pairApi']['metrics']['onUpdate']>(handler => {
            deliver = handler
            return () => {
                deliver = undefined
            }
        })
        const onRemove = vi.fn<Window['pairApi']['nodes']['onRemove']>(() => () => {})
        vi.stubGlobal('window', { pairApi: { nodes: { onRemove }, metrics: { onUpdate } } })
        useMetricsStore.getState().initialize()

        const state = getModularBridgeState()
        const hostUuid = 'denominator-restart'
        const node = {
            hostUuid,
            discoveryRecordId: `record:${hostUuid}`,
            identityVerification: 'pinned'
        }
        // The pools are byte-identical across both frames — only the
        // top-level total moves. The GPU and CPU figures hold still so the
        // surviving utilization series carry observable values.
        //
        // Today's producer cannot emit this combination: it appends a host pool
        // carrying the same figure whenever host RAM is known. This pins
        // producer *skew* — the bridge parses `total_bytes` and `pools`
        // independently, so a newer or different producer can desynchronize
        // them — which is why the RAM series' denominator sits in its own
        // definition rather than leaning on that producer guarantee. See
        // `metricsSignature` for the full reasoning.
        const info = (totalBytes: number, observedAt: number) => ({
            hostUuid,
            GPUs: [
                {
                    name: 'Apple M2 Max',
                    vram_bytes: 60129542144,
                    vram_used_bytes: 48758800384,
                    utilization_percent: 42,
                    pool_id: 'host'
                }
            ],
            cpu: { name: 'Apple M2 Max', cores: 12, utilization_percent: 31 },
            memory: {
                total_bytes: totalBytes,
                used_bytes: 46552981504,
                pools: [
                    {
                        id: 'host',
                        kind: 'unified',
                        total_bytes: 68719476736,
                        used_bytes: 46552981504,
                        gpu_budget_bytes: 60129542144
                    }
                ]
            },
            observedAt
        })

        vi.mocked(emitBridgePush).mockClear()
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: info(68719476736, 100_000) }]
        })
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...node, info: info(137438953472, 101_000) }]
        })

        const metricsUpdates = vi
            .mocked(emitBridgePush)
            .mock.calls.flatMap(([, payload]) =>
                typeof payload === 'object' && payload !== null && 'current' in payload
                    ? [payload]
                    : []
            )
        expect(metricsUpdates).toHaveLength(2)
        // The denominator term alone separates the two definitions.
        expect(metricsUpdates[0].current.signature).not.toBe(metricsUpdates[1].current.signature)

        if (!deliver) throw new Error('metrics subscription was not installed')
        for (const update of metricsUpdates) deliver(update)

        const history = useMetricsStore.getState().nodeMetrics.get(hostUuid)

        // Both memory series restarted at the new denominator: the new sample
        // is the last point and the point before it is a prefill zero, not
        // the old-denominator sample.
        expect(history?.memoryUsedBytes.slice(-2)).toEqual([
            { timestamp: 100_000, value: 0 },
            { timestamp: 101_000, value: 46552981504 }
        ])
        expect(history?.memoryUsage.slice(-2)).toEqual([
            { timestamp: 100_000, value: 0 },
            { timestamp: 101_000, value: (46552981504 / 137438953472) * 100 }
        ])

        // The utilization series survived the restart with their old samples.
        expect(history?.cpuUtilization).toContainEqual({ timestamp: 100_000, value: 31 })
        expect(history?.gpuUtilization[0].data).toContainEqual({ timestamp: 100_000, value: 42 })
    })
})

// The memory-figure rule end to end: a producer frame arrives, the store
// keeps its series, and every surface (meters, rings, the tooltip's capacity
// source) reads the figure as current or absent — never as a frozen value
// painted current. The Linux Grace-Blackwell shape drives it: the adapter
// publishes no GPU capacity and the host pool is the only memory figure, so
// the host meter, its ring, and the unified tag all read the same delivered
// frame.
//
// Fixture honesty: the renderer's topology is captured after the frame that
// pushed a node — a usage-only change never re-pushes one (sameMemoryPool
// excludes usedBytes on purpose), so the pool figure the renderer holds is
// the last structural push's, and the meter must treat it as exactly that.
describe('memory figures delivered by the bridge read as current or absent', () => {
    const poolTotal = 137438953472

    // The bridge state is a singleton, and its metrics gate drops frames not
    // newer than the last one per node — so each test needs its own node id.
    function harness(nodeId: string) {
        let deliver: ((metrics: NodeItemMetrics) => void) | undefined
        const onUpdate = vi.fn<Window['pairApi']['metrics']['onUpdate']>(handler => {
            deliver = handler
            return () => {
                deliver = undefined
            }
        })
        const onRemove = vi.fn<Window['pairApi']['nodes']['onRemove']>(() => () => {})
        vi.stubGlobal('window', { pairApi: { nodes: { onRemove }, metrics: { onUpdate } } })
        useMetricsStore.getState().initialize()

        // A producer frame with a GB10 adapter (no published capacity) and a
        // unified host pool. The wire fields are omitempty: a frame that
        // carries no usage figure omits the keys entirely — absence is how
        // the node goes silent about memory while still reporting CPU, and
        // the clock keeps advancing. Two builders, not one ternary: a
        // conditional would normalize both frames into one type carrying an
        // `undefined`-valued `used_bytes`, which is not what a frame is.
        const frameWithoutUsage = (observedAt: number) => ({
            hostUuid: nodeId,
            GPUs: [{ name: 'NVIDIA GB10', utilization_percent: 90, pool_id: 'host' }],
            cpu: { name: 'GB10 CPU', cores: 12, utilization_percent: 31 },
            memory: {
                total_bytes: poolTotal,
                pools: [
                    { id: 'host', kind: 'unified', total_bytes: poolTotal, gpu_budget_bytes: 0 }
                ]
            },
            observedAt
        })
        const frameWithUsage = (usage: number, observedAt: number) => ({
            hostUuid: nodeId,
            GPUs: [
                {
                    name: 'NVIDIA GB10',
                    utilization_percent: 90,
                    vram_used_bytes: usage,
                    pool_id: 'host'
                }
            ],
            cpu: { name: 'GB10 CPU', cores: 12, utilization_percent: 31 },
            memory: {
                total_bytes: poolTotal,
                used_bytes: usage,
                pools: [
                    {
                        id: 'host',
                        kind: 'unified',
                        total_bytes: poolTotal,
                        used_bytes: usage,
                        gpu_budget_bytes: 0
                    }
                ]
            },
            observedAt
        })

        const pushFrame = (usage: number | undefined, observedAt: number): void => {
            vi.mocked(emitBridgePush).mockClear()
            const info =
                usage === undefined
                    ? frameWithoutUsage(observedAt)
                    : frameWithUsage(usage, observedAt)
            getModularBridgeState().handleNotification({
                source: 'broker',
                method: 'discovery:nodes-changed',
                params: [
                    {
                        hostUuid: nodeId,
                        discoveryRecordId: `record:${nodeId}`,
                        identityVerification: 'pinned',
                        info
                    }
                ]
            })
            const metricsUpdates = vi
                .mocked(emitBridgePush)
                .mock.calls.flatMap(([, payload]) =>
                    typeof payload === 'object' && payload !== null && 'current' in payload
                        ? [payload]
                        : []
                )
            expect(metricsUpdates).toHaveLength(1)
            if (!deliver) throw new Error('metrics subscription was not installed')
            deliver(metricsUpdates[0])
        }

        const history = () => useMetricsStore.getState().nodeMetrics.get(nodeId)
        const topology = () => getModularBridgeState().getNodesInitial().nodes[nodeId].topology

        return { pushFrame, history, topology }
    }

    it('leaves no host meter and no host ring while the node reports no usage figure', () => {
        const bridge = harness('memory-freshness-never-reported')
        bridge.pushFrame(undefined, 100_000)

        const meters = buildRoutingMemoryMeters(bridge.topology(), bridge.history())

        // The capacity is published, the usage is not: a meter here would
        // print a numerator the node never measured.
        expect(meters.some(meter => meter.id === 'host')).toBe(false)
        const rings = buildRadialChartMetrics(bridge.topology(), bridge.history())
        expect(rings.some(ring => ring.color === CHART_COLORS.MEMORY)).toBe(false)
        // And the unified tag still has its capacity to name: absence of a
        // meter says nothing about absence of a published pool total.
        expect(hostPoolPublishedBytes(bridge.topology())).toBe(poolTotal)
    })

    it('renders an explicit delivered zero as a measured zero', () => {
        // A wire-skew fixture, not current-producer behavior: omitempty drops
        // a real zero before it reaches the wire, so this frame shape only
        // arrives from a producer without that tag. The bridge and store must
        // still carry it as the measurement it claims to be — the same
        // distinction the producer-shaped tests make from the other side.
        const bridge = harness('memory-freshness-explicit-zero')
        bridge.pushFrame(0, 100_000)

        const hostMeter = buildRoutingMemoryMeters(bridge.topology(), bridge.history()).find(
            meter => meter.id === 'host'
        )

        expect(hostMeter?.usedBytes).toBe(0)
        // And the surface prints it as the measurement it claims to be: a
        // real `0 B`, not the absence sentence.
        expect(hostMeter && formatBytes(hostMeter.usedBytes)).toBe('0 B')
    })

    it('reads a dropout frame as absence and the next reporting frame as current', () => {
        const bridge = harness('memory-freshness-dropout')
        const state = getModularBridgeState()

        // Frame 1: the node reports host usage. This frame pushes the node,
        // so the renderer's topology carries the pool figure.
        bridge.pushFrame(46552981504, 100_000)
        const rendererTopology = state.getNodesInitial().nodes['memory-freshness-dropout'].topology
        expect(
            buildRoutingMemoryMeters(rendererTopology, bridge.history()).find(
                meter => meter.id === 'host'
            )?.usedBytes
        ).toBe(46552981504)

        // Frame 2: CPU still arrives, memory goes silent. No series ages, so
        // the store still holds the old point — the newest frame's silence is
        // what makes it absent.
        bridge.pushFrame(undefined, 101_000)
        // The store prefills a series' first frame with a zero point, so
        // assert the newest point, not the whole series: it is still frame
        // 1's sample, and that is the frozen-but-true figure the rule reads
        // as absence once the clock has moved on.
        const usage = bridge.history()?.memoryUsedBytes ?? []
        expect(usage[usage.length - 1]).toEqual({ timestamp: 100_000, value: 46552981504 })
        const cpu = bridge.history()?.cpuUtilization
        expect(cpu && cpu[cpu.length - 1].timestamp).toBe(101_000)

        // The renderer never received a replacement topology: a usage-only
        // change is not a node change (sameMemoryPool omits usedBytes by
        // design), so the pool figure it holds is still frame 1's. That is
        // precisely the stale value the meter must not paint as current.
        expect(rendererTopology.pools.find(pool => pool.id === 'host')?.usedBytes).toBe(46552981504)
        const meters = buildRoutingMemoryMeters(rendererTopology, bridge.history())
        expect(meters.some(meter => meter.id === 'host')).toBe(false)
        const rings = buildRadialChartMetrics(rendererTopology, bridge.history())
        expect(rings.some(ring => ring.color === CHART_COLORS.MEMORY)).toBe(false)

        // Frame 3: the figure returns. The frame that carries it stamps it
        // with the clock, and the meter and ring are back on that frame.
        bridge.pushFrame(50440315827, 102_000)
        expect(
            buildRoutingMemoryMeters(rendererTopology, bridge.history()).find(
                meter => meter.id === 'host'
            )?.usedBytes
        ).toBe(50440315827)
        const restoredRings = buildRadialChartMetrics(rendererTopology, bridge.history())
        expect(restoredRings.some(ring => ring.color === CHART_COLORS.MEMORY)).toBe(true)
    })
})
