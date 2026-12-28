// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { EngineInitialState } from '@/shared/types/engine-api'
import type {
    EngineModels,
    EngineProcessStatus,
    EngineProgress,
    EngineStatusData,
    EngineType,
    EngineUpdateAvailable,
    EngineUpdateCheckFailure,
    ModelItem
} from '@/shared/types/engines'
import type { LogEntry, LogPage } from '@/shared/types/log'
import type { NodeItemMetrics } from '@/shared/types/metrics'
import type { NodeItem } from '@/shared/types/nodes'
import type { MemoryPoolInfo, MemoryPoolKind } from '@/shared/types/hardware'
import type { ServiceError, ServiceErrorAction, ServiceErrorSeverity } from '@/shared/types/errors'
import type { Workload, WorkloadState } from '@/shared/types/workloads'
import type { ClusterNode, Invite, NodeIdentityVerification } from '@/shared/types/cluster'
import type { WsInvokeResponse } from '@/shared/types/ws-channels'
import { MODULAR_ENGINE_LIFECYCLE_CALL_TIMEOUT_MS } from '@/shared/constants/modular-runtime'
import { WorkloadStates } from '@/shared/constants/workloads'
import { EngineTypes, EnginesListingModelsWhenStopped } from '@/shared/constants/engines'
import {
    emptyEngineModels,
    emptyEngineStatus,
    engineManagerName,
    engineTypeFromManagerName,
    isEngineType,
    unsupportedEngineStatus
} from '@/shared/utils/engines'
import { engineProgressKey, isEnginePullOutcome } from '@/shared/utils/engine-progress'
import { workloadKey } from '@/shared/utils/workloads'
import { currentPlatform, platformDisplayName } from '@/shared/utils/platform'
import { emitBridgePush } from './broadcaster'
import { mergePullProgressPercent } from './pull-error-handling'
import type { JsonObject, JsonRpcNotification, JsonValue } from './json-rpc-subprocess'
import { serviceLogLevel } from './service-log-level'
import {
    isProxyEngine,
    PROXY_ENGINES,
    proxyEngineFromSource,
    proxySourceForEngine,
    type ProxyEngine,
    type ProxyNodeSource
} from './proxy-engines'

// Live node sources are the reverse proxies, relayed through the broker, and
// the broker's consolidated discovery snapshot. Electron does not consume
// worker discovery protocols directly.
type BrokerNodeSource = ProxyNodeSource | 'broker'

/** Per-engine presence on a node — each proxy reports its own engine. */
interface EnginePresence {
    up: boolean
    /**
     * The node's promoted inference **proxy** port for this engine, as
     * advertised in discovery. Under secure inference the broker registers the
     * `ol`/`lm` service at the proxy's port — never the engine's own port, which
     * is loopback-private and reachable by peers only through that proxy's
     * cluster-mTLS ingress. The engine's real server port is not in discovery;
     * it comes from `engine:remote-get-installed` facts (a peer) or
     * engine-manager status (self).
     */
    port: number
    version: string | null
}

/**
 * Installed and running state reported by the node's engine manager, locally
 * or through a pinned peer's control surface.
 */
interface EngineManagerFacts {
    installed: boolean
    running: boolean
    starting: boolean
    awaitingModel: boolean
    healthy: boolean
    port: number
    /** The engine manager's own offer, unvalidated until applied. */
    update: JsonValue | undefined
    noticeDismissed?: boolean
    updateCheckFailure?: EngineUpdateCheckFailure
}

function checkTimestamp(value: JsonValue | undefined): number | undefined {
    return typeof value === 'number' &&
        Number.isSafeInteger(value) &&
        value > 0 &&
        Number.isFinite(new Date(value).getTime())
        ? value
        : undefined
}

function updateCheckFailure(value: JsonValue | undefined): EngineUpdateCheckFailure | undefined {
    const failure = objectValue(value)
    if (!failure || (failure.reason !== 'github-rate-limit' && failure.reason !== 'check-failed'))
        return undefined
    return {
        reason: failure.reason,
        lastSuccessAt: checkTimestamp(failure.lastSuccessAt),
        nextRetryAt: checkTimestamp(failure.nextRetryAt)
    }
}

function engineManagerFacts(obj: JsonObject): EngineManagerFacts {
    return {
        installed: booleanValue(obj.installed),
        running: booleanValue(obj.running),
        starting: booleanValue(obj.starting),
        awaitingModel: booleanValue(obj.awaiting_model),
        healthy: booleanValue(obj.healthy),
        port: numberValue(obj.port),
        updateCheckFailure:
            obj.installed === true ? updateCheckFailure(obj.updateCheckFailure) : undefined,
        update: obj.update,
        noticeDismissed:
            typeof obj.updateNoticeDismissed === 'boolean' ? obj.updateNoticeDismissed : undefined
    }
}

/**
 * The process status an engine-manager `EngineStatus` reports. `starting` covers
 * a start in flight whoever began it (install-then-start, a settings restart, a
 * restore at launch, the terminal interface), which for vLLM can take minutes.
 */
function factsProcessStatus(facts: {
    installed: boolean
    running: boolean
    starting: boolean
    awaitingModel: boolean
}): EngineProcessStatus {
    if (facts.running) return 'running'
    if (facts.starting) return 'starting'
    if (facts.awaitingModel) return 'awaiting-model'
    return facts.installed ? 'stopped' : 'not-installed'
}

interface NodeHardware {
    gpus: ModularGpu[]
    cpu: ModularCpu | null
    memory: ModularMemory | null
    telemetryTimestamp?: number
    // Node-level list of inference-ready hardware ids from broker hardware, mapped
    // straight to SystemTopology.inferenceHardwareIds. undefined = the backend
    // does not report readiness yet (UI shows all GPUs). See the routing
    // limitations in docs/services-parity.md.
    inferenceHardwareIds?: string[]
}

interface ModularNode extends NodeHardware {
    discoveryRecordId?: string
    identityVerification?: NodeIdentityVerification
    // Row key: host UUID for local/pinned hosts, discovery record ID for
    // unverified discoveries. Proxy-only rows keep the proxy's operational key,
    // which may identify a configured manual engine target. An unverified
    // record cannot join a host's row just by claiming its UUID. The hostname
    // is display only (`name`), never a correlation key.
    id: string
    sources: BrokerNodeSource[]
    // Display hostname (broker `AvailableNode.name` / proxy `Node.Host`). Shown
    // to the user; never a correlation key.
    name: string
    host: string
    // Whether the node is a locally-trusted (pinned) peer and whether it already
    // belongs to a cluster, from broker discovery (`AvailableNode.trusted` /
    // `.clustered`). Absent on the proxy `node/*` feed (defaults false), so a
    // proxy-sourced update keeps the last broker-reported values on merge.
    // `clustered` gates invite eligibility (a node already in a cluster cannot be
    // invited into another).
    trusted: boolean
    clustered: boolean
    nodeInfoPort: number
    nodeInfoUp: boolean
    // The node's ranked addresses from broker discovery. Each snapshot replaces
    // this list so withdrawn addresses disappear. Proxy-only addresses stay in
    // their own list and are projected after the broker's ranking.
    brokerAddresses: string[]
    // Addresses known only to the proxy `node/*` feed (`Node.Addresses`), which
    // discovers independently of the broker. Projected behind the broker's order
    // by {@link nodeAddresses}, and the only address list a proxy-only node has.
    proxyAddresses: string[]
    // The service-ranked display address: prefer broker `ipAddress`, otherwise
    // use proxy `ip`. The UI displays this value without ranking addresses.
    reachableAddress: string
    // The node's unified model list, enriched by the broker daemon from the
    // peer's engine-manager `/v1/models` (models-http) and carried on
    // `AvailableNode.models`. It replaces the retired per-engine proxy
    // `models=` TXT as the remote-node model source; the local node still prefers
    // engine-manager `list_models`. Kept as the flat node-level union for the
    // fallback path (a peer that sends no per-engine attribution).
    models: string[]
    // Per-engine attribution of the enriched model list, keyed by engine-manager
    // engine name ("ollama", "lmstudio", "llamacpp"), carried on
    // `AvailableNode.modelsByEngine`.
    // When present it is authoritative — {@link toEngineModels} attributes each
    // model to the engine that actually serves it, so a dual-engine node no
    // longer blanks its cards. A present engine key with [] is known empty; an
    // empty object means no successful attribution (or a peer that predates
    // per-engine attribution) and falls back to {@link models}. Mirrors
    // noderec.DirectoryNode.EngineModels.
    modelsByEngine: Record<string, string[]>
    // Per-engine set of models currently loaded in memory, keyed by
    // engine-manager engine name ("ollama", "lmstudio", "llamacpp"), carried on
    // `AvailableNode.loadedByEngine`. Normally a subset of
    // {@link modelsByEngine}. An engine key with an empty list means
    // "running, nothing loaded"; a missing key means loaded state wasn't
    // reported. Drives {@link ModelItem.status} `'loaded'`. Empty object when no
    // engine reports loaded state. Mirrors noderec.DirectoryNode.LoadedByEngine.
    loadedByEngine: Record<string, string[]>
    // Per-engine downloaded inventory of an engine that advertises only the model
    // it can load (vLLM), carried on `AvailableNode.downloadedByEngine`. Its
    // {@link modelsByEngine} entry holds just the served name, for routing; this
    // lists every model it can load, read even while it is stopped, so the model
    // manager keeps its rows. Its {@link loadedByEngine} entry names models the
    // same way. A present key with [] means the inventory was read and is empty;
    // a missing key means it was not read. Mirrors
    // noderec.DirectoryNode.DownloadedByEngine.
    downloadedByEngine: Record<string, string[]>
    engines: Record<ProxyEngine, EnginePresence>
    lastSeen: number
}

function emptyPresence(): EnginePresence {
    return { up: false, port: 0, version: null }
}

function emptyEngines(): Record<ProxyEngine, EnginePresence> {
    return {
        ollama: emptyPresence(),
        'lm-studio': emptyPresence(),
        'llama-cpp': emptyPresence(),
        vllm: emptyPresence()
    }
}

/** Immutably set one engine's presence, preserving the other. */
function setEngine(
    engines: Record<ProxyEngine, EnginePresence>,
    engine: ProxyEngine,
    presence: EnginePresence
): Record<ProxyEngine, EnginePresence> {
    return { ...engines, [engine]: presence }
}

/**
 * A node's primary reachable service port: a live engine's promoted proxy port
 * when one is up (the endpoint peers route inference to), else the node-info
 * port. Display-only — never dialed directly for inference.
 */
function primaryServicePort(node: ModularNode): number {
    for (const engine of PROXY_ENGINES) {
        const presence = node.engines[engine]
        if (presence.up && presence.port > 0) return presence.port
    }
    return node.nodeInfoPort
}

/** Whether any proxy engine reports the node as up. */
function anyEngineUp(node: ModularNode): boolean {
    return PROXY_ENGINES.some(engine => node.engines[engine].up)
}

interface ModularGpu {
    name: string
    vramBytes: number
    // Usage as published; `undefined` when the node never sampled this
    // adapter — the wire omits the field (nvpair-node-info sets
    // `VramUsedBytes` only from a stats snapshot entry), and a ceiling with
    // no sampled usage is a real shape, not a malformed frame.
    vramUsedBytes: number | undefined
    utilizationPercent: number
    // Response-local id of the memory pool this GPU draws from (wire
    // `pool_id`); empty when the producer names none. The label itself is never
    // compared — a renumbering alone must not repaint — but whether the GPU is
    // attached to a pool at all is: see {@link sameGpuAttachment}.
    poolId: string
}

interface ModularCpu {
    name: string
    cores: number
    utilizationPercent: number
}

/**
 * One memory pool as the producer published it. `id` is a response-local label
 * — unique within one published topology, never an identity, never a key across
 * ticks — so it is parsed but never compared for change detection.
 */
interface ModularMemoryPool {
    id: string
    kind: MemoryPoolKind
    totalBytes: number
    // Usage as published; `undefined` when the producer omitted the field.
    usedBytes: number | undefined
    // Published no-swap headroom; `undefined` when the producer omitted the
    // field, never a computed 0.
    availableBytes: number | undefined
    gpuBudgetBytes: number
}

interface ModularMemory {
    totalBytes: number
    // Usage as published; `undefined` when the producer omitted the field.
    usedBytes: number | undefined
    pools: ModularMemoryPool[]
}

const appStartTime = new Date().toISOString()

function objectValue(value: JsonValue | undefined): JsonObject | null {
    if (!value || typeof value !== 'object' || Array.isArray(value)) return null
    return value
}

function stringValue(value: JsonValue | undefined): string {
    return typeof value === 'string' ? value : ''
}

/** The local engine manager selects the vendor URLs for this installation. */
function updateLink(value: JsonValue | undefined): string | undefined {
    if (typeof value !== 'string' || !URL.canParse(value)) return undefined
    const url = new URL(value)
    return url.protocol === 'https:' && !url.username && !url.password ? url.href : undefined
}

function numberValue(value: JsonValue | undefined): number {
    return typeof value === 'number' ? value : 0
}

/**
 * A usage figure that preserves absence: `undefined` when the wire omits the
 * field, so a figure the node never measured never becomes a `0` sample.
 * Ceilings and utilization keep {@link numberValue}. For ceilings that is
 * honest downstream: an absent ceiling is "no ceiling", gated by `> 0`.
 * For utilization it is a coercion, not a measurement: the bridge always
 * emits a number, but the wire omits `utilization_percent` when it is 0
 * (`GPUInfo.UtilizationPercent` is `omitempty`, and `decodeCPU` documents
 * that a disabled counter propagates 0 as an absent field), so an emitted
 * `0` can stand for "not reported" and the meters do not refuse it.
 * Utilization is outside the memory-figure rule's scope — that coercion is
 * not fixed here, only named.
 */
function numberOrUndefinedValue(value: JsonValue | undefined): number | undefined {
    return typeof value === 'number' ? value : undefined
}

/**
 * An install frame's percent, or undefined when the step is indeterminate. The
 * engine-manager omits percent (or sends 0) for steps it cannot measure; each
 * frame replaces the last, so a missing percent must not carry forward.
 */
function measuredPercent(value: JsonValue | undefined): number | undefined {
    const pct = numberValue(value)
    return pct > 0 ? pct : undefined
}

function booleanValue(value: JsonValue | undefined): boolean {
    return typeof value === 'boolean' ? value : false
}

function stringArrayValue(value: JsonValue | undefined): string[] {
    if (!Array.isArray(value)) return []
    return value.filter((entry): entry is string => typeof entry === 'string')
}

/**
 * Parse the broker `AvailableNode.modelsByEngine` map (engine name -> model
 * names). A missing/malformed field yields `{}`, which {@link modelsForEngine}
 * treats as "no attribution" and falls back to the flat union. Keyed by
 * engine-manager engine name ("ollama", "lmstudio").
 */
function parseModelsByEngine(value: JsonValue | undefined): Record<string, string[]> {
    const obj = objectValue(value)
    if (!obj) return {}
    const out: Record<string, string[]> = {}
    for (const [engine, list] of Object.entries(obj)) {
        out[engine] = stringArrayValue(list)
    }
    return out
}

/**
 * Read an optional string array, preserving the absent vs empty distinction the
 * `inference_hardware_ids` contract relies on: a missing field returns
 * `undefined` (backend reports no readiness — show all GPUs), an empty array
 * returns `[]` (no inference-ready hardware). See the routing limitations in
 * docs/services-parity.md.
 */
function optionalStringArrayValue(value: JsonValue | undefined): string[] | undefined {
    if (!Array.isArray(value)) return undefined
    return value.filter((entry): entry is string => typeof entry === 'string')
}

function nullableStringValue(value: JsonValue | undefined): string | null {
    return typeof value === 'string' ? value : null
}

