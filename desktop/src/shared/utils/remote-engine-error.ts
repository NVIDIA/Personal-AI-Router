// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { ServiceError } from '@/shared/types/errors'

type RemoteOperation = 'remote-install' | 'remote-update'

export function remoteEngineErrorId(
    operation: RemoteOperation,
    engine: string,
    target: string
): string {
    return `pair-ui:${operation}:${engine}:${target}`
}

// nodeId always identifies the error's origin. A controller records the retry
// target in its stable ID, which survives a round trip through nvpair-errors.
export function errorTargetNode(error: ServiceError): string | undefined {
    if (error.operation !== 'remote-install' && error.operation !== 'remote-update')
        return error.nodeId
    if (!error.engineType) return undefined
    const prefix = remoteEngineErrorId(error.operation, error.engineType, '')
    return error.id.startsWith(prefix) ? error.id.slice(prefix.length) || undefined : undefined
}
