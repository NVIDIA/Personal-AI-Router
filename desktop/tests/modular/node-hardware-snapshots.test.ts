// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { afterEach, describe, expect, it, vi } from 'vitest'
import type { NodeIdentityVerification } from '@/shared/types/cluster'

vi.mock('electron', () => ({ BrowserWindow: { getAllWindows: () => [] } }))
vi.mock('@/electron/window', () => ({ createOverviewWindow: vi.fn() }))
vi.mock('@/electron/service-bridge/broadcaster', () => ({
    emitBridgePush: vi.fn<typeof emitBridgePush>()
}))

import { emitBridgePush } from '@/electron/service-bridge/broadcaster'
import { getModularBridgeState } from '@/electron/service-bridge/modular-state'

afterEach(() => vi.restoreAllMocks())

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

    // Type aliases rather than interfaces: the bridge params are JsonValue, and
    // only an alias carries the implicit index signature that requires.
    type GpuReading = {
        name: string
        vram_bytes?: number
        vram_used_bytes?: number
        utilization_percent?: number
        utilization_known?: boolean
        vram_used_known?: boolean
    }

    type NodeInfoSample = {
        hostUuid: string
        GPUs: GpuReading[]
        cpu?: { name: string; utilization_percent?: number }
        telemetryValid: boolean
        msSince: number
        observedAt: number
    }

    /**
     * Delivers a node the way the broker does: the discovery record that introduces
     * it, then a node-info observation carrying `sample` with a newer observedAt.
     * The pushed-metrics spy is cleared between the two, so a test asserting on a
     * metrics:update sees only what the observation itself produced.
     */
    function deliverNodeInfo(sample: NodeInfoSample): void {
        const state = getModularBridgeState()
        const record = {
            hostUuid: sample.hostUuid,
            discoveryRecordId: `record:${sample.hostUuid}`,
            identityVerification: 'pinned'
        }
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: [{ ...record, info: sample }]
        })
        vi.mocked(emitBridgePush).mockClear()
        state.handleNotification({
            source: 'broker',
            method: 'discovery:node-info',
            params: { ...record, info: { ...sample, observedAt: 101_000 } }
        })
    }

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
            GPUs: [{ name: 'Cached GPU', utilization_percent: 25, utilization_known: true }],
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
            GPUs: [{ name: 'Cached GPU', utilization_percent: 25, utilization_known: true }],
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

    // The cpu and memory objects are absent when the node could not measure them,
    // which is a different claim from measuring zero. A zero here draws a CPU-only
    // node's card at full idle, and the em dash a user would read as "no data" is
    // unreachable because the bridge never sends a gap.
    it('omits CPU and memory percentages the node could not measure', () => {
        deliverNodeInfo({
            hostUuid: 'system-without-cpu-memory',
            GPUs: [],
            telemetryValid: false,
            msSince: 0,
            observedAt: 100_000
        })

        expect(emitBridgePush).toHaveBeenCalledWith(
            'metrics:update',
            expect.objectContaining({
                id: 'system-without-cpu-memory',
                current: expect.objectContaining({
                    cpuUtilization: undefined,
                    memoryUsage: undefined
                })
            })
        )
    })

    // A Windows node keeps certifying fresh, valid telemetry while its GPU counters
    // fall out of reach, and reports the adapter with no reading for it. Publishing
    // that as 0% displayed a card running inference at 98% as the idlest in the
    // cluster, so an unmeasured reading must arrive without a value at all.
    it('omits GPU readings the node did not measure', () => {
        deliverNodeInfo({
            hostUuid: 'system-with-unread-gpu',
            GPUs: [
                {
                    name: 'Unread GPU',
                    vram_bytes: 16384,
                    vram_used_bytes: 9216,
                    utilization_percent: 0
                }
            ],
            cpu: { name: 'CPU', utilization_percent: 7 },
            telemetryValid: true,
            msSince: 500,
            observedAt: 100_000
        })

        expect(emitBridgePush).toHaveBeenCalledWith(
            'metrics:update',
            expect.objectContaining({
                id: 'system-with-unread-gpu',
                current: expect.objectContaining({
                    // A GPU with no provenance flags carries no percentage, which
                    // is not the same claim as a measured idle one.
                    gpuUtilization: [{ id: 'system-with-unread-gpu:gpu:0' }],
                    gpuVramUsage: [{ id: 'system-with-unread-gpu:gpu:0' }]
                })
            })
        )
    })

    // The same fields are what makes a real reading trustworthy, so a node that
    // says it measured both must still see its utilization and memory share.
    it('passes through GPU readings the node measured', () => {
        deliverNodeInfo({
            hostUuid: 'system-with-measured-gpu',
            GPUs: [
                {
                    name: 'Measured GPU',
                    vram_bytes: 16384,
                    vram_used_bytes: 4096,
                    utilization_percent: 40,
                    utilization_known: true,
                    vram_used_known: true
                }
            ],
            cpu: { name: 'CPU', utilization_percent: 7 },
            telemetryValid: true,
            msSince: 500,
            observedAt: 100_000
        })

        expect(emitBridgePush).toHaveBeenCalledWith(
            'metrics:update',
            expect.objectContaining({
                id: 'system-with-measured-gpu',
                current: expect.objectContaining({
                    gpuUtilization: [{ id: 'system-with-measured-gpu:gpu:0', value: 40 }],
                    gpuVramUsage: [{ id: 'system-with-measured-gpu:gpu:0', value: 25 }]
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