function nullableNumberValue(value: JsonValue | undefined): number | null {
    return typeof value === 'number' ? value : null
}

function serviceErrorSeverity(value: JsonValue | undefined): ServiceErrorSeverity | undefined {
    return value === 'info' || value === 'warning' || value === 'error' ? value : undefined
}

function serviceErrorAction(value: JsonValue | undefined): ServiceErrorAction | undefined {
    return value === 'retry' || value === 'none' || value === 'dismiss' ? value : undefined
}

function parseServiceError(value: JsonValue | undefined): ServiceError | null {
    const obj = objectValue(value)
    if (!obj) return null
    const id = stringValue(obj.id)
    const message = stringValue(obj.message)
    if (!id || !message) return null

    const error: ServiceError = {
        id,
        message,
        timestamp: numberValue(obj.timestamp) || Date.now()
    }
    const severity = serviceErrorSeverity(obj.severity)
    if (severity) error.severity = severity
    const action = serviceErrorAction(obj.action)
    if (action) error.action = action
    const nodeId = stringValue(obj.nodeId)
    if (nodeId) error.nodeId = nodeId
    // The engine-manager stamps its own id (`lmstudio`); map it onto our closed
    // `EngineType` union so the renderer's retry/display logic recognizes it.
    // Unknown ids fall through unchanged (no retry affordance will match).
    const engineType = stringValue(obj.engineType)
    if (engineType) error.engineType = engineTypeFromManagerName(engineType) ?? engineType
    const operation = stringValue(obj.operation)
    if (operation) error.operation = operation
    const modelName = stringValue(obj.modelName)
    if (modelName) error.modelName = modelName
    const retryAt = numberValue(obj.retryAt)
    if (retryAt > 0 && Number.isFinite(new Date(retryAt).getTime())) error.retryAt = retryAt
    return error
}

/** Parse a `nvpair-errors` `errors:update` / `errors:get-initial` payload. */
export function parseServiceErrors(value: JsonValue | undefined): ServiceError[] {
    if (!Array.isArray(value)) return []
    const errors: ServiceError[] = []
    for (const entry of value) {
        const error = parseServiceError(entry)
        if (error) errors.push(error)
    }
    return errors
}

/**
 * Per-node proxy "upstream unreachable" warnings duplicate the node list's
 * offline group, so they are never surfaced in the error UI. Backend id shape:
 * `<engine>-proxy:upstream-unreachable:<nodeId>`
 * (services/nvpair-proxy/proxy.go `upstreamUnreachableID`).
 */
export function isUpstreamUnreachableError(error: ServiceError): boolean {
    return error.id.includes(':upstream-unreachable:')
}

const WORKLOAD_STATE_SET: ReadonlySet<string> = new Set(WorkloadStates)

function isWorkloadState(value: string): value is WorkloadState {
    return WORKLOAD_STATE_SET.has(value)
}

/** Parse a workload-manager `params.workloadInfo` into a typed Workload. */
function parseWorkload(value: JsonValue | undefined): Workload | null {
    const obj = objectValue(value)
    if (!obj) return null
    const id = stringValue(obj.id)
    if (!id) return null
    // The workload-manager stamps the engine-manager id (`lmstudio`); map it onto
    // our closed `EngineType` union (`lm-studio`) before narrowing so LM Studio
    // jobs are not silently dropped.
    const engine = engineTypeFromManagerName(stringValue(obj.engine))
    if (!engine) return null
    const stateValue = stringValue(obj.state)
    if (!isWorkloadState(stateValue)) return null

    const workload: Workload = {
        id,
        model: stringValue(obj.model),
        engine,
        state: stateValue,
        originatedFrom: nullableStringValue(obj.originatedFrom),
        createdAt: numberValue(obj.createdAt),
        startedAt: nullableNumberValue(obj.startedAt),
        completedAt: nullableNumberValue(obj.completedAt),
        error: nullableStringValue(obj.error),
        requesterId: nullableStringValue(obj.requesterId)
    }
    const scheduledOn = nullableStringValue(obj.scheduledOn)
    if (scheduledOn) workload.scheduledOn = scheduledOn
    return workload
}

/**
 * Parse a broker `workloads:get-initial` baseline (`{ workloads: workloadInfo[] }`,
 * ordered by createdAt). Each element is a bare `workloadInfo` — the same shape
 * carried inside a `workloads:upsert` `params.workloadInfo` — so it parses with
 * {@link parseWorkload} directly. Malformed entries are skipped.
 */
export function parseWorkloadsInitial(value: JsonValue | undefined): Workload[] {
    const obj = objectValue(value)
    const entries = Array.isArray(obj?.workloads) ? obj.workloads : []
    const workloads: Workload[] = []
    for (const entry of entries) {
        const workload = parseWorkload(entry)
        if (workload) workloads.push(workload)
    }
    return workloads
}

const PENDING_OP_IDLE_TIMEOUT_MS = 90_000
// Vendor installers can be quiet for minutes; allow a bounded 30-minute window.
const INSTALL_PENDING_OP_IDLE_TIMEOUT_MS = 30 * 60_000

/**
 * How long an optimistic status may stand without the backend resolving it.
 * A start is resolved by `engine:state-changed` once the engine passes its
 * readiness probe, and engines allow that probe minutes (vLLM 30, Ollama 10),
 * so a start keeps its marker for the awaited lifecycle envelope that already
 * outlasts every engine's readiness window. A shorter net shows a still-loading
 * engine as stopped, and its toggle then sends another Start instead of Stop.
 */
function pendingEngineOpIdleTimeoutMs(status: EngineProcessStatus): number {
    switch (status) {
        case 'installing':
            return INSTALL_PENDING_OP_IDLE_TIMEOUT_MS
        case 'starting':
            return MODULAR_ENGINE_LIFECYCLE_CALL_TIMEOUT_MS
        default:
            return PENDING_OP_IDLE_TIMEOUT_MS
    }
}

/**
 * The set of models a node reports loaded in memory for an engine, read from
 * `ModularNode.loadedByEngine` (enriched from the backend's per-engine
 * `loadedByEngine`), whose keys use the engine-manager's spelling.
 */
function loadedNamesForEngine(node: ModularNode | undefined, engineType: EngineType): Set<string> {
    return new Set(node?.loadedByEngine[engineManagerName(engineType)] ?? [])
}

function sameStringList(left: string[], right: string[]): boolean {
    if (left.length !== right.length) return false
    for (let index = 0; index < left.length; index += 1) {
        if (left[index] !== right[index]) return false
    }
    return true
}

/**
 * Order-insensitive comparison for de-duped string lists. mDNS browses report a
 * node's addresses (and TXT) in whatever order the responder returned them, so
 * an order-only change must NOT count as a node change.
 */
function sameStringSet(left: string[], right: string[]): boolean {
    if (left.length !== right.length) return false
    const set = new Set(left)
    for (const value of right) {
        if (!set.has(value)) return false
    }
    return true
}

/** Union two address lists, de-duped, keeping the first list's order. */
function mergeAddresses(existing: string[], next: string[]): string[] {
    const seen = new Set<string>()
    const out: string[] = []
    for (const addr of [...existing, ...next]) {
        if (!addr || seen.has(addr)) continue
        seen.add(addr)
        out.push(addr)
    }
    return out
}

/**
 * Every address a node is currently known to answer at: the broker's ranked
 * order first, then whatever only the proxy feed reported. The single effective
 * list supplies `NodeItem.allIpAddresses` and `AvailableNode.ipAddresses`, so
 * neither can outlive a broker re-rank.
 */
function nodeAddresses(node: ModularNode): string[] {
    return mergeAddresses(node.brokerAddresses, node.proxyAddresses)
}

/**
 * Prefer the service-ranked display address. `host` supplies an address when
 * the node's current feeds have not reported a canonical one.
 */
function primaryNodeAddress(node: ModularNode): string {
    return node.reachableAddress || node.host
}

function mergeSources(sources: BrokerNodeSource[], source: BrokerNodeSource): BrokerNodeSource[] {
    return sources.includes(source) ? sources : [...sources, source]
}

function removeSource(sources: BrokerNodeSource[], source: BrokerNodeSource): BrokerNodeSource[] {
    return sources.filter(entry => entry !== source)
}

function nvidiaGpuRank(gpu: ModularGpu): number {
    return gpu.name.toLowerCase().includes('nvidia') ? 0 : 1
}

/**
 * Narrow the wire `kind` string to the pool kinds this build knows, the way
 * {@link identityVerificationValue} narrows verification strings. Returns
 * `undefined` for anything else — a producer newer than this build — so the
 * caller keeps the pool's measurements visible under `'unknown'` instead of
 * dropping them or asserting a relationship the producer never claimed.
 */
function poolKindValue(value: JsonValue | undefined): MemoryPoolKind | undefined {
    return value === 'device' || value === 'host' || value === 'unified' ? value : undefined
}

function gpuArrayValue(value: JsonValue | undefined): ModularGpu[] {
    if (!Array.isArray(value)) return []
    const gpus: ModularGpu[] = []
    for (const entry of value) {
        const obj = objectValue(entry)
        if (!obj) continue
        gpus.push({
            name: stringValue(obj.name),
            vramBytes: numberValue(obj.vram_bytes),
            vramUsedBytes: numberOrUndefinedValue(obj.vram_used_bytes),
            utilizationPercent: numberValue(obj.utilization_percent),
            poolId: stringValue(obj.pool_id)
        })
    }
    return gpus.sort((left, right) => nvidiaGpuRank(left) - nvidiaGpuRank(right))
}

/**
 * Parse `memory.pools[]` in response order. Pools are never sorted or
 * reclassified here: the producer owns the inventory, and an unrecognized kind
 * keeps the pool with its real byte figures via the `?? 'unknown'` fallback
 * visible at this call site.
 */
function poolArrayValue(value: JsonValue | undefined): ModularMemoryPool[] {
    if (!Array.isArray(value)) return []
    const pools: ModularMemoryPool[] = []
    for (const entry of value) {
        const obj = objectValue(entry)
        if (!obj) continue
        pools.push({
            id: stringValue(obj.id),
            kind: poolKindValue(obj.kind) ?? 'unknown',
            totalBytes: numberValue(obj.total_bytes),
            usedBytes: numberOrUndefinedValue(obj.used_bytes),
            // The same absence-preserving reader: an omitted `available_bytes`
            // (unsampled usage, unknown ceiling, or usage at/above it) stays
            // `undefined` instead of becoming a fabricated `0`.
            availableBytes: numberOrUndefinedValue(obj.available_bytes),
            gpuBudgetBytes: numberValue(obj.gpu_budget_bytes)
        })
    }
    return pools
}

function cpuValue(value: JsonValue | undefined): ModularCpu | null {
    const obj = objectValue(value)
    if (!obj) return null
    return {
        name: stringValue(obj.name),
        cores: numberValue(obj.cores),
        utilizationPercent: numberValue(obj.utilization_percent)
    }
}

function memoryValue(value: JsonValue | undefined): ModularMemory | null {
    const obj = objectValue(value)
    if (!obj) return null
    return {
        totalBytes: numberValue(obj.total_bytes),
        usedBytes: numberOrUndefinedValue(obj.used_bytes),
        pools: poolArrayValue(obj.pools)
    }
}

function normalizeLastSeen(value: number): number {
    if (value <= 0) return Date.now()
    return value < 10_000_000_000 ? value * 1000 : value
}

/**
 * Whether both frames agree on whether the GPU names a pool at all.
 * Attachment *presence* is a relationship change worth repainting on; the label
 * itself never is. device:0 -> device:1 must stay silent, or a late-appended
 * recovered adapter renumbers every pool id and repaints every card. Presence
 * catches the Linux unclassified -> unified transition, where no capacity
 * figure changes — GPU capacity is unpublished there and the host pool keeps
 * its kind and figures while the sibling still draws on it — so only the
 * attachment tells the card's story.
 */
function sameGpuAttachment(left: string, right: string): boolean {
    return (left === '') === (right === '')
}

function sameGpu(left: ModularGpu, right: ModularGpu): boolean {
    return (
        left.name === right.name &&
        left.vramBytes === right.vramBytes &&
        sameGpuAttachment(left.poolId, right.poolId)
    )
}

function sameGpuList(left: ModularGpu[], right: ModularGpu[]): boolean {
    if (left.length !== right.length) return false
    for (let index = 0; index < left.length; index += 1) {
        if (!sameGpu(left[index], right[index])) return false
    }
    return true
}

function sameCpu(left: ModularCpu | null, right: ModularCpu | null): boolean {
    if (!left || !right) return left === right
    return left.name === right.name && left.cores === right.cores
}

/**
 * Pool capacity comparison. `usedBytes` and `availableBytes` are measurement
 * churn — excluded for the same reason {@link sameGpu} ignores `vramUsedBytes` —
 * and `id` is a response-local label whose `device:N` ordinals renumber when
 * the collector appends a recovered adapter. Neither change alters the node's
 * memory inventory, so neither may repaint a card on its own.
 *
 * The budget is the one figure this gate compares that {@link metricsSignature}
 * deliberately omits: a budget change moves the unified meter's ceiling, so
 * the card must repaint even though no retained series becomes incomparable.
 */
function sameMemoryPool(left: ModularMemoryPool, right: ModularMemoryPool): boolean {
    // `availableBytes` is headroom that moves every tick; watching it would
    // re-push topology and reset retained history on a healthy node.
    return (
        left.kind === right.kind &&
        left.totalBytes === right.totalBytes &&
        left.gpuBudgetBytes === right.gpuBudgetBytes
    )
}

function sameMemoryPoolList(left: ModularMemoryPool[], right: ModularMemoryPool[]): boolean {
    if (left.length !== right.length) return false
    for (let index = 0; index < left.length; index += 1) {
        if (!sameMemoryPool(left[index], right[index])) return false
    }
    return true
}

function sameMemory(left: ModularMemory | null, right: ModularMemory | null): boolean {
    if (!left || !right) return left === right
    // The top-level total can stay absent while the pools carry the capacity —
    // a device-only report has no `total_bytes` at all — so the pool set must
    // gate the repaint on its own, or the card would never update.
    return left.totalBytes === right.totalBytes && sameMemoryPoolList(left.pools, right.pools)
}

function sameInferenceHardwareIds(left?: string[], right?: string[]): boolean {
    // Preserve absent (undefined) vs empty ([]) — they mean different things.
    if (!left || !right) return left === right
    return sameStringList(left, right)
}

// Measurements and sample times do not change the node's hardware inventory.
function sameHardwareInventory(left: NodeHardware, right: NodeHardware): boolean {
    return (
        sameGpuList(left.gpus, right.gpus) &&
        sameCpu(left.cpu, right.cpu) &&
        sameMemory(left.memory, right.memory) &&
        sameInferenceHardwareIds(left.inferenceHardwareIds, right.inferenceHardwareIds)
    )
}

function modelItem(name: string, loaded = false): ModelItem {
    return {
        name,
        size: 0,
        downloaded: true,
        status: loaded ? 'loaded' : 'idle',
        parameterSize: '',
        quantization: '',
        family: '',
        digest: '',
        sizeVram: null,
        expiresAt: null,
        expiry: '10m',
        capabilities: []
    }
}

