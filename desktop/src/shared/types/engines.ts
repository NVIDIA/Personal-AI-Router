// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import {
    EngineManagerNames,
    EngineOperationTypes,
    EngineProcessStatuses,
    EngineSources,
    EngineTypes,
    ModelExpiries,
    ModelItemStatuses
} from '@/shared/constants/engines'

/**
 * Canonical engine identifier — a closed literal union of every engine PAIR
 * ships. This codebase has no concept of "custom" or "user-registered"
 * engines: every engine is built in to the binary and listed in the
 * `EngineTypes` const tuple. Always prefer this type over `string` for
 * engine identifiers so the compiler flags typos like `'olllama'` or stale
 * literal values. Strings arriving from service bridge payloads or config JSON
 * must be narrowed via `isEngineType()` at the boundary.
 */
export type EngineType = (typeof EngineTypes)[number]

/**
 * An engine identifier in `nvpair-engine-manager`'s spelling, as it appears in
 * JSON-RPC params and notification payloads. Convert at the boundary with
 * `engineManagerName()` / `engineTypeFromManagerName()`; keep `EngineType`
 * everywhere inside PAIR.
 */
export type EngineManagerName = (typeof EngineManagerNames)[EngineType]

export type EngineSource = (typeof EngineSources)[number]

export interface EngineUpdateCheckFailure {
    reason: 'github-rate-limit' | 'check-failed'
    lastSuccessAt?: number
    nextRetryAt?: number
}

export interface EngineStatusData {
    updateCheckFailure?: EngineUpdateCheckFailure
    engineType: EngineType
    nodeId: string
    processStatus: EngineProcessStatus
    /**
     * Configured bind port for the engine HTTP server when installed (same value when stopped vs running).
     * Null when not installed, or for an engine with no server port.
     */
    enginePort: number | null
    /** PAIR's proxy port for this engine (e.g. Ollama 54301). Always set when the engine is installed. */
    proxyPort: number | null
    /**
     * Installed engine binary version reported by the owning node, when the
     * current status source exposes it. Undefined for nodes that have not
     * reported version data or engines that are not installed.
     */
    installedVersion?: string
}

export type ModelItemStatus = (typeof ModelItemStatuses)[number]

export type ModelExpiry = (typeof ModelExpiries)[number]

/** nodeId → engineType → status (sparse: only types reported by the service). */
export type EngineStatusByNode = Map<string, Map<EngineType, EngineStatusData>>

/**
 * Engine status domain -- broadcast per engine per node when process state changes.
 * Replaces the process/port/autoStart portion of the monolithic BackendInfo.
 */

export type EngineProcessStatus = (typeof EngineProcessStatuses)[number]

export type EngineOperationType = (typeof EngineOperationTypes)[number]

export interface EngineProgress {
    engineType: EngineType
    nodeId: string
    nodeName: string
    operation: EngineOperationType
    /** Set for model operations (pull, load, unload, delete). */
    model?: string
    /** 'started' | 'downloading' | 'complete' | 'error' | engine-specific status string. */
    status: string
    percent?: number
    completed?: number
    total?: number
    error?: string
}

/** Update reported by the engine manager on the named node. */
export type EngineUpdateAvailable = {
    nodeId: string
    engineType: EngineType
    currentVersion: string
    latestVersion: string
    releaseUrl: string
    /** Present when the owning engine manager supports cluster-wide dismissal. */
    noticeDismissed?: boolean
} & (
    | { installType: 'managed'; downloadUrl?: string }
    | { installType: 'external'; downloadUrl: string }
)

export type EngineUpdateNoticeTarget = Pick<
    EngineUpdateAvailable,
    'nodeId' | 'engineType' | 'latestVersion'
>

export interface EngineModels {
    engineType: EngineType
    nodeId: string
    models: ModelItem[]
    /**
     * Whether the model list was read. False when it could not be, such as a
     * peer's stopped vLLM whose downloaded models never arrived, so an empty
     * list must not be shown as "nothing downloaded".
     */
    inventoryKnown: boolean
}

export interface ModelItem {
    name: string
    size: number
    downloaded: boolean
    status: ModelItemStatus
    parameterSize: string
    quantization: string
    family: string
    digest: string
    /** VRAM consumed by the model when loaded (bytes). */
    sizeVram: number | null
    /** Timestamp when the engine will auto-unload this model. */
    expiresAt: string | null
    /** User-configured keep_alive duration sent when loading the model. */
    expiry: ModelExpiry
    /**
     * Original key used to pull/download this model (e.g. HuggingFace `author/repo/file.gguf`).
     * Stored alongside the model so sync can reproduce the pull on other nodes.
     * Absent for models whose `name` is already a valid pull key (e.g. Ollama tags).
     */
    pullKey?: string
    /**
     * Engine-reported model capabilities (lowercase). Known values include
     * `'vision'`, `'tools'`, `'embedding'`, `'completion'`, `'thinking'`.
     * Empty array when the engine does not expose capability metadata for
     * this model. Consumers that don't care can ignore; the chat UI uses
     * `'vision'` to gate image attachment affordances.
     */
    capabilities: string[]
}
