// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { Workload, WorkloadCancelRequest } from '@/shared/types/workloads'

/**
 * The cancel request for a job, or null when this node cannot cancel it.
 *
 * Only a job still in flight can be cancelled, and only by the node that
 * received it: that node's proxy holds the job's connection, and no other node
 * does. A record without a `runId` cannot be addressed safely, because the id
 * alone may belong to an earlier run of the proxy.
 */
export function workloadCancelRequest(
    workload: Workload,
    selfId: string | null
): WorkloadCancelRequest | null {
    if (workload.state !== 'queued' && workload.state !== 'running') return null
    if (!selfId || workload.originatedFrom !== selfId) return null
    if (!workload.runId) return null
    return {
        originatedFrom: workload.originatedFrom,
        engine: workload.engine,
        runId: workload.runId,
        id: workload.id
    }
}