function toNodeItem(node: ModularNode, selfId: string | null): NodeItem {
    const ipAddress = primaryNodeAddress(node)
    const addresses = nodeAddresses(node)
    // `NodeItem.port` is the node's primary reachable service port: a live
    // engine's promoted proxy port when one is up, otherwise the node-info
    // port. This keeps the value meaningful regardless of which discovery source
    // produced the node (a proxy reports the promoted proxy port, the broker
    // reports the node-info port).
    const port = primaryServicePort(node)
    return {
        id: node.id,
        // Display label: the hostname, else the reachable address; never the raw
        // UUID key (falls back to it only if a node somehow has neither).
        name: node.name || ipAddress || node.id,
        // The backend evicts mDNS nodes on its own (~60s of unbroken silence with
        // no inference traffic from the node either), but manual nodes persist and
        // report reachability via flags. Reflect that so an unreachable/sleeping
        // node drops into the UI's offline group instead of lingering as an active
        // card.
        status: anyEngineUp(node) || node.nodeInfoUp ? 'active' : 'offline',
        ipAddress,
        port,
        allIpAddresses: addresses.length > 0 ? addresses : [ipAddress],
        topology: {
            cpu: {
                model: node.cpu?.name ?? '',
                cores: node.cpu?.cores ?? 0,
                threads: node.cpu?.cores ?? 0
            },
            gpus: node.gpus.map((gpu, index) => ({
                // Topology ids stay positional: pool ids are response-local and
                // must never become identities.
                id: `${node.id}:gpu:${index}`,
                name: gpu.name,
                vramTotal: gpu.vramBytes,
                poolId: gpu.poolId
            })),
            ram: node.memory?.totalBytes ?? 0,
            pools: (node.memory?.pools ?? []).map(
                (pool): MemoryPoolInfo => ({
                    id: pool.id,
                    kind: pool.kind,
                    totalBytes: pool.totalBytes,
                    usedBytes: pool.usedBytes,
                    availableBytes: pool.availableBytes,
                    gpuBudgetBytes: pool.gpuBudgetBytes
                })
            ),
            storage: [],
            inferenceHardwareIds: node.inferenceHardwareIds
        },
        // The local node's OS is known from the running process; the backend's
        // discovery/node-info plane reports no OS for remote nodes, so they fall
        // back to a placeholder. Remote OS is not reported by the current
        // discovery/node-info contract.
        os: node.id === selfId ? platformDisplayName(currentPlatform()) : 'Windows'
    }
}

/**
 * The metric definition, not a measurement: per GPU the positional metric id
 * with its ceiling, then the memory section — the top-level total with each
 * pool's kind and capacity. The top-level total is in the definition because
 * it is the denominator {@link toMetrics} divides `memoryUsage` by: a plotted
 * series' ceiling belongs in its own definition. Today that term duplicates
 * the host pool's capacity — the producer appends a host pool whenever host
 * RAM is known, carrying the same figure — but leaning on that would be a
 * silent cross-module dependency: the bridge parses `total_bytes` and `pools`
 * independently from the wire, and a producer publishing the total without a
 * host pool would mix ceilings in the RAM percent series with no reset and no
 * failing test. Pool ids stay out — they are response-local ordinals, and
 * `device:N` renumbers when the collector appends a recovered adapter, which
 * would restart history for a change that altered no measurement. Wire order
 * is kept without sorting: the GPU part is already positional-id-based, so a
 * reorder changes it regardless.
 *
 * The GPU budget stays out, unlike {@link sameMemoryPool}, which compares
 * `gpuBudgetBytes`, and the two may legitimately differ: the repaint gate
 * must notice a budget change because the unified meter's ceiling changes
 * with it, while no retained series becomes incomparable here — the producer
 * mirrors the budget into a unified GPU's `vram_bytes` (pinned by
 * services/nvpair-node-info/gpu_darwin_test.go:27), so a budget change
 * arrives as a GPU-ceiling change, which is in the signature. Off darwin no
 * share is published at all (`gpu_budget_other.go` returns 0 and the wire
 * omits it). If a GPU budget ever gets its own history series, the budget
 * must enter the signature.
 *
 * Usage figures stay out, presence included: a stats snapshot filling in a
 * usage figure must not restart history — the series starts empty and
 * receives points instead (see the bridge's usage-presence tests). Published
 * headroom (`available_bytes`) stays out too: it is derived from usage and
 * moves every tick, so a signature watching it would reset retained history
 * on every frame.
 */
function metricsSignature(node: ModularNode): string {
    const gpuDefinitions = node.gpus
        .map((gpu, index) => `${node.id}:gpu:${index}:${gpu.vramBytes}`)
        .join('|')
    const totalBytes = node.memory?.totalBytes ?? 0
    // Kind and capacity only: per-tick headroom (`availableBytes`) must not
    // churn the definition — see the doc above.
    const poolDefinitions = (node.memory?.pools ?? [])
        .map(pool => `${pool.kind}:${pool.totalBytes}`)
        .join('|')
    return `gpu:${gpuDefinitions};memory:${totalBytes}|${poolDefinitions}`
}

function toMetrics(node: ModularNode, timestamp: number): NodeItemMetrics {
    // A percentage needs both figures: no published usage or no ceiling means
    // no percentage, and the store keeps the series empty rather than
    // recording a 0 nothing measured.
    const memoryUsage =
        node.memory && node.memory.totalBytes > 0 && node.memory.usedBytes !== undefined
            ? (node.memory.usedBytes / node.memory.totalBytes) * 100
            : undefined
    const current = {
        timestamp,
        cpuUtilization: node.cpu?.utilizationPercent ?? 0,
        memoryUsage,
        gpuUtilization: node.gpus.map((gpu, index) => ({
            id: `${node.id}:gpu:${index}`,
            value: gpu.utilizationPercent
        })),
        gpuVramUsage: node.gpus.map((gpu, index) => {
            // A percent of an unmeasured numerator is the same fabrication as
            // a 0-byte sample in a different unit: absent usage travels as
            // absent. With a usage figure and no ceiling there is no
            // denominator, so that path keeps the ceiling gate's 0.
            if (gpu.vramUsedBytes === undefined) {
                return { id: `${node.id}:gpu:${index}`, value: undefined }
            }
            return {
                id: `${node.id}:gpu:${index}`,
                value: gpu.vramBytes > 0 ? (gpu.vramUsedBytes / gpu.vramBytes) * 100 : 0
            }
        }),
        gpuVramUsedBytes: node.gpus.map((gpu, index) => ({
            id: `${node.id}:gpu:${index}`,
            value: gpu.vramUsedBytes
        })),
        // Absence of a *ceiling* is what suppresses the meter. The byte figure
        // travels as absence too: a node that published no usage figure leaves
        // the sample undefined instead of a 0 it never measured. Never invent
        // a total.
        memoryUsedBytes: node.memory?.usedBytes,
        // The host pool's published headroom, sourced from the host pool alone
        // (the same 'host' label the meter surfaces look up). A pool with no
        // figure keeps it absent — never a 0, and never "all of it free"
        // inferred from the published ceiling. No PAIR surface prints it: the
        // memory rows show each pool's used and ceiling and no capacity
        // sentence, since a free figure beside a row measured against the
        // GPU's bound reads as a sum (docs/known-issues.mdx). It is mirrored
        // because the store mirrors what the node publishes, not what is
        // drawn.
        memoryAvailableBytes: node.memory?.pools.find(pool => pool.id === 'host')?.availableBytes,
        signature: metricsSignature(node)
    }
    return { id: node.id, current, historical: [current] }
}

function toEngineStatus(
    node: ModularNode,
    engine: ProxyEngine,
    proxyPort: number | null
): EngineStatusData {
    const presence = node.engines[engine]
    const status: EngineStatusData = {
        engineType: engine,
        nodeId: node.id,
        processStatus: presence.up ? 'running' : 'stopped',
        // Discovery advertises the promoted proxy port, never the engine's own
        // (now loopback-private) port, so the engine port is unknown from a
        // proxy `node/*` event; it is filled only from engine-manager facts.
        enginePort: null,
        // Prefer an authoritative proxy port from the caller (the local broker's
        // bound port). Otherwise the port the peer advertised in discovery IS
        // its promoted proxy port for this engine — never a guess.
        proxyPort:
            proxyPort && proxyPort > 0
                ? proxyPort
                : presence.up && presence.port > 0
                  ? presence.port
                  : null
    }
    if (presence.version) {
        status.installedVersion = presence.version
    }
    return status
}

/**
 * Parse a proxy `node/*` payload for a given engine. The `ollama-proxy` and
 * `lmstudio-proxy` both emit the same `Node` shape (id/host/port/addresses/txt);
 * the engine is determined by which relay namespace it arrived on. The presence
 * is stamped onto that engine only; the other engine stays empty.
 */
function parseProxyNode(params: JsonValue | undefined, engine: ProxyEngine): ModularNode | null {
    const obj = objectValue(params)
    if (!obj) return null
    // The proxy supplies the operational node key: a host UUID or a separate
    // configured manual target key. Use it directly, without parsing TXT claims.
    const id = stringValue(obj.id)
    if (!id) return null
    const engines = emptyEngines()
    engines[engine] = {
        up: true,
        // Under secure inference this is the peer's promoted inference proxy
        // port, not the engine's own (loopback-private) port.
        port: numberValue(obj.port),
        // The proxy `Node` carries no version field; engine version comes from
        // nvpair-engine-manager, not discovery.
        version: null
    }
    return {
        id,
        sources: [proxySourceForEngine(engine)],
        // `Node.Host` is the hostname; empty for the self-bridge manual node,
        // in which case the broker discovery entry supplies the display name on
        // merge (see mergeNode). Never fall back to the UUID id here.
        name: stringValue(obj.name) || stringValue(obj.host),
        host: stringValue(obj.host),
        // The proxy `node/*` feed carries no trust/cluster flags; keep whatever
        // the broker last reported (see mergeNode).
        trusted: false,
        clustered: false,
        // The proxy `node/*` payload no longer carries a model list (models-http
        // moved it off the mDNS TXT to the broker's `AvailableNode.models`); a
        // proxy-sourced node contributes engine presence only, never models.
        models: [],
        modelsByEngine: {},
        // A proxy `node/*` event carries no loaded-model state either; the
        // broker-enriched value is preserved across the proxy merge (see mergeNode).
        loadedByEngine: {},
        downloadedByEngine: {},
        nodeInfoPort: 0,
        nodeInfoUp: false,
        // A proxy `node/*` event carries no broker ranking; its `Addresses` are
        // this feed's own contribution and are kept behind the broker's list.
        brokerAddresses: [],
        proxyAddresses: stringArrayValue(obj.addresses),
        // The proxy stamps the node's canonical LAN address (netpick.Primary over
        // its TXT + addresses) on the `ip` field of every node/* payload,
        // so a proxy-only node carries a real reachable address instead
        // of forcing PAIR UI to re-rank the raw address list itself.
        reachableAddress: stringValue(obj.ip),
        gpus: [],
        cpu: null,
        memory: null,
        engines,
        lastSeen: Date.now()
    }
}

function identityVerificationValue(
    value: JsonValue | undefined
): NodeIdentityVerification | undefined {
    return value === 'local' || value === 'pinned' || value === 'unverified' ? value : undefined
}

function nodeHardwareValue(
    value: JsonValue | undefined,
    hostUuid: string,
    verification: NodeIdentityVerification | undefined
): NodeHardware | null {
    const info = objectValue(value)
    if (!info) return null
    // Unverified previews belong to the discovery record, regardless of the
    // responder's claimed UUID. Hardware never changes identity or trust.
    if (verification !== 'unverified' && stringValue(info.hostUuid) !== hostUuid) return null
    const observedAt = numberValue(info.observedAt)
    return {
        gpus: gpuArrayValue(info.GPUs),
        cpu: cpuValue(info.cpu),
        memory: memoryValue(info.memory),
        inferenceHardwareIds: optionalStringArrayValue(info.inference_hardware_ids),
        telemetryTimestamp: observedAt > 0 ? observedAt : undefined
    }
}

function parseBrokerNode(params: JsonValue | undefined): ModularNode | null {
    const obj = objectValue(params)
    if (!obj) return null
    // Verified hosts use their operational UUID. An unverified claim keeps its
    // independent discovery record key, even when it claims that same UUID.
    const hostUuid = stringValue(obj.hostUuid)
    if (!hostUuid) return null
    // `AvailableNode.id`/`.name` are the mDNS instance hostname (display only).
    const hostname = stringValue(obj.name) || stringValue(obj.id)
    const ipAddress = stringValue(obj.ipAddress) || stringValue(obj.ip_address)
    const port = numberValue(obj.port)
    // `AvailableNode.ipAddresses` is the node's own ranked candidate list, omitted
    // when it published a single address (where it would only repeat ipAddress).
    const ipAddresses = stringArrayValue(obj.ipAddresses)
    const brokerAddresses = ipAddresses.length > 0 ? ipAddresses : ipAddress ? [ipAddress] : []
    const discoveryRecordId = stringValue(obj.discoveryRecordId)
    const identityVerification = identityVerificationValue(obj.identityVerification)
    const hardware = nodeHardwareValue(obj.info, hostUuid, identityVerification)
    return {
        id: identityVerification === 'unverified' ? discoveryRecordId : hostUuid,
        ...(discoveryRecordId ? { discoveryRecordId } : {}),
        ...(identityVerification ? { identityVerification } : {}),
        sources: ['broker'],
        name: hostname,
        host: ipAddress,
        // Broker discovery is authoritative for trust/cluster membership state.
        trusted: identityVerification !== 'unverified' && booleanValue(obj.trusted),
        clustered: booleanValue(obj.clustered),
        nodeInfoPort: port,
        nodeInfoUp: Boolean(ipAddress) && port > 0,
        brokerAddresses,
        proxyAddresses: [],
        // Broker `AvailableNode.ipAddress` is the head of the node's own ranked
        // candidate list — one canonical address shared across broker /
        // cluster-manager / errors / workload-manager. The backend owns ranking and
        // failover across the rest of the list; PAIR never re-ranks.
        reachableAddress: ipAddress,
        gpus: hardware?.gpus ?? [],
        cpu: hardware?.cpu ?? null,
        memory: hardware?.memory ?? null,
        inferenceHardwareIds: hardware?.inferenceHardwareIds,
        telemetryTimestamp: hardware?.telemetryTimestamp,
        // Broker `AvailableNode.models`: the node's model list, enriched by its
        // daemon from the peer's engine-manager `/v1/models` (models-http). This
        // is the remote-node model source now that the proxy `models=` TXT is
        // retired. `omitempty` on the wire — absent when the node runs no engines.
        models: stringArrayValue(obj.models),
        // Broker `AvailableNode.modelsByEngine`: the same list attributed per
        // engine. `omitempty` on the wire — an empty object (no engines, or a
        // peer that predates per-engine attribution) drives the
        // {@link modelsForEngine} fallback to the flat union.
        modelsByEngine: parseModelsByEngine(obj.modelsByEngine),
        // Broker `AvailableNode.loadedByEngine`: the per-engine set of models
        // loaded in memory, enriched from the peer's engine-manager
        // `/v1/models`. `omitempty` on the wire — absent for a peer that reports
        // no loaded state, which stamps every model `idle`.
        loadedByEngine: parseModelsByEngine(obj.loadedByEngine),
        // Broker `AvailableNode.downloadedByEngine`: what a vLLM peer has
        // downloaded, reported even while it is stopped. `omitempty` on the wire.
        downloadedByEngine: parseModelsByEngine(obj.downloadedByEngine),
        engines: emptyEngines(),
        lastSeen: normalizeLastSeen(numberValue(obj.lastSeen) || numberValue(obj.last_seen))
    }
}

function brokerNodesValue(value: JsonValue | undefined): ModularNode[] {
    const obj = objectValue(value)
    const entries = Array.isArray(value) ? value : Array.isArray(obj?.nodes) ? obj.nodes : []
    const nodes = new Map<string, ModularNode>()
    for (const entry of entries) {
        const node = parseBrokerNode(entry)
        if (node) nodes.set(node.id, node)
    }
    return Array.from(nodes.values())
}

function samePresence(left: EnginePresence, right: EnginePresence): boolean {
    return left.up === right.up && left.port === right.port && left.version === right.version
}

function sameEngines(
    left: Record<ProxyEngine, EnginePresence>,
    right: Record<ProxyEngine, EnginePresence>
): boolean {
    for (const engine of PROXY_ENGINES) {
        if (!samePresence(left[engine], right[engine])) return false
    }
    return true
}

function sameNode(left: ModularNode, right: ModularNode): boolean {
    return (
        left.id === right.id &&
        left.discoveryRecordId === right.discoveryRecordId &&
        left.identityVerification === right.identityVerification &&
        sameStringList(left.sources, right.sources) &&
        left.name === right.name &&
        left.host === right.host &&
        left.trusted === right.trusted &&
        left.clustered === right.clustered &&
        left.reachableAddress === right.reachableAddress &&
        left.nodeInfoPort === right.nodeInfoPort &&
        left.nodeInfoUp === right.nodeInfoUp &&
        // Order matters for the broker's list and only for it: that order is the
        // node's own ranking of where to reach it.
        sameStringList(left.brokerAddresses, right.brokerAddresses) &&
        sameStringSet(left.proxyAddresses, right.proxyAddresses) &&
        sameHardwareInventory(left, right) &&
        sameStringList(left.models, right.models) &&
        sameModelsByEngine(left.modelsByEngine, right.modelsByEngine) &&
        // A residency-only change (a model loaded/evicted with the installed set
        // unchanged) must still count as a node change so the loaded dot updates.
        sameModelsByEngine(left.loadedByEngine, right.loadedByEngine) &&
        sameModelsByEngine(left.downloadedByEngine, right.downloadedByEngine) &&
        sameEngines(left.engines, right.engines)
    )
}

/**
 * Compare two per-engine model maps. The attribution can change while the flat
 * union stays identical (e.g. a model that multiple engines now serve moved between
 * the per-engine buckets), so this must be checked independently of
 * {@link sameStringList} on `models` or a card would miss the re-attribution.
 */
function sameModelsByEngine(
    left: Record<string, string[]>,
    right: Record<string, string[]>
): boolean {
    const leftKeys = Object.keys(left)
    if (leftKeys.length !== Object.keys(right).length) return false
    for (const key of leftKeys) {
        if (!(key in right) || !sameStringList(left[key], right[key])) return false
    }
    return true
}

class ModularBridgeState {
    private nodes = new Map<string, ModularNode>()
    private metricTimestamps = new Map<string, number>()
    private brokerNodeIds = new Set<string>()
    private withdrawnPeerIds = new Set<string>()
    private errors: ServiceError[] = []
    private workloads = new Map<string, Workload>()
    private logs: LogEntry[] = []
    // Per-engine bound proxy port reported by the broker. 0 = not reported yet;
    // we never fabricate a default — an unknown port surfaces as null, not a
    // guess. Keys map to relay sources through proxy-engines.ts.
    private proxyPorts: Record<ProxyEngine, number> = {
        ollama: 0,
        'lm-studio': 0,
        'llama-cpp': 0,
        vllm: 0
    }
    private selfId: string | null = null
    private engineUpdates = new Map<string, EngineUpdateAvailable>()
    private clusterPeerIds: ReadonlySet<string> = new Set()
    /**
     * Authoritative local-engine facts from `nvpair-engine-manager`, keyed by
     * engine type. Stored independent of `selfId` because engine-manager
     * reports before the self node is discovered, then resolved against
     * `selfId` at emit time.
     */
    private engineManagerFacts = new Map<EngineType, EngineManagerFacts>()
    /**
     * The engines `nvpair-engine-manager` lists for this host. It leaves out an
     * engine the host cannot run, such as vLLM on Windows, which is then
     * reported as `unsupported`. Null until the first full listing.
     */
    private localEngineList: ReadonlySet<EngineType> | null = null
    /**
     * Local model lists pulled from `nvpair-engine-manager`'s `list_models` action by
     * the supervisor. Cached so `engines:get-initial` can include them and survive
     * a UI refresh, just like the engine-manager lifecycle facts above. Stored for
     * every engine including the discovery engine (Ollama): for non-discovery
     * engines (LM Studio, …) it is the only model source; for Ollama it is the
     * complete authoritative list that {@link discoveryModelsForNode} prefers over
     * the (possibly TXT-truncated) mDNS-advertised list.
     */
    private localManagerModels = new Map<EngineType, ModelItem[]>()
    /** Supervisor-registered hook to re-pull the local discovery engine's
     *  authoritative `list_models` when discovery reports its model set changed. */
    private onLocalDiscoveryModelsChanged: ((engine: ProxyEngine) => void) | null = null
    /**
     * Optimistic transitional process status for a local engine while a
     * user-initiated lifecycle op is in flight. `nvpair-engine-manager` never emits
     * `starting`/`stopping`/`installing`/`uninstalling` — it only streams
     * `engine:install-progress` (install only) and one terminal
     * `engine:state-changed`. The UI renders its spinner/progress line solely for
     * these transitional statuses, so without synthesizing them here the UI sits
     * idle for the entire op. Held until the backend resolves the op (state
     * change, terminal progress, or matching error), with a safety timer.
     */
    private pendingEngineOps = new Map<EngineType, EngineProcessStatus>()
    private pendingOpTimers = new Map<EngineType, ReturnType<typeof setTimeout>>()
    /**
     * Optimistic transitional status for a remote peer while a user-initiated
     * `engine:remote-*` op is in flight on this node (the client). Keyed by
     * `${nodeId}:${engineType}`; cleared when discovery reports the resolved
     * run state or on idle timeout.
     */
    private pendingRemoteEngineOps = new Map<string, EngineProcessStatus>()
    private pendingRemoteOpTimers = new Map<string, ReturnType<typeof setTimeout>>()
    /**
     * In-flight model pulls keyed by {@link engineProgressKey}. The pull is
     * dispatched fire-and-forget, so we synthesize a `pulling` progress entry on
     * dispatch (so {@link IncomingSyncPullRow} renders immediately) and clear it
     * when the supervisor's awaited completion resolves. While the pull runs the
     * backend streams live `engine:pull-progress` frames that advance
     * this entry's percent in place. Held here too so `engines:get-initial` can
     * replay it after a UI refresh mid-download.
     */
    private activePulls = new Map<string, EngineProgress>()
    /**
     * Pulls shown as "Canceling", keyed like {@link activePulls}, each with the
     * status it had before, which a rejected cancel restores. The frame a
     * download ends on clears its entry: it says how the download ended,
     * however the cancel goes, so it is shown as is and left in place.
     */
    private cancelingPulls = new Map<string, string>()
    /**
     * The attempt number of each pull in {@link activePulls}, under the same
     * key, given when its row is created. The wire names a download by engine
     * and model alone, so this is what tells a retry from the attempt before
     * it; see {@link modelPullAttempt}.
     */
    private pullAttempts = new Map<string, number>()
    private lastPullAttempt = 0
    /**
     * Authoritative remote-engine facts keyed by {@link remoteOpKey}
     * (`${nodeId}:${engineType}`). Populated by the supervisor from each
     * clustered peer's `engine:remote-get-installed` (mTLS `ec` surface) — the
     * only source of a remote engine's real installed/running/port. When present
     * these override the best-effort mDNS presence in
     * {@link resolveRemoteEngineStatus}; when absent (an unclustered peer, or one
     * not polled yet) only an active advertisement is inferred from. Kept across a
     * failed poll — see `refreshRemoteEngineStatus`. Dropped when the node is
     * evicted.
     */
    private remoteEngineFacts = new Map<string, EngineManagerFacts>()
    /** The engines each peer's engine manager lists, as {@link localEngineList} is for this host. */
    private remoteEngineLists = new Map<string, ReadonlySet<EngineType>>()
    /**
     * The authoritative set of live inbound invites awaiting the local user's PIN
     * entry, keyed by `inviteId`. The cluster-manager pushes `cluster:invite-received`
     * exactly once per invite (always `pending`) and has no list-pending RPC, so
     * main accumulates them here and prunes them as they resolve — via membership
     * (`nodes:changed`), the local accept/decline result, the receiver-side
     * `cluster:invite-canceled` / `cluster:invite-expired` pushes, or the per-invite
     * `cluster:invite-status` sweep (the backstop for a missed push). The backend
     * owns inbound-invite expiry, so there is no client-side TTL.
     * Every mutation re-emits the full `cluster:pending-invites-changed` snapshot.
     */
    private pendingInvites = new Map<string, Invite>()

    getNodesInitial(): WsInvokeResponse<'nodes:get-initial'> {
        const nodes: Record<string, NodeItem> = {}
        for (const node of Array.from(this.nodes.values())) {
            nodes[node.id] = toNodeItem(node, this.selfId)
        }
        return {
            nodes,
            fetchedNodes: true
        }
    }

    getSelfId(): string | null {
        return this.selfId
    }

    /** The authoritative live inbound invites awaiting a PIN, oldest first. */
    getPendingInvites(): Invite[] {
        return Array.from(this.pendingInvites.values()).sort((a, b) => a.createdAt - b.createdAt)
    }

    /**
     * Record a freshly-arrived inbound invite (from `cluster:invite-received`).
     * Only `pending` invites are actionable; a non-pending arrival prunes any
     * stored copy instead. Re-emits the snapshot when the set changes.
     */
    addPendingInvite(invite: Invite): void {
        if (invite.state !== 'pending' || !invite.inviteId) {
            this.prunePendingInvite(invite.inviteId)
            return
        }
        this.pendingInvites.set(invite.inviteId, invite)
        this.emitPendingInvites()
    }

    /** Apply a response or polled status to a previously announced invitation. */
    reconcilePendingInvite(invite: Invite): void {
        if (invite.state !== 'pending') {
            this.prunePendingInvite(invite.inviteId)
            return
        }
        const current = this.pendingInvites.get(invite.inviteId)
        // A delayed status read must not reopen an invite or restore an attempt.
        if (
            current &&
            invite.attemptsRemaining !== undefined &&
            (current.attemptsRemaining === undefined ||
                invite.attemptsRemaining < current.attemptsRemaining)
        ) {
            this.addPendingInvite(invite)
        }
    }

    /** Drop a single invite by id (resolved, evicted, or expired). */
    prunePendingInvite(inviteId: string): void {
        if (this.pendingInvites.delete(inviteId)) this.emitPendingInvites()
    }

    /**
     * Drop any pending invite whose inviter is now a confirmed `member` — the
     * pairing completed (`nodes:changed`), so the PIN prompt is obsolete.
     */
    reconcilePendingInvitesWithMembers(members: ClusterNode[]): void {
        if (this.pendingInvites.size === 0) return
        const memberUuids = new Set(members.filter(m => m.state === 'member').map(m => m.nodeUuid))
        let changed = false
        for (const invite of Array.from(this.pendingInvites.values())) {
            if (memberUuids.has(invite.fromNodeUuid)) {
                this.pendingInvites.delete(invite.inviteId)
                changed = true
            }
        }
        if (changed) this.emitPendingInvites()
    }

    private emitPendingInvites(): void {
        emitBridgePush('cluster:pending-invites-changed', this.getPendingInvites())
    }

    /**
     * Fix the local node id to the cluster-manager's stable node UUID
     * (`cluster:get-node-id` → `nodeUuid`). This is the sole self-identity
     * source: the local discovery and proxy rows use this UUID. Unverified
     * discoveries keep separate record IDs and cannot establish self identity.
     * A no-op when unchanged; a change triggers a renderer refresh so per-node
     * views re-resolve self.
     */
    setSelfId(nodeUuid: string): void {
        const trimmed = nodeUuid.trim()
        if (!trimmed || this.selfId === trimmed) return
        this.clearEngineUpdates()
        this.selfId = trimmed
        emitBridgePush('state:request-refresh', undefined)
        for (const [engineType, facts] of this.engineManagerFacts) {
            this.applyEngineUpdate(trimmed, engineType, facts)
        }
    }

    getClusterPeerIds(): ReadonlySet<string> {
        return this.clusterPeerIds
    }

    setClusterPeerIds(peers: ReadonlySet<string>): void {
        const previous = this.clusterPeerIds
        this.clusterPeerIds = peers
        for (const peer of previous) {
            if (!peers.has(peer)) this.dropRemoteEngineFacts(peer)
        }
        for (const peer of peers) {
            if (!previous.has(peer)) this.dropRemoteEngineFacts(peer)
        }
    }

    canCheckEngineUpdate(nodeId: string, engine: EngineType): boolean {
        if (!this.selfId) return false
        if (nodeId === this.selfId) return this.localEngineList?.has(engine) ?? false
        return (
            this.clusterPeerIds.has(nodeId) &&
            this.remoteEngineFacts.get(this.remoteOpKey(nodeId, engine))?.installed === true
        )
    }

    clearEngineUpdates(): void {
        for (const update of this.engineUpdates.values()) {
            this.clearEngineUpdate(update.nodeId, update.engineType)
        }
    }

    private clearEngineUpdate(nodeId: string | null, engineType: EngineType): void {
        if (!nodeId || !this.engineUpdates.delete(this.remoteOpKey(nodeId, engineType))) return
        emitBridgePush('engines:state-changed', {
            nodeId,
            engineType,
            updateAvailable: null
        })
    }

    /** Mirror the offer an engine manager reports in its `EngineStatus`. */
    private applyEngineUpdate(
        nodeId: string,
        engineType: EngineType,
        { update: value, noticeDismissed }: EngineManagerFacts
    ): void {
        if (value === undefined || value === null) {
            this.clearEngineUpdate(nodeId, engineType)
            return
        }
        // A status that was in flight when its peer left the cluster must not
        // bring the peer's offer back.
        if (nodeId !== this.selfId && !this.clusterPeerIds.has(nodeId)) return
        const info = objectValue(value)
        if (!info) return
        const currentVersion = stringValue(info.currentVersion)
        const latestVersion = stringValue(info.latestVersion)
        const releaseUrl = updateLink(info.releaseUrl)
        const downloadUrl = updateLink(info.downloadUrl)
        const installType = info.installType
        if (!currentVersion || !latestVersion || !releaseUrl) return
        if (info.downloadUrl !== undefined && !downloadUrl) return
        const release = {
            nodeId,
            engineType,
            currentVersion,
            latestVersion,
            releaseUrl,
            ...(noticeDismissed !== undefined && { noticeDismissed })
        }
        let update: EngineUpdateAvailable
        if (installType === 'external' && downloadUrl) {
            update = { ...release, installType, downloadUrl }
        } else if (installType === 'managed') {
            update = { ...release, installType, ...(downloadUrl && { downloadUrl }) }
        } else return
        const key = this.remoteOpKey(nodeId, engineType)
        const previous = this.engineUpdates.get(key)
        if (
            previous?.currentVersion === currentVersion &&
            previous.latestVersion === latestVersion &&
            previous.releaseUrl === releaseUrl &&
            previous.downloadUrl === downloadUrl &&
            previous.noticeDismissed === noticeDismissed &&
            previous.installType === installType
        )
            return
        this.engineUpdates.set(key, update)
        emitBridgePush('engines:state-changed', {
            nodeId,
            engineType,
            updateAvailable: update
        })
    }

    /** Bound proxy port for an engine reported by the broker, or null if unknown. */
    getProxyPort(engine: ProxyEngine): number | null {
        const port = this.proxyPorts[engine]
        return port > 0 ? port : null
    }

    getEngineInitialState(): EngineInitialState {
        const statuses: EngineStatusData[] = []
        const models: EngineModels[] = []

        // Local engines (self): every engine `nvpair-engine-manager` reports,
        // proxy-fronted or not. engine-manager is authoritative for the local
        // node's install/run state; proxy-engine models prefer its cached
        // `list_models` and fall back to discovery. Emitted here (not in the
        // per-node loop) so they survive a UI refresh even before the self node
        // is discovered.
        const selfId = this.selfId
        for (const engineType of Array.from(this.engineManagerFacts.keys())) {
            const selfNode = selfId ? this.nodes.get(selfId) : undefined
            const status = this.resolveLocalEngineStatus(engineType, selfNode)
            if (status) statuses.push(status)
            if (!selfId) continue
            if (isProxyEngine(engineType)) {
                models.push(this.discoveryModelsForNode(selfNode, engineType, selfId))
            } else {
                const cached = this.localManagerModels.get(engineType)
                if (cached) {
                    const loaded = loadedNamesForEngine(selfNode, engineType)
                    models.push({
                        engineType,
                        nodeId: selfId,
                        models: cached.map(item => ({
                            ...item,
                            status: loaded.has(item.name) ? 'loaded' : 'idle'
                        })),
                        inventoryKnown: true
                    })
                }
            }
        }

        if (selfId && this.localEngineList) {
            for (const engineType of EngineTypes) {
                if (!this.localEngineList.has(engineType)) {
                    statuses.push(unsupportedEngineStatus(selfId, engineType))
                }
            }
        }

        // Remote nodes: per proxy-engine status + models from discovery. Status
        // prefers the authoritative `engine:remote-get-installed` facts (mTLS)
        // over the inferred presence, and is omitted entirely when neither is
        // known — see {@link resolveRemoteEngineStatus}.
        for (const node of Array.from(this.nodes.values())) {
            if (node.id === selfId) continue
            for (const engine of PROXY_ENGINES) {
                const status = this.resolveRemoteEngineStatus(node.id, engine)
                if (status) statuses.push(status)
                models.push(this.toEngineModels(node, engine))
            }
        }

        return {
            statuses,
            models,
            activeProgress: Array.from(this.activePulls.values()),
            updateAvailable: Array.from(this.engineUpdates.values())
        }
    }

    getAvailableNodes(): WsInvokeResponse<'discovery:get-nodes'> {
        return Array.from(this.nodes.values()).map(node => {
            const addresses = nodeAddresses(node)
            return {
                id: node.id,
                ...(node.discoveryRecordId ? { discoveryRecordId: node.discoveryRecordId } : {}),
                ...(node.identityVerification
                    ? { identityVerification: node.identityVerification }
                    : {}),
                // Display label: hostname, else reachable address; never the raw UUID.
                name: node.name || primaryNodeAddress(node) || node.id,
                ipAddress: primaryNodeAddress(node),
                // Only for a genuinely multi-homed node: a one-entry list would just
                // repeat ipAddress.
                ...(addresses.length > 1 ? { ipAddresses: addresses } : {}),
                port: node.nodeInfoPort > 0 ? node.nodeInfoPort : primaryServicePort(node),
                lastSeen: node.lastSeen,
                // Invite eligibility: a node already in a cluster cannot be invited
                // into another; `trusted` marks an already-pinned peer.
                trusted: node.trusted,
                clustered: node.clustered
            }
        })
    }

    private applyNodeHardware(nodeId: string, response: JsonValue): void {
        const node = this.nodes.get(nodeId)
        if (!node) return

        const hardware = nodeHardwareValue(response, nodeId, node.identityVerification)
        if (!hardware) return
        this.upsertNode({ ...node, ...hardware })
    }

    getErrors(): ServiceError[] {
        return [...this.errors]
    }

    /**
     * Authoritative replace from `nvpair-errors` `errors:update`.
     *
     * Errors are pushed to whichever windows are open and are replayed from
     * `errors:get-initial` when Overview is opened later. They never raise or
     * focus a window: an error the user did not ask about must not interrupt
     * what they are doing.
     */
    replaceErrors(errors: ServiceError[]): void {
        this.errors = [...errors]
        emitBridgePush('errors:update', [...this.errors])
    }

    /** Local fallback upsert used only when `nvpair-errors` is not running. */
    upsertError(error: ServiceError): void {
        this.errors = [
            error,
            ...this.errors.filter(
                existing => existing.nodeId !== error.nodeId || existing.id !== error.id
            )
        ].slice(0, 200)
        emitBridgePush('errors:update', [...this.errors])
    }

    clearError(id: string): void {
        this.errors = this.errors.filter(
            error => error.id !== id || (error.nodeId && error.nodeId !== this.selfId)
        )
        emitBridgePush('errors:update', [...this.errors])
    }

    getWorkloads(): WsInvokeResponse<'workloads:get-initial'> {
        const workloads: Record<string, Workload> = {}
        for (const [key, workload] of this.workloads) {
            workloads[key] = workload
        }
        return workloads
    }

    /**
     * Seed the catalog from a broker `workloads:get-initial` baseline and return
     * the full current map. Adds each entry (keyed by `(originatedFrom, id)`)
     * only when the key is absent, rather than clearing or overwriting: a live
     * `workloads:upsert` that already landed at that key (the realtime stream is
     * at least as fresh as this durable snapshot) is preserved, and the baseline
     * only fills in jobs the stream has not delivered yet. No push is emitted —
     * the caller (renderer / CLI) receives the seeded snapshot as the invoke
     * response and observes subsequent changes on the push stream.
     */
    seedWorkloads(workloads: Workload[]): WsInvokeResponse<'workloads:get-initial'> {
        for (const workload of workloads) {
            const key = workloadKey(workload.originatedFrom, workload.id)
            if (!this.workloads.has(key)) this.workloads.set(key, workload)
        }
        return this.getWorkloads()
    }

    /** Relay a broker `workloads:upsert` (`{ workloadInfo }`) into the catalog + UI. */
    upsertWorkloadFromInfo(params: JsonValue | undefined): void {
        const obj = objectValue(params)
        const workload = parseWorkload(obj?.workloadInfo)
        if (!workload) return
        this.workloads.set(workloadKey(workload.originatedFrom, workload.id), workload)
        emitBridgePush('workloads:upsert', workload)
    }

    /** Relay a broker `workloads:remove` (`{ workloadId, originatedFrom? }`) into the catalog + UI. */
    removeWorkloadFromParams(params: JsonValue | undefined): void {
        const obj = objectValue(params)
        const workloadId = stringValue(obj?.workloadId)
        if (!workloadId) return
        const originatedFrom = nullableStringValue(obj?.originatedFrom)
        this.workloads.delete(workloadKey(originatedFrom, workloadId))
        emitBridgePush('workloads:remove', { workloadId, originatedFrom })
    }

    /** Push a `workloads:remove` for an entry and drop it from the catalog. */
    private evictWorkload(key: string, workload: Workload): void {
        this.workloads.delete(key)
        emitBridgePush('workloads:remove', {
            workloadId: workload.id,
            originatedFrom: workload.originatedFrom
        })
    }

    /**
     * Drop every workload that touched a remote peer (originated on or scheduled
     * on a node other than this one). Called when the local node leaves a cluster
     * (clusterId cleared): the peers are gone, so their jobs must not linger in the
     * catalog or be re-served by `workloads:get-initial` on the next refresh.
     * Purely-local jobs (origin + schedule self/unset) are kept.
     */
    dropRemoteWorkloads(): void {
        const selfId = this.selfId
        const isRemoteNode = (nodeId: string | null | undefined): boolean =>
            nodeId !== null && nodeId !== undefined && nodeId !== selfId
        for (const [key, workload] of Array.from(this.workloads)) {
            if (!isRemoteNode(workload.originatedFrom) && !isRemoteNode(workload.scheduledOn)) {
                continue
            }
            this.evictWorkload(key, workload)
        }
    }

    /**
     * Empty the entire workload catalog. Called on backend restart to drop
     * anything that ended (or whose tracking proxy died) during the restart,
     * which would otherwise linger forever in this map. Emits a `workloads:remove`
     * per entry so both the renderer and CLI `workloads watch` clear immediately;
     * the supervisor then re-seeds from the broker's durable `workloads:get-initial`
     * baseline and the live `workloads:upsert` stream repopulates from there.
     */
    clearWorkloads(): void {
        for (const [key, workload] of Array.from(this.workloads)) {
            this.evictWorkload(key, workload)
        }
    }

    /**
     * Record a full `engine:get-installed` listing: each engine's status, and
     * which engines the host can run at all. One left out is `unsupported`.
     */
    applyEngineManagerList(result: JsonValue | undefined): void {
        const list = objectValue(result)?.engines
        if (!Array.isArray(list)) return
        const listed = new Set<EngineType>()
        for (const entry of list) {
            const engineType = engineTypeFromManagerName(stringValue(objectValue(entry)?.engine))
            if (engineType) listed.add(engineType)
        }
        // An empty listing says nothing about what the host can run.
        if (listed.size === 0) return
        this.localEngineList = listed
        for (const entry of list) this.applyEngineManagerStatus(entry)
        for (const engineType of EngineTypes) {
            if (!listed.has(engineType)) {
                this.engineManagerFacts.delete(engineType)
                this.clearEngineUpdate(this.selfId, engineType)
                this.emitLocalEngineStatus(engineType)
            }
        }
    }

    /**
     * Record a `nvpair-engine-manager` `engine:state-changed` (or hydrated
     * `engine:get-installed` entry). Facts are kept regardless of whether the
     * self node is known yet; `setSelfId` triggers a refresh once it resolves.
     */
    applyEngineManagerStatus(params: JsonValue | undefined): void {
        const obj = objectValue(params)
        if (!obj) return
        const engineType = engineTypeFromManagerName(stringValue(obj.engine))
        if (!engineType) return

        const facts = engineManagerFacts(obj)
        this.engineManagerFacts.set(engineType, facts)
        // A fresh authoritative state is the resolution of whatever op was in
        // flight (start/stop done, install `done`+installed, uninstall removed).
        // Drop the optimistic status without re-emitting here — the emit below
        // already carries the resolved, fact-derived status.
        this.discardPendingOp(engineType)
        this.emitLocalEngineStatus(engineType)
        if (this.selfId) this.applyEngineUpdate(this.selfId, engineType, facts)
    }

    /**
     * Begin an optimistic transitional status for a local-engine lifecycle op so
     * the UI shows a spinner / progress line immediately. The backend never emits
     * these intermediate states; it resolves the op later via
     * `engine:state-changed`, a terminal `engine:install-progress` stage, or a
     * matching `errors:report`, each of which clears the optimistic status.
     */
    beginLocalEngineOp(engineType: EngineType, status: EngineProcessStatus): void {
        if (!this.selfId) return
        this.pendingEngineOps.set(engineType, status)
        this.armPendingOpTimer(engineType, status)
        this.emitLocalEngineStatus(engineType)
    }

    /**
     * Clear a pending op when its lifecycle operation fails with an
     * `errors:report` that carries no `engine:state-changed` (LM Studio
     * start-command failure, uninstall failure, install failure). Called by the
     * supervisor's error demux. `operation` is the engine-manager error's
     * `operation` field (`start` | `install` | `uninstall` | `update`).
     */
    failLocalEngineOp(engineManagerEngine: string, operation: string): void {
        if (
            operation !== 'start' &&
            operation !== 'install' &&
            operation !== 'uninstall' &&
            operation !== 'update'
        )
            return
        const engineType =
            engineTypeFromManagerName(engineManagerEngine) ??
            (isEngineType(engineManagerEngine) ? engineManagerEngine : null)
        if (!engineType) return
        this.clearLocalEngineOp(engineType)
    }

    /**
     * Clear an optimistic op when a fire-and-forget lifecycle send never reaches
     * the backend (process down / write rejected), so no resolving
     * `engine:state-changed` or `errors:report` will ever arrive. Unlike
     * {@link failLocalEngineOp} this is keyed directly by `EngineType` and covers
     * every op (including `stopping`), since the caller already knows the engine.
     */
    clearPendingEngineOp(engineType: EngineType): void {
        this.clearLocalEngineOp(engineType)
    }

    private armPendingOpTimer(engineType: EngineType, status: EngineProcessStatus): void {
        const existing = this.pendingOpTimers.get(engineType)
        if (existing) clearTimeout(existing)
        this.pendingOpTimers.set(
            engineType,
            setTimeout(
                () => this.clearLocalEngineOp(engineType),
                pendingEngineOpIdleTimeoutMs(status)
            )
        )
    }

    /** Drop a pending op + its timer without emitting (caller emits). */
    private discardPendingOp(engineType: EngineType): void {
        const timer = this.pendingOpTimers.get(engineType)
        if (timer) {
            clearTimeout(timer)
            this.pendingOpTimers.delete(engineType)
        }
        this.pendingEngineOps.delete(engineType)
    }

    /** Drop a pending op and re-emit the now fact-derived status. */
    private clearLocalEngineOp(engineType: EngineType): void {
        if (!this.pendingEngineOps.has(engineType)) {
            this.discardPendingOp(engineType)
            return
        }
        this.discardPendingOp(engineType)
        this.emitLocalEngineStatus(engineType)
    }

    private remoteOpKey(nodeId: string, engineType: EngineType): string {
        return `${nodeId}:${engineType}`
    }

    /**
     * Whether a remote engine is enabled, including waiting for model selection.
     * Mirrors {@link resolveRemoteEngineStatus}: authoritative facts are used
     * alone when present, and the coarser per-engine mDNS proxy presence
     * (`up`/`down`) is the fallback only for a peer with no facts, so the toggle
     * decision matches the displayed status.
     */
    isRemoteEngineEnabled(nodeId: string, engineType: EngineType): boolean {
        if (!isProxyEngine(engineType)) return false
        const facts = this.remoteEngineFacts.get(this.remoteOpKey(nodeId, engineType))
        if (facts) return facts.running || facts.awaitingModel
        const node = this.nodes.get(nodeId)
        if (!node || node.clustered || node.trusted) return false
        return node.engines[engineType].up
    }

    beginRemoteEngineOp(nodeId: string, engineType: EngineType, status: EngineProcessStatus): void {
        const key = this.remoteOpKey(nodeId, engineType)
        this.pendingRemoteEngineOps.set(key, status)
        this.armPendingRemoteOpTimer(nodeId, engineType, status)
        this.emitRemoteEngineStatus(nodeId, engineType)
    }

    clearPendingRemoteEngineOp(nodeId: string, engineType: EngineType): void {
        this.clearRemoteEngineOp(nodeId, engineType)
    }

    beginRemoteModelPull(nodeId: string, engineType: EngineType, model: string): void {
        const node = this.nodes.get(nodeId)
        const progress: EngineProgress = {
            engineType,
            nodeId,
            nodeName: node?.name ?? nodeId,
            operation: 'pull',
            model,
            status: 'pulling'
        }
        this.trackPull(progress)
    }

    /** Whether an optimistic remote pull entry for this model is still in flight. */
    isRemoteModelPullActive(nodeId: string, engineType: EngineType, model: string): boolean {
        return this.activePulls.has(
            engineProgressKey({ nodeId, engineType, operation: 'pull', model })
        )
    }

    /**
     * Clear the optimistic remote pull entry once the awaited
     * `engine:remote-pull-model` RPC settles. The peer's last
     * `engine:remote-progress` for a pull names how it ended (`success`,
     * `cancelled`, or `error`), but only the reply carries the result and the
     * error to report, so this awaited-completion clear is what removes the
     * spinner.
     */
    finishRemoteModelPull(nodeId: string, engineType: EngineType, model: string): void {
        const key = engineProgressKey({ nodeId, engineType, operation: 'pull', model })
        this.cancelingPulls.delete(key)
        this.pullAttempts.delete(key)
        if (!this.activePulls.delete(key)) return
        emitBridgePush('engines:progress-cleared', { key })
    }

    applyRemoteEngineProgress(params: JsonValue | undefined): void {
        const obj = objectValue(params)
        if (!obj) return
        const nodeId = stringValue(obj.node)
        const engineType = engineTypeFromManagerName(stringValue(obj.engine))
        if (!nodeId || !engineType) return

        const op = stringValue(obj.op)
        const operation = op === 'pull' || op === 'pull_model' ? 'pull' : 'install'
        const stage = stringValue(obj.stage) || 'working'
        // The peer stamps the model on every pull frame it relays
        // (`nvpair-engine-manager/remote.go` `remoteProgressFn`), which is what
        // keys a frame to its optimistic entry. An install carries none, and
        // needs none: its progress is tracked per engine.
        const model = stringValue(obj.model)

        if (stage === 'done' || stage === 'already-installed' || stage === 'failed') {
            const progressKey =
                operation === 'pull' && model
                    ? engineProgressKey({ nodeId, engineType, operation: 'pull', model })
                    : `${nodeId}:${engineType}:${operation}`
            emitBridgePush('engines:progress-cleared', { key: progressKey })
            if (operation === 'pull' && model) {
                this.activePulls.delete(progressKey)
                this.pullAttempts.delete(progressKey)
            }
            if (stage === 'already-installed' || stage === 'failed') {
                this.clearRemoteEngineOp(nodeId, engineType)
            }
            if (stage === 'done' && operation === 'install') {
                this.clearRemoteEngineOp(nodeId, engineType)
            }
            return
        }

        if (
            operation === 'install' &&
            this.pendingRemoteEngineOps.get(this.remoteOpKey(nodeId, engineType)) !== 'installing'
        ) {
            this.pendingRemoteEngineOps.set(this.remoteOpKey(nodeId, engineType), 'installing')
            this.emitRemoteEngineStatus(nodeId, engineType)
        }
        if (operation === 'install') {
            this.armPendingRemoteOpTimer(nodeId, engineType, 'installing')
        }

        const node = this.nodes.get(nodeId)
        const pullKey =
            operation === 'pull' && model
                ? engineProgressKey({ nodeId, engineType, operation: 'pull', model })
                : ''
        const existingPull = pullKey ? this.activePulls.get(pullKey) : undefined
        // Only a download this app is awaiting has a row, and the awaited pull
        // clears it ({@link finishRemoteModelPull}), as on the local path. A
        // frame after that, from a download that outlived the request's
        // timeout or the download's own late last frame, has nothing to
        // update. A row rebuilt from it is one nothing clears, and a retry of
        // that model on that node is ignored while it stands.
        if (operation === 'pull' && !existingPull) return
        const percent =
            operation === 'pull'
                ? mergePullProgressPercent(numberValue(obj.percent), existingPull?.percent)
                : measuredPercent(obj.percent)
        if (isEnginePullOutcome({ operation, status: stage })) this.cancelingPulls.delete(pullKey)
        const progress: EngineProgress = {
            engineType,
            nodeId,
            nodeName: node?.name ?? nodeId,
            operation,
            status: this.cancelingPulls.has(pullKey) ? 'canceling' : stage,
            percent,
            model: model || undefined
        }
        if (operation === 'pull' && model) {
            this.activePulls.set(engineProgressKey(progress), progress)
        }
        emitBridgePush('engines:progress-changed', progress)
    }

    private armPendingRemoteOpTimer(
        nodeId: string,
        engineType: EngineType,
        status: EngineProcessStatus
    ): void {
        const key = this.remoteOpKey(nodeId, engineType)
        const existing = this.pendingRemoteOpTimers.get(key)
        if (existing) clearTimeout(existing)
        this.pendingRemoteOpTimers.set(
            key,
            setTimeout(
                () => this.clearRemoteEngineOp(nodeId, engineType),
                pendingEngineOpIdleTimeoutMs(status)
            )
        )
    }

    private discardPendingRemoteOp(nodeId: string, engineType: EngineType): void {
        const key = this.remoteOpKey(nodeId, engineType)
        const timer = this.pendingRemoteOpTimers.get(key)
        if (timer) {
            clearTimeout(timer)
            this.pendingRemoteOpTimers.delete(key)
        }
        this.pendingRemoteEngineOps.delete(key)
    }

    private clearRemoteEngineOp(nodeId: string, engineType: EngineType): void {
        if (!this.pendingRemoteEngineOps.has(this.remoteOpKey(nodeId, engineType))) {
            this.discardPendingRemoteOp(nodeId, engineType)
            return
        }
        this.discardPendingRemoteOp(nodeId, engineType)
        this.emitRemoteEngineStatus(nodeId, engineType)
    }

    private maybeClearRemotePendingFromDiscovery(
        nodeId: string,
        engine: ProxyEngine,
        node: ModularNode
    ): void {
        const pending = this.pendingRemoteEngineOps.get(this.remoteOpKey(nodeId, engine))
        if (!pending) return
        const up = node.engines[engine].up
        if (pending === 'starting' && up) {
            this.discardPendingRemoteOp(nodeId, engine)
        } else if (pending === 'stopping' && !up) {
            this.discardPendingRemoteOp(nodeId, engine)
        } else if (pending === 'installing' && up) {
            this.discardPendingRemoteOp(nodeId, engine)
        }
    }

    private emitRemoteEngineStatus(nodeId: string, engineType: EngineType): void {
        if (!isProxyEngine(engineType)) return
        if (!this.nodes.has(nodeId)) return
        // Re-emit models alongside status: authoritative facts arriving here can
        // flip which engine is the single active one, which changes model
        // attribution ({@link modelsForEngine}). Without this the list would stay
        // stale until the next node-change event. When install/run state is
        // unknown, push `initializing` so a prior inferred `stopped` is retracted
        // from the renderer store (the compact row hides that placeholder).
        emitBridgePush('engines:state-changed', {
            nodeId,
            engineType,
            status: this.remoteEngineStatusForPush(nodeId, engineType),
            models: this.discoveryModelsForNode(this.nodes.get(nodeId), engineType, nodeId)
        })
    }

    /**
     * Status to publish for a remote peer engine. Returns an `initializing`
     * placeholder when nothing is known so stale inferred state is cleared
     * without asserting installed-but-off.
     */
    private remoteEngineStatusForPush(nodeId: string, engine: ProxyEngine): EngineStatusData {
        const status = this.resolveRemoteEngineStatus(nodeId, engine)
        return status ?? emptyEngineStatus(nodeId, engine)
    }

    /**
     * Build a remote peer's engine status, in precedence order:
     *   1. an in-flight transitional op (`starting`/`installing`/…) — the
     *      optimistic spinner while a user action is pending;
     *   2. authoritative `engine:remote-get-installed` facts (mTLS `ec`) — the
     *      only source of a peer's real installed/not-installed/port;
     *   3. best-effort per-engine mDNS proxy presence — all an
     *      unclustered/unreachable peer can offer.
     * Facts decide install/run state and the engine port. Proxy presence is
     * per-engine (each relay adds/removes its peer as that engine becomes
     * reachable), but it is coarser than facts: it only says `up`/`down`, so it
     * cannot tell `stopped` from `not-installed` and never carries the engine's
     * own port. Facts are the peer engine-manager's own truth, so they win
     * outright for status/engine-port; an advertisement with no facts is still
     * positive evidence of a running engine. A just-started engine lands
     * immediately because {@link applyRemoteEngineStatusResult} writes the toggle
     * RPC's `EngineStatus` into facts, and the `pendingRemoteEngineOps` overlay
     * covers the gap before that.
     *
     * Returns **null** when nothing is known: no facts and no advertisement. An
     * absent advertisement is not evidence — it cannot distinguish a stopped
     * engine from one that was never installed — so no status is asserted and
     * the renderer renders the peer engine as unavailable rather than as an
     * installed-but-off toggle.
     *
     * The peer's promoted **proxy** port IS carried in discovery (the `ol`/`lm`
     * advertisement points at the proxy), so it is surfaced as `proxyPort` from
     * that per-engine presence regardless of facts.
     * The peer's engine port stays private (loopback) and comes only from facts;
     * the LOCAL proxy port is never attributed to a peer.
     */
    private resolveRemoteEngineStatus(
        nodeId: string,
        engine: ProxyEngine
    ): EngineStatusData | null {
        const listed = this.remoteEngineLists.get(nodeId)
        if (listed && !listed.has(engine)) return unsupportedEngineStatus(nodeId, engine)
        const node = this.nodes.get(nodeId)
        const presence = node?.engines[engine]
        const facts = this.remoteEngineFacts.get(this.remoteOpKey(nodeId, engine))
        const pending = this.pendingRemoteEngineOps.get(this.remoteOpKey(nodeId, engine))

        let base: EngineStatusData | null = null
        if (facts) {
            base = {
                engineType: engine,
                nodeId,
                updateCheckFailure: facts.updateCheckFailure,
                processStatus: factsProcessStatus(facts),
                // Only the peer engine-manager's own port is a real engine port;
                // the discovery presence port is the proxy, so never fall back to
                // it for the engine port.
                enginePort: facts.installed && facts.port > 0 ? facts.port : null,
                // The peer's promoted proxy port, when its engine is advertised.
                proxyPort: presence?.up && presence.port > 0 ? presence.port : null
            }
        } else if (node && presence?.up && !node.clustered && !node.trusted) {
            // A live advertisement means the engine is reachable and serving, so
            // `running` is sound even without facts — for an unclustered peer that
            // cannot be polled over ec. Clustered / pinned members must wait for
            // `engine:remote-get-installed` facts so a routable proxy overlay does
            // not masquerade as install/run truth (and cannot distinguish stopped
            // from not-installed).
            base = toEngineStatus(node, engine, null)
        }
        if (base && presence?.version) base.installedVersion = presence.version

        if (!pending) return base
        // A user-initiated remote op shows its optimistic status even while the
        // underlying state is still unknown.
        return base
            ? { ...base, processStatus: pending }
            : {
                  engineType: engine,
                  nodeId,
                  processStatus: pending,
                  enginePort: null,
                  proxyPort: null
              }
    }

    /**
     * Apply a peer's full `engine:remote-get-installed` response
     * (`{ engines: EngineStatus[] }` from its `ec` `/v1/engines`). Stores facts
     * for each proxy engine and re-emits status so installed/running/port reflect
     * the peer's own truth rather than inferred presence.
     */
    applyRemoteEngineFacts(nodeId: string, result: JsonValue | undefined): void {
        const obj = objectValue(result)
        const list = obj?.engines
        if (!Array.isArray(list)) return
        const seen = new Set<ProxyEngine>()
        for (const entry of list) {
            const engineObj = objectValue(entry)
            if (!engineObj) continue
            const engineType = engineTypeFromManagerName(stringValue(engineObj.engine))
            if (!engineType || !isProxyEngine(engineType)) continue
            this.recordRemoteEngineStatus(nodeId, engineType, engineObj)
            seen.add(engineType)
        }
        // A peer leaves out an engine it cannot run. An empty listing says nothing.
        if (seen.size > 0) this.remoteEngineLists.set(nodeId, seen)
        for (const engine of PROXY_ENGINES) {
            if (!seen.has(engine)) {
                this.remoteEngineFacts.delete(this.remoteOpKey(nodeId, engine))
                this.clearEngineUpdate(nodeId, engine)
            }
            this.emitRemoteEngineStatus(nodeId, engine)
        }
    }

    /**
     * Apply the single `EngineStatus` returned by `engine:remote-start` /
     * `engine:remote-stop`, so a toggled remote engine's resolved run state lands
     * immediately instead of waiting on the next facts poll or mDNS flip.
     */
    applyRemoteEngineStatusResult(
        nodeId: string,
        engineType: EngineType,
        result: JsonValue | undefined
    ): void {
        if (!isProxyEngine(engineType)) return
        const obj = objectValue(result)
        if (!obj) return
        this.recordRemoteEngineStatus(nodeId, engineType, obj)
        this.emitRemoteEngineStatus(nodeId, engineType)
    }

    private recordRemoteEngineStatus(nodeId: string, engine: EngineType, obj: JsonObject): void {
        const facts = engineManagerFacts(obj)
        this.remoteEngineFacts.set(this.remoteOpKey(nodeId, engine), facts)
        this.applyEngineUpdate(nodeId, engine, facts)
    }

    /** Forget a node's authoritative remote-engine facts (on eviction/leave). */
    private dropRemoteEngineFacts(nodeId: string): void {
        this.remoteEngineLists.delete(nodeId)
        for (const engine of PROXY_ENGINES) {
            this.remoteEngineFacts.delete(this.remoteOpKey(nodeId, engine))
            this.clearEngineUpdate(nodeId, engine)
        }
    }

    /**
     * Resolve which local engine (if any) needs its models pulled from
     * engine-manager's `list_models` action for a given engine-manager engine
     * id. Returns null only for unknown engines — **the discovery engine (Ollama)
     * is included.** Its mDNS advertisement carries no model list (the proxy
     * `node/*` TXT is empty), so engine-manager's `/api/tags` is the only working
     * source for the local node's Ollama models. `setLocalEngineModels` scopes the
     * result to the local node, so remote nodes keep their discovery-derived lists
     * — no double-sourcing.
     */
    modelPullTarget(engineManagerEngine: string): EngineType | null {
        return engineTypeFromManagerName(engineManagerEngine)
    }

    /**
     * Registered by the supervisor. Invoked with the affected proxy engine when
     * discovery reports the local node's model set for that engine changed, so the
     * supervisor can re-pull the complete, authoritative `list_models` (TXT can
     * truncate; a pull/delete on an already-running engine emits no
     * `engine:state-changed`).
     */
    setLocalDiscoveryModelRefresher(fn: (engine: ProxyEngine) => void): void {
        this.onLocalDiscoveryModelsChanged = fn
    }

    /**
     * Cache and push the local node's model list for a non-discovery engine.
     * Called by the supervisor after a `list_models` pull (or with an empty list
     * when the engine is stopped, since its HTTP `list_models` is unreachable).
     */
    setLocalEngineModels(engineType: EngineType, modelNames: string[]): void {
        const nodeId = this.selfId
        // Stamp `'loaded'` from the self node's loaded set so a `list_models`
        // refresh (pull/lifecycle) preserves residency instead of resetting every
        // row to idle. The loaded set is seeded by discovery self-enrichment and
        // kept fresh by {@link applyLocalModelSnapshot}.
        const loaded = loadedNamesForEngine(nodeId ? this.nodes.get(nodeId) : undefined, engineType)
        const items = modelNames.map(name => modelItem(name, loaded.has(name)))
        this.localManagerModels.set(engineType, items)
        if (!nodeId) return
        emitBridgePush('engines:state-changed', {
            nodeId,
            engineType,
            models: { engineType, nodeId, models: items, inventoryKnown: true }
        })
    }

    /**
     * Apply the engine-manager's complete model push. Downloaded inventories
     * update the local list even while no server is running. Missing inventory
     * keys mean the read was unavailable; explicit empty lists clear the cache.
     */
    applyLocalModelSnapshot(params: JsonValue | undefined): void {
        const models = objectValue(objectValue(params)?.models)
        if (!models) return
        const loadedByEngine = parseModelsByEngine(models.loadedByEngine)
        const downloadedByEngine = parseModelsByEngine(models.downloadedByEngine)
        for (const engine of PROXY_ENGINES) {
            const names = downloadedByEngine[engineManagerName(engine)]
            if (names === undefined) continue
            const loaded = loadedByEngine[engineManagerName(engine)] ?? []
            const inventory = [...new Set([...names, ...loaded])]
            this.localManagerModels.set(
                engine,
                inventory.map(name => modelItem(name, false))
            )
        }
        const nodeId = this.selfId
        if (!nodeId) return
        const node = this.nodes.get(nodeId)
        if (!node) return
        const next: ModularNode = {
            ...node,
            loadedByEngine,
            downloadedByEngine: { ...node.downloadedByEngine, ...downloadedByEngine }
        }
        this.nodes.set(nodeId, next)
        for (const engine of PROXY_ENGINES) {
            const status =
                this.resolveLocalEngineStatus(engine, next) ??
                toEngineStatus(next, engine, this.getProxyPort(engine))
            emitBridgePush('engines:state-changed', {
                nodeId,
                engineType: engine,
                status,
                models: this.discoveryModelsForNode(next, engine, nodeId)
            })
        }
    }

    /**
     * Drop the local node's cached engine-manager model override for a proxy
     * engine and re-publish the discovery-derived list. Used when engine-manager
     * cannot supply an initial `list_models` inventory (for example an external
     * engine it has not adopted), or when a stopped-state empty sentinel must be
     * released after restart. Clearing the override lets discovery be the source
     * of truth rather than blanking the UI with an empty list.
     */
    fallbackLocalEngineModelsToDiscovery(engine: ProxyEngine): void {
        this.localManagerModels.delete(engine)
        const nodeId = this.selfId
        if (!nodeId) return
        const models = this.discoveryModelsForNode(this.nodes.get(nodeId), engine, nodeId)
        emitBridgePush('engines:state-changed', {
            nodeId,
            engineType: engine,
            models
        })
    }

    /**
     * Whether an engine is "active" on a node for the purpose of model
     * attribution, resolved from the authoritative engine-manager running fact
     * (`engineManagerFacts` for the local node, `remoteEngineFacts` from
     * `engine:remote-get-installed`/mTLS for a clustered peer) with best-effort
     * mDNS proxy `up` presence used only as a fallback.
     *
     * Remote peers prefer facts over proxy presence for attribution. Presence is
     * per-engine but coarse — it only says the peer is reachable for that engine,
     * not which engine actually serves a given model. For a pre-attribution peer
     * that sends no `modelsByEngine`, whenever multiple engines are momentarily `up`,
     * leaning on presence makes multiple engines look "active" at once, which defeats
     * the single-active-engine attribution in {@link modelsForEngine} and blanks
     * the model list. So once a peer's authoritative facts exist they are the sole
     * truth; presence is used only when facts are absent (an unclustered peer, or
     * one that has not been polled yet).
     *
     * The local node keeps the union: its models come from the `localManagerModels`
     * cache in {@link discoveryModelsForNode}, and the presence fallback still
     * preserves attribution for an externally-running engine that engine-manager
     * has not adopted (fact `running: false`) but the daemon enriched with models.
     */
    private engineActiveForModels(node: ModularNode, engine: ProxyEngine): boolean {
        const presenceUp = node.engines[engine].up
        if (node.id === this.selfId) {
            return (this.engineManagerFacts.get(engine)?.running ?? false) || presenceUp
        }
        const facts = this.remoteEngineFacts.get(this.remoteOpKey(node.id, engine))
        return facts ? facts.running : presenceUp
    }

    /**
     * Attribute a node's model list to one proxy engine. The backend's per-engine
     * breakdown (`AvailableNode.modelsByEngine`) is authoritative when present,
     * so a dual-engine node attributes each model to the engine that serves it.
     * A pre-attribution peer sends no map, so the flat `AvailableNode.models`
     * union is attributed only when exactly one proxy engine is active (never
     * cross-attributed when multiple run). Mirrors
     * noderec.DirectoryNode.EngineModels.
     */
    private modelsForEngine(node: ModularNode, engine: ProxyEngine): string[] {
        // An engine with a separate disk inventory (vLLM) reports
        // its downloaded inventory apart: that is the list to manage, plus
        // anything loaded that is not in it, such as a model served from a local
        // path. Its advertised entry includes models loadable on request.
        const downloaded = node.downloadedByEngine[engineManagerName(engine)]
        if (downloaded !== undefined) {
            const loaded = node.loadedByEngine[engineManagerName(engine)] ?? []
            return [...downloaded, ...loaded.filter(name => !downloaded.includes(name))]
        }
        // Per-engine attribution is authoritative when the node carries any:
        // return exactly this engine's models so a dual-engine node attributes
        // each model to the engine that serves it, and a missing key means this
        // engine serves none (NOT the cross-engine union). Mirrors
        // noderec.DirectoryNode.EngineModels.
        if (Object.keys(node.modelsByEngine).length > 0) {
            return node.modelsByEngine[engineManagerName(engine)] ?? []
        }
        // Fallback for a pre-attribution peer: the flat union is unattributed, so
        // attribute it only when exactly one proxy engine is active on the node,
        // and never cross-attribute when multiple run.
        const active = PROXY_ENGINES.filter(candidate =>
            this.engineActiveForModels(node, candidate)
        )
        return active.length === 1 && active[0] === engine ? node.models : []
    }

    private toEngineModels(node: ModularNode, engine: ProxyEngine): EngineModels {
        const loaded = loadedNamesForEngine(node, engine)
        return {
            engineType: engine,
            nodeId: node.id,
            models: this.modelsForEngine(node, engine).map(name =>
                modelItem(name, loaded.has(name))
            ),
            // An engine whose list is read from disk is listed while stopped, so
            // an empty list reads as "nothing downloaded". That is true only when
            // its inventory was actually read; a peer that could not be read, or
            // whose list never arrived, is unknown.
            inventoryKnown:
                !EnginesListingModelsWhenStopped.includes(engine) ||
                engineManagerName(engine) in node.downloadedByEngine
        }
    }

    /**
     * Proxy-engine models for a node. The broker daemon enriches each node's
     * model list from its engine-manager `/v1/models` (models-http) onto
     * `AvailableNode.models`, which {@link parseBrokerNode} stamps node-level and
     * {@link toEngineModels} attributes to a uniquely-active proxy engine — so
     * discovery is a live, refresh-safe source for every node.
     *
     * For the **local** node we prefer engine-manager `list_models` whenever a
     * successful result is cached, including an explicit empty list. Cache
     * absence means unknown and falls back to discovery (for example, an
     * externally-running Ollama that engine-manager has not adopted). This
     * presence check prevents a last-model deletion from resurrecting stale
     * discovery data. The cache is re-pulled whenever discovery reports the
     * local model set changed (see {@link upsertNode}).
     */
    private discoveryModelsForNode(
        node: ModularNode | undefined,
        engine: ProxyEngine,
        nodeId: string
    ): EngineModels {
        if (nodeId === this.selfId) {
            const cached = this.localManagerModels.get(engine)
            if (cached !== undefined) {
                // The cached list is the authoritative `list_models` set (names
                // only); stamp `'loaded'` from the self node's discovery/push
                // loaded set so the local card reflects in-memory residency too.
                const loaded = loadedNamesForEngine(node, engine)
                return {
                    engineType: engine,
                    nodeId,
                    models: cached.map(item => ({
                        ...item,
                        status: loaded.has(item.name) ? 'loaded' : 'idle'
                    })),
                    inventoryKnown: true
                }
            }
        }
        if (!node) return emptyEngineModels(nodeId, engine)
        return this.toEngineModels(node, engine)
    }

    /**
     * Resolve the local node's status for an engine. `nvpair-engine-manager` is the
     * sole authority on the local engine's install/running state — we do NOT let
     * a proxy's discovery `up` flag override it, so the UI's run state always
     * matches what the toggle (`engine:status`) decides on. An externally-running
     * engine the manager hasn't adopted therefore shows as `stopped` until the
     * user starts it (which adopts it); discovery only contributes models. The
     * backend has no managed/external distinction, so we never synthesize
     * `installType` — it reports install/uninstall/stop failures via
     * errors:report.
     */
    private resolveLocalEngineStatus(
        engineType: EngineType,
        node: ModularNode | undefined
    ): EngineStatusData | undefined {
        const nodeId = this.selfId
        if (!nodeId) return undefined
        if (this.localEngineList && !this.localEngineList.has(engineType)) {
            return unsupportedEngineStatus(nodeId, engineType)
        }
        const facts = this.engineManagerFacts.get(engineType)

        // An in-flight lifecycle op outranks the fact-derived status so the UI
        // shows the spinner/progress immediately; the op is dropped the moment
        // the backend reports a resolution.
        const pending = this.pendingEngineOps.get(engineType)
        if (pending) {
            return {
                engineType,
                nodeId,
                processStatus: pending,
                updateCheckFailure: facts?.updateCheckFailure,
                enginePort: facts && facts.running && facts.port > 0 ? facts.port : null,
                proxyPort: isProxyEngine(engineType) ? this.getProxyPort(engineType) : null
            }
        }

        if (facts) {
            return {
                engineType,
                nodeId,
                updateCheckFailure: facts.updateCheckFailure,
                processStatus: factsProcessStatus(facts),
                // The engine-manager reports the manifest's configured port for a
                // pinned-port engine (for example managed llama.cpp on 8081 behind
                // its 8080 proxy facade) whether it is running or merely installed,
                // so surface it in both states —
                // matching the `EngineStatusData.enginePort` contract. Auto-assign
                // engines report 0 until started, which stays null.
                enginePort: facts.installed && facts.port > 0 ? facts.port : null,
                // Each proxy-fronted engine has its own broker proxy
                // (mapped in proxy-engines.ts); report that engine's bound
                // proxy port. Loopback-only engines get null.
                proxyPort: isProxyEngine(engineType) ? this.getProxyPort(engineType) : null
            }
        }

        return node && isProxyEngine(engineType)
            ? toEngineStatus(node, engineType, this.getProxyPort(engineType))
            : undefined
    }

    /** Push a fresh `engines:state-changed` for one local engine. */
    private emitLocalEngineStatus(engineType: EngineType): void {
        const nodeId = this.selfId
        if (!nodeId) return
        const status = this.resolveLocalEngineStatus(engineType, this.nodes.get(nodeId))
        if (!status) return
        emitBridgePush('engines:state-changed', { nodeId, engineType, status })
    }

    /** Project a `nvpair-engine-manager` `engine:install-progress` for the local node. */
    applyEngineManagerProgress(params: JsonValue | undefined): void {
        const nodeId = this.selfId
        if (!nodeId) return
        const obj = objectValue(params)
        if (!obj) return
        const engineType = engineTypeFromManagerName(stringValue(obj.engine))
        if (!engineType) return

        const stage = stringValue(obj.stage) || 'installing'

        // nvpair-engine-manager emits these terminal stages (see install.go):
        //   done / already-installed -> success, failed -> error (percent -1).
        // On any terminal stage we clear the ephemeral progress entry.
        if (stage === 'done' || stage === 'already-installed' || stage === 'failed') {
            if (stage !== 'failed') {
                if (stage === 'done') this.clearEngineUpdate(nodeId, engineType)
            }
            emitBridgePush('engines:progress-cleared', {
                key: `${nodeId}:${engineType}:install`
            })
            // `done` is immediately followed by engine:state-changed
            // (installed:true), which clears the optimistic `installing` status
            // and emits the resolved one. `already-installed` and `failed` emit
            // NO state-changed, so we must clear the optimistic status here or
            // the spinner sticks.
            if (stage === 'already-installed' || stage === 'failed') {
                this.clearLocalEngineOp(engineType)
            }
            return
        }

        // Reflect any in-flight install as a transitional status — even one
        // started outside our UI (backend auto-resume) — so the progress line
        // renders. The UI only shows progress when processStatus is transitional.
        if (this.pendingEngineOps.get(engineType) !== 'installing') {
            this.pendingEngineOps.set(engineType, 'installing')
            this.emitLocalEngineStatus(engineType)
        }
        this.armPendingOpTimer(engineType, 'installing')

        const node = this.nodes.get(nodeId)
        const progress: EngineProgress = {
            engineType,
            nodeId,
            nodeName: node?.name ?? nodeId,
            operation: 'install',
            status: stage,
            percent: measuredPercent(obj.percent)
        }
        emitBridgePush('engines:progress-changed', progress)
    }

    /**
     * Emit an optimistic `pulling` progress entry for a model the user just asked
     * to download. This indeterminate entry makes the UI's spinner row appear the
     * instant the modal closes instead of looking like nothing happened; the
     * backend then streams live percent via `engine:pull-progress`
     * ({@link applyLocalEngineProgress}), which updates this same entry
     * in place. Cleared by {@link finishModelPull} when the supervisor's awaited
     * pull resolves.
     */
    beginModelPull(engineType: EngineType, model: string): void {
        const nodeId = this.selfId
        if (!nodeId) return
        const node = this.nodes.get(nodeId)
        const progress: EngineProgress = {
            engineType,
            nodeId,
            nodeName: node?.name ?? nodeId,
            operation: 'pull',
            model,
            status: 'pulling'
        }
        this.trackPull(progress)
    }

    /** Add a pull's row, numbering it as a new attempt of its model. */
    private trackPull(progress: EngineProgress): void {
        const key = engineProgressKey(progress)
        this.activePulls.set(key, progress)
        this.pullAttempts.set(key, ++this.lastPullAttempt)
        emitBridgePush('engines:progress-changed', progress)
    }

    /**
     * Project a `nvpair-engine-manager` `engine:pull-progress` for the local node
     * — the local counterpart of `engine:remote-progress`: live
     * download progress for a model pull driven via `engine:action`
     * `pull_model`. The frame carries `{ engine, model, op, stage, percent,
     * message }` and its `model` identifies which optimistic entry to refresh —
     * the backend queues concurrent pulls per engine, so the engine alone does
     * not. Clearing stays with the awaited pull ({@link finishModelPull}), so
     * this only advances percent/stage: it ignores the terminal error sentinel
     * (`percent: -1`) and the non-download frames' `percent: 0` so the rendered
     * bar never jumps backwards.
     */
    applyLocalEngineProgress(params: JsonValue | undefined): void {
        const nodeId = this.selfId
        if (!nodeId) return
        const obj = objectValue(params)
        if (!obj) return
        const engineType = engineTypeFromManagerName(stringValue(obj.engine))
        if (!engineType) return

        const model = stringValue(obj.model)
        if (!model) return
        const key = engineProgressKey({ nodeId, engineType, operation: 'pull', model })
        const existing = this.activePulls.get(key)
        if (!existing) return

        const percent = numberValue(obj.percent)
        const stage = stringValue(obj.stage) || existing.status
        if (isEnginePullOutcome({ operation: 'pull', status: stage }))
            this.cancelingPulls.delete(key)
        const progress: EngineProgress = {
            ...existing,
            status: this.cancelingPulls.has(key) ? 'canceling' : stage,
            percent: mergePullProgressPercent(percent, existing.percent)
        }
        this.activePulls.set(key, progress)
        emitBridgePush('engines:progress-changed', progress)
    }

    /** Whether an optimistic pull entry for this model is still in flight. */
    isModelPullActive(engineType: EngineType, model: string): boolean {
        const nodeId = this.selfId
        if (!nodeId) return false
        return this.activePulls.has(
            engineProgressKey({ nodeId, engineType, operation: 'pull', model })
        )
    }

    /** Clear the optimistic pull entry once the pull completes, fails, or times out. */
    finishModelPull(engineType: EngineType, model: string): void {
        const nodeId = this.selfId
        if (!nodeId) return
        const key = engineProgressKey({ nodeId, engineType, operation: 'pull', model })
        this.cancelingPulls.delete(key)
        this.pullAttempts.delete(key)
        if (!this.activePulls.delete(key)) return
        emitBridgePush('engines:progress-cleared', { key })
    }

    /**
     * The attempt number of the download of this model tracked on the node, or
     * undefined when none is. A retry is a new row with a new number, so a
     * cancel that outlives the attempt it was sent for can tell that the row
     * it would act on is no longer that attempt's.
     */
    modelPullAttempt(
        engineType: EngineType,
        model: string,
        nodeId = this.selfId
    ): number | undefined {
        if (!nodeId) return undefined
        return this.pullAttempts.get(
            engineProgressKey({ nodeId, engineType, operation: 'pull', model })
        )
    }

    /**
     * Move a tracked download into or out of "Canceling", remembering the
     * status it had so a rejected cancel can restore it.
     *
     * Returns false only when there is no download left to mark: none is
     * tracked, or its row already shows how it ended, which "Canceling" would
     * hide until the awaited pull clears it. It is not the guard against
     * concurrent cancels — the supervisor holds that for as long as it awaits
     * a reply, because a cancel that outlives its budget is still running and
     * the row must stay in "Canceling" while the user remains able to ask
     * again.
     */
    setModelPullCanceling(
        engineType: EngineType,
        model: string,
        canceling: boolean,
        nodeId = this.selfId
    ): boolean {
        if (!nodeId) return false
        const key = engineProgressKey({ nodeId, engineType, operation: 'pull', model })
        const existing = this.activePulls.get(key)
        if (!existing) return false
        if (canceling && isEnginePullOutcome(existing)) return false
        const remembered = this.cancelingPulls.get(key)
        if (canceling) {
            // Record the pre-cancel status on the first cancel only. A retry
            // would otherwise record "canceling" as the status to restore, and
            // a later rejection would put the row back into the very state it
            // is trying to leave.
            if (remembered === undefined) this.cancelingPulls.set(key, existing.status)
        } else {
            this.cancelingPulls.delete(key)
        }
        const status = canceling ? 'canceling' : (remembered ?? existing.status)
        const progress = { ...existing, status }
        this.activePulls.set(key, progress)
        emitBridgePush('engines:progress-changed', progress)
        return true
    }

    getLogs(): LogEntry[] {
        return [...this.logs]
    }

    getLogPage(): LogPage {
        return {
            entries: [...this.logs],
            total: this.logs.length,
            levels: ['info', 'warn', 'error', 'verbose'],
            sources: Array.from(new Set(this.logs.map(entry => entry.source ?? 'service-bridge'))),
            sublevels: Array.from(new Set(this.logs.map(entry => entry.sublevel)))
        }
    }

    getAppStartTime(): string {
        return appStartTime
    }

    appendLog(source: string, stream: 'stdout' | 'stderr', text: string): void {
        const entry: LogEntry = {
            level: serviceLogLevel(stream, text),
            time: new Date().toISOString(),
            source,
            sublevel: stream,
            message: text
        }
        this.logs.push(entry)
        if (this.logs.length > 2000) {
            this.logs = this.logs.slice(this.logs.length - 1000)
        }
    }

    handleNotification(notification: JsonRpcNotification): void {
        const proxyEngine = proxyEngineFromSource(notification.source)
        if (proxyEngine) {
            this.handleProxyNotification(notification, proxyEngine)
            return
        }
        if (notification.source === 'broker') {
            this.handleBrokerNotification(notification)
        }
    }

    private handleProxyNotification(notification: JsonRpcNotification, engine: ProxyEngine): void {
        if (notification.method === 'ready') {
            const params = objectValue(notification.params)
            // Trust the broker-reported port only. If `ready` carries no port we
            // keep the last known value (0 = unknown) rather than guessing.
            const nextPort = numberValue(params?.port)
            if (nextPort <= 0) return
            const changed = nextPort !== this.proxyPorts[engine]
            this.proxyPorts[engine] = nextPort
            // A runtime proxy:set-port (or a broker steer onto a free port)
            // re-emits `ready` with the new port. Push a fresh status for that
            // engine so the Edit Node proxy port reflects the actually-bound value
            // immediately. Only on a real change so the startup baseline `ready`
            // (and redundant re-readies) stay quiet.
            if (changed) this.emitLocalEngineStatus(engine)
            return
        }

        if (notification.method === 'error') {
            const params = objectValue(notification.params)
            this.upsertError({
                id: `${engine}-proxy:${Date.now()}`,
                message: stringValue(params?.message) || 'Modular proxy failed',
                timestamp: Date.now(),
                severity: 'error',
                nodeId: this.selfId ?? ''
            })
            return
        }

        if (notification.method === 'node/removed') {
            const node = parseProxyNode(notification.params, engine)
            if (!node) return
            this.clearNodeEngine(node.id, engine)
            return
        }

        if (notification.method === 'node/discovered' || notification.method === 'node/updated') {
            const node = parseProxyNode(notification.params, engine)
            if (!node) return
            this.upsertNode(node, proxySourceForEngine(engine))
        }
    }

    /**
     * A proxy reported a node gone for one engine. Drop just that engine's
     * presence + source; keep the node alive if another engine or the node-info
     * snapshot still references it, otherwise evict it entirely.
     */
    private clearNodeEngine(nodeId: string, engine: ProxyEngine): void {
        const existing = this.nodes.get(nodeId)
        if (!existing) return
        const source = proxySourceForEngine(engine)
        const sources = removeSource(existing.sources, source)
        if (sources.length === 0 && !existing.nodeInfoUp) {
            this.removeNodeEntry(nodeId)
            return
        }
        const next: ModularNode = {
            ...existing,
            sources,
            // With no proxy left reporting the node, that feed's addresses are
            // claimed by nothing; the broker's ranked list stands alone.
            proxyAddresses: sources.some(entry => entry !== 'broker')
                ? existing.proxyAddresses
                : [],
            engines: setEngine(existing.engines, engine, emptyPresence()),
            lastSeen: Date.now()
        }
        this.nodes.set(next.id, next)
        this.emitNodeChanged(next)
    }

    private handleBrokerNotification(notification: JsonRpcNotification): void {
        if (notification.method === 'discovery:node-info') {
            const snapshot = objectValue(notification.params)
            if (!snapshot) return
            const verification = identityVerificationValue(snapshot.identityVerification)
            const id = stringValue(
                verification === 'unverified' ? snapshot.discoveryRecordId : snapshot.hostUuid
            )
            const node = this.nodes.get(id)
            const info = objectValue(snapshot.info)
            if (!node || !info) {
                // There must be an existing row and hardware payload to update.
                return
            }
            if (node.discoveryRecordId !== stringValue(snapshot.discoveryRecordId)) {
                // A shared host UUID cannot attach another record's snapshot.
                return
            }
            if (node.identityVerification !== verification) {
                // Match the row's current verification state so a preview cannot
                // overwrite a verified host's hardware.
                return
            }
            this.applyNodeHardware(id, info)
            return
        }
        if (notification.method !== 'discovery:nodes-changed') return

        const nodes = brokerNodesValue(notification.params)
        const nextBrokerNodeIds = new Set(nodes.map(node => node.id))
        for (const nodeId of Array.from(this.brokerNodeIds)) {
            if (!nextBrokerNodeIds.has(nodeId)) {
                this.removeBrokerNode(nodeId)
            }
        }
        this.brokerNodeIds = nextBrokerNodeIds

        for (const node of nodes) {
            this.upsertNode(node, 'broker')
        }
    }

    private removeBrokerNode(nodeId: string): void {
        const existing = this.nodes.get(nodeId)
        if (!existing) return

        if (existing.identityVerification === 'pinned') {
            this.withdrawnPeerIds.add(nodeId)
            this.removeNodeEntry(nodeId)
            return
        }

        const remainingSources = removeSource(existing.sources, 'broker')
        if (remainingSources.length === 0) {
            this.removeNodeEntry(nodeId)
            return
        }

        // Proxy presence keeps the row, while broker-owned hardware is withdrawn.
        const next: ModularNode = {
            ...existing,
            sources: remainingSources,
            nodeInfoPort: 0,
            nodeInfoUp: false,
            // Clear the broker's now-stale canonical address and ranking; a
            // still-present proxy source repopulates `reachableAddress` from its
            // `ip` field on the next node/* event, so we never keep a dead broker
            // IP — nor project addresses no live source claims any more.
            reachableAddress: '',
            brokerAddresses: [],
            gpus: [],
            cpu: null,
            memory: null,
            inferenceHardwareIds: undefined,
            telemetryTimestamp: undefined,
            lastSeen: Date.now()
        }
        // The spread copied broker-owned provenance. Remove it when the broker
        // withdraws the record; surviving proxy presence cannot preserve verification.
        delete next.discoveryRecordId
        delete next.identityVerification
        this.nodes.set(next.id, next)
        this.emitNodeChanged(next)
    }

    private upsertNode(node: ModularNode, source?: BrokerNodeSource): void {
        if (source === 'broker') {
            this.withdrawnPeerIds.delete(node.id)
        } else if (this.withdrawnPeerIds.has(node.id)) {
            // Only a new broker record may restore a withdrawn peer. Proxy
            // presence can arrive late from a different subprocess stream.
            return
        }
        // Self is identified authoritatively by the cluster-manager's node UUID
        // (`cluster:get-node-id`), which equals the discovery/proxy hostUuid key,
        // so there is no hostname guessing here — `setSelfId` is the sole source.
        const existing = this.nodes.get(node.id)
        const merged = this.mergeNode(existing, node, source)
        const changed = !existing || !sameNode(existing, merged)
        this.nodes.set(merged.id, merged)
        if (changed) this.emitNodeChanged(merged)
        this.emitNodeMetrics(merged)
        if (!changed) return

        // A model pulled/deleted while an engine is already running produces no
        // `engine:state-changed`, so the engine-manager model cache would go stale.
        // Refresh on advertised and downloaded inventory changes. vLLM can gain
        // or lose a cached model without changing the model it serves, including
        // while stopped, so its separate downloaded list must trigger a refresh.
        if (merged.id === this.selfId && existing) {
            const unionChanged = !sameStringList(existing.models, merged.models)
            for (const engine of PROXY_ENGINES) {
                const managerEngine = engineManagerName(engine)
                const hadEngine = managerEngine in existing.modelsByEngine
                const hasEngine = managerEngine in merged.modelsByEngine
                const attributionChanged =
                    hadEngine !== hasEngine ||
                    !sameStringList(
                        existing.modelsByEngine[managerEngine] ?? [],
                        merged.modelsByEngine[managerEngine] ?? []
                    )
                const hadDownloaded = managerEngine in existing.downloadedByEngine
                const hasDownloaded = managerEngine in merged.downloadedByEngine
                const downloadedChanged =
                    hadDownloaded !== hasDownloaded ||
                    !sameStringList(
                        existing.downloadedByEngine[managerEngine] ?? [],
                        merged.downloadedByEngine[managerEngine] ?? []
                    )
                const canListWhileStopped =
                    EnginesListingModelsWhenStopped.includes(engine) && hasDownloaded
                // Proxy presence is not a lifecycle fact: the broker can keep
                // serving engine-manager while this optional routing proxy is
                // unavailable. Use the local manager fact first, with proxy
                // presence only as the existing external-engine fallback.
                if (
                    (this.engineActiveForModels(merged, engine) || canListWhileStopped) &&
                    (unionChanged || attributionChanged || downloadedChanged)
                ) {
                    this.onLocalDiscoveryModelsChanged?.(engine)
                }
            }
        }
    }

    /** Delete a node and clean every index that referenced it. */
    private removeNodeEntry(nodeId: string): void {
        if (!this.nodes.delete(nodeId)) return
        this.metricTimestamps.delete(nodeId)
        this.brokerNodeIds.delete(nodeId)
        this.dropRemoteEngineFacts(nodeId)
        emitBridgePush('nodes:remove', nodeId)
        emitBridgePush('discovery:nodes-changed', this.getAvailableNodes())
    }

    private emitNodeChanged(merged: ModularNode): void {
        emitBridgePush('nodes:upsert', toNodeItem(merged, this.selfId))
        emitBridgePush('discovery:nodes-changed', this.getAvailableNodes())
        // For the local node, engine-manager is the source of truth for
        // install/running state; discovery only fills in models. A remote node
        // has no local engine-manager, so its status comes from authoritative
        // peer facts or its advertisement, and is omitted when neither is known.
        // Push per proxy engine so each one lights up independently per node.
        const isSelf = merged.id === this.selfId
        for (const engine of PROXY_ENGINES) {
            if (!isSelf) {
                this.maybeClearRemotePendingFromDiscovery(merged.id, engine, merged)
            }
            const status = isSelf
                ? (this.resolveLocalEngineStatus(engine, merged) ??
                  toEngineStatus(merged, engine, this.getProxyPort(engine)))
                : this.remoteEngineStatusForPush(merged.id, engine)
            emitBridgePush('engines:state-changed', {
                nodeId: merged.id,
                engineType: engine,
                ...(status ? { status } : {}),
                models: this.discoveryModelsForNode(merged, engine, merged.id)
            })
        }
    }

    private emitNodeMetrics(node: ModularNode): void {
        const timestamp = node.telemetryTimestamp
        if (timestamp === undefined) return
        const previous = this.metricTimestamps.get(node.id)
        if (previous !== undefined && timestamp <= previous) return
        this.metricTimestamps.set(node.id, timestamp)
        emitBridgePush('metrics:update', toMetrics(node, timestamp))
    }

    private mergeNode(
        existing: ModularNode | undefined,
        next: ModularNode,
        source: BrokerNodeSource | undefined
    ): ModularNode {
        if (!existing || !source) return next

        if (source === 'broker') {
            // Broker snapshots own identity, ranked addresses, and hardware.
            // Preserve the live engine presence reported separately by proxies.
            return {
                ...next,
                sources: mergeSources(existing.sources, 'broker'),
                // Broker discovery is authoritative for the display hostname and
                // trust/cluster flags; keep the prior hostname only if a snapshot
                // ever lacks one.
                name: next.name || existing.name,
                // The snapshot is the broker's whole list, so it replaces the
                // previous one (carried by the spread): an address the node has
                // re-ranked away must stop being projected, which a
                // union could never express. The proxy feed's own contribution
                // survives untouched and is projected behind this list.
                proxyAddresses: existing.proxyAddresses,
                // Prefer the broker's canonical address (netpick.Primary), keeping
                // a prior value only if a snapshot ever lacks ipAddress. The proxy
                // supplies one too now, but the broker's wins on merge.
                reachableAddress: next.reachableAddress || existing.reachableAddress,
                engines: existing.engines
            }
        }

        // A proxy source refreshes only that engine's presence; keep the other
        // engines, telemetry, and node-info.
        const engine = proxyEngineFromSource(source)
        return {
            ...next,
            sources: mergeSources(existing.sources, source),
            // The proxy feed carries no hostname/trust/cluster facts; keep the
            // broker-reported values rather than overwriting them with the proxy
            // node's empty name and default-false flags.
            name: existing.name || next.name,
            ...(existing.discoveryRecordId
                ? { discoveryRecordId: existing.discoveryRecordId }
                : {}),
            ...(existing.identityVerification
                ? { identityVerification: existing.identityVerification }
                : {}),
            trusted: existing.trusted,
            clustered: existing.clustered,
            // Symmetrically: this event is the proxy feed's whole list (carried by
            // the spread), and the broker's ranking is none of its business.
            brokerAddresses: existing.brokerAddresses,
            // The proxy now carries the node's canonical `ip`, but the
            // broker's value is preferred when present; fall back to the proxy's
            // for a proxy-only node (existing empty after a broker drop).
            reachableAddress: existing.reachableAddress || next.reachableAddress,
            nodeInfoPort: existing.nodeInfoPort,
            nodeInfoUp: existing.nodeInfoUp,
            gpus: existing.gpus,
            cpu: existing.cpu,
            memory: existing.memory,
            inferenceHardwareIds: existing.inferenceHardwareIds,
            telemetryTimestamp: existing.telemetryTimestamp,
            // A proxy event carries no model list (models-http); keep the
            // broker-enriched `AvailableNode.models` (+ per-engine attribution and
            // loaded set) we already merged.
            models: existing.models,
            modelsByEngine: existing.modelsByEngine,
            loadedByEngine: existing.loadedByEngine,
            downloadedByEngine: existing.downloadedByEngine,
            engines: setEngine(existing.engines, engine, next.engines[engine]),
            lastSeen: Math.max(existing.lastSeen, next.lastSeen)
        }
    }
}

let state: ModularBridgeState | null = null

export function getModularBridgeState(): ModularBridgeState {
    if (!state) {
        state = new ModularBridgeState()
    }
    return state
}
