// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type {
    ClusterRouterConfig,
    ClusterRouterStatus,
    WsInvokeChannel,
    WsInvokeRequest,
    WsInvokeResponse
} from '@/shared/types/ws-channels'
import type { ClusterInitialSnapshot } from '@/shared/types/bootstrap'
import type { ClusterNode, ClusterNodeIdentity, Invite } from '@/shared/types/cluster'
import type { EngineType } from '@/shared/types/engines'
import type { ServiceError } from '@/shared/types/errors'
import {
    MODEL_SWITCH_TIMEOUT_MS,
    MODULAR_CLUSTER_MANAGER_PORT,
    MODULAR_ENGINE_LIFECYCLE_CALL_TIMEOUT_MS
} from '@/shared/constants/modular-runtime'
import getErrorString from '@/shared/utils/get-error-string'
import { engineManagerName } from '@/shared/utils/engines'
import { getEngineHubModels } from '@/electron/service-bridge/model-catalog'
import {
    getClusterRouterConfig,
    isBindablePort,
    mergeClusterRouterConfig,
    setClusterRouterConfig
} from '@/electron/config/ui-config'
import { getModularSupervisor } from './modular-supervisor'
import {
    parseEngineSettings,
    parseEngineSettingsPreview,
    parseEngineSettingsReceipt
} from './engine-settings'
import {
    parseClusterModelAliasView,
    parseModelAliasesFromWire,
    toModelAliasesWire,
    validateModelAliases
} from './model-aliases'
import {
    getModularBridgeState,
    isUpstreamUnreachableError,
    parseServiceErrors,
    parseWorkloadsInitial
} from './modular-state'

import type { JsonObject, JsonValue } from './json-rpc-subprocess'
import { emptyInvite, parseClusterNodes, parseInvite, parseNodeIdentity } from './cluster-json'

type BridgeHandler<C extends WsInvokeChannel> = (
    payload?: WsInvokeRequest<C>
) => WsInvokeResponse<C> | Promise<WsInvokeResponse<C>>

type BridgeHandlerMap = {
    [C in WsInvokeChannel]: BridgeHandler<C>
}

// The broker allows pairing exchanges up to 30 seconds; keep the UI bridge outside that deadline.
const CLUSTER_PAIRING_CALL_TIMEOUT_MS = 35_000

function wait(ms: number): Promise<void> {
    return new Promise(resolve => setTimeout(resolve, ms))
}

function objectValue(value: JsonValue | undefined): JsonObject | null {
    if (!value || typeof value !== 'object' || Array.isArray(value)) return null
    return value
}

function stringValue(value: JsonValue | undefined): string {
    return typeof value === 'string' ? value : ''
}

function booleanValue(value: JsonValue | undefined): boolean {
    return typeof value === 'boolean' ? value : false
}

/**
 * Decode a `router/status` reply into what the Endpoints list draws. Anything
 * that is not a live listener — no `running`, a port outside 1–65535, a body
 * that is not an object — reads as "no endpoint here", the same answer the proxy
 * itself gives when it never bound one. A failed read never reaches this
 * function: it stays a rejection, because unknown is not the same as absent.
 */
function parseClusterRouterStatus(value: JsonValue | undefined): ClusterRouterStatus {
    const result = objectValue(value)
    const port = result?.port
    if (!booleanValue(result?.running)) return { running: false, port: 0 }
    if (typeof port !== 'number' || !Number.isInteger(port) || port < 1 || port > 65_535) {
        return { running: false, port: 0 }
    }
    return { running: true, port }
}

/**
 * Apply a cluster routing endpoint write to the running services: ask the
 * broker whenever one is up, store what the services accepted, and store
 * nothing when they refuse. TypeScript never re-derives what should be
 * listening — that is the services' answer. The reply is not what gets stored:
 * the reply describes a listener, a disabled endpoint's reply carries port 0,
 * and that must not replace the stored port. A refused apply persists nothing
 * and rethrows, so the child's own words about the port it could not bind
 * reach the renderer untouched.
 */
async function applyClusterRouterConfig(
    patch: Partial<ClusterRouterConfig>
): Promise<ClusterRouterConfig> {
    // Carve-out, check not policy: a port this computer could never bind is
    // answered from the stored preference without a service call, which is
    // what lets the editor snap a half-typed draft back.
    if ('port' in patch && !isBindablePort(patch.port)) {
        return setClusterRouterConfig(patch)
    }

    const supervisor = getModularSupervisor()
    // Carve-out: with no broker there is nothing to apply. The preference is
    // stored for the next start — the spawn argv reads it from this same
    // place — and that is a plain success, not a failure.
    if (!supervisor.hasProcess('broker')) {
        return setClusterRouterConfig(patch)
    }

    // The merge is the store's, used here without persisting: the payload
    // names the whole desired endpoint, so a switch-only patch still carries
    // the stored port to the child.
    const desired = mergeClusterRouterConfig(patch)
    await supervisor.callProcess('broker', 'router/set-enabled', {
        enabled: desired.enabled,
        port: desired.port
    })
    // Reached only when the apply answered: the child serves exactly the
    // endpoint requested now, or answered there is none to serve. Persist the
    // applied request; a rejection never gets here, so it stores nothing.
    return setClusterRouterConfig(desired)
}

/**
 * When this app last asked each engine to stop, keyed by node and engine. A Stop
 * or an Eject ends a vLLM Load that is still starting the engine, and the Load
 * then replies `stopped`. A user who stopped it here needs no message about it;
 * a stop from elsewhere (the terminal interface, or another node's app) is
 * reported, or this app would go on showing the Load as in progress.
 */
const stopRequestedAt = new Map<string, number>()

function stopKey(nodeId: string, engineType: EngineType): string {
    return `${nodeId}:${engineType}`
}

function noteStopRequest(payload: WsInvokeRequest<'engine:command'>): void {
    if (payload.command === 'stop' || payload.command === 'unloadModel') {
        stopRequestedAt.set(stopKey(payload.nodeId, payload.engineType), Date.now())
    }
}

/** Report a Load that a stop from outside this app ended. */
function reportLoadStoppedElsewhere(
    payload: WsInvokeRequest<'engine:command'>,
    startedAt: number,
    result: JsonValue | undefined
): void {
    if (!payload.model || !booleanValue(objectValue(result)?.stopped)) return
    const stoppedHere = stopRequestedAt.get(stopKey(payload.nodeId, payload.engineType)) ?? -1
    if (stoppedHere >= startedAt) return
    getModularSupervisor().reportError(
        `Loading ${payload.model} on ${engineManagerName(payload.engineType)} was stopped before it finished.`,
        'info',
        `engine-cmd:load model:${engineManagerName(payload.engineType)}`,
        {
            nodeId: payload.nodeId,
            engineType: payload.engineType,
            operation: 'load',
            modelName: payload.model
        }
    )
}

/** Relay a `cluster:*` / `nodes:*` request to nvpair-cluster-manager via the broker. */
function callCluster(
    method: string,
    params?: JsonObject,
    timeoutMs?: number
): Promise<JsonValue | undefined> {
    return getModularSupervisor().callProcess('broker', method, params, timeoutMs)
}

async function getClusterIdentity(): Promise<ClusterNodeIdentity> {
    try {
        return parseNodeIdentity(await callCluster('cluster:get-node-id'))
    } catch {
        return { nodeUuid: '', nodeId: '', name: '', certFingerprint: '', clusterId: '' }
    }
}

async function getClusterMembers(): Promise<ClusterNode[]> {
    try {
        return parseClusterNodes(await callCluster('nodes:get-initial'))
    } catch {
        return []
    }
}

async function handleGetSelfId(): Promise<string | null> {
    const state = getModularBridgeState()
    const identity = await getClusterIdentity()
    // Self is the stable node UUID — the same key discovery/proxy/workloads/
    // errors use — never the hostname. `nodeUuid` is minted at cluster-manager
    // startup, so it is available immediately.
    if (identity.nodeUuid) {
        state.setSelfId(identity.nodeUuid)
        return identity.nodeUuid
    }

    const current = state.getSelfId()
    if (current) return current

    for (let attempt = 0; attempt < 10; attempt += 1) {
        await wait(500)
        const next = state.getSelfId()
        if (next) return next
    }

    return null
}

async function nodeSettingString(method: string): Promise<string> {
    try {
        // `nvpair-node-settings` is broker-supervised; the broker relays the
        // `settings/` namespace verbatim to it.
        const result = await getModularSupervisor().callProcess('broker', method)
        return stringValue(objectValue(result)?.value)
    } catch {
        return ''
    }
}

async function toggleLocalEngine(engine: string, engineType: EngineType): Promise<void> {
    const supervisor = getModularSupervisor()
    try {
        // `engine:status` probes independently of lifecycle operations, so it
        // cannot wait on their lock. Lifecycle ops stay fire-and-forget to the
        // renderer. A stop observes its eventual response because an ownership
        // rejection has no resolving `engine:state-changed`; start keeps its
        // existing push path.
        const status = await supervisor.callProcess('broker', 'engine:status', { engine })
        const running =
            booleanValue(objectValue(status)?.running) ||
            booleanValue(objectValue(status)?.awaiting_model)
        // Synthesize the transitional status the engine-manager never emits, so
        // the UI shows a spinner immediately instead of sitting idle until the
        // terminal engine:state-changed lands.
        getModularBridgeState().beginLocalEngineOp(engineType, running ? 'stopping' : 'starting')
        supervisor.sendProcess(
            'broker',
            running ? 'engine:stop' : 'engine:start',
            { engine },
            error => {
                // A send failure or rejected stop has no resolving
                // engine:state-changed — clear the optimistic spinner and report.
                getModularBridgeState().clearPendingEngineOp(engineType)
                supervisor.reportError(
                    `Failed to ${running ? 'stop' : 'start'} ${engine}: ${error}`,
                    'error',
                    `engine-cmd:toggle:${engine}`
                )
            },
            running
        )
    } catch (err) {
        supervisor.reportError(
            `Failed to toggle ${engine}: ${getErrorString(err)}`,
            'error',
            `engine-cmd:toggle:${engine}`
        )
    }
}

/**
 * Stop a local engine, whatever it reports. A toggle reads the engine's status
 * to decide, and an engine that is still starting reports not running, so the
 * toggle would send another start; Stop is sent when the UI shows it starting.
 * The engine-manager cancels the start in flight.
 */
function stopLocalEngine(engine: string, engineType: EngineType): void {
    const supervisor = getModularSupervisor()
    getModularBridgeState().beginLocalEngineOp(engineType, 'stopping')
    supervisor.sendProcess(
        'broker',
        'engine:stop',
        { engine },
        error => {
            getModularBridgeState().clearPendingEngineOp(engineType)
            supervisor.reportError(
                `Failed to stop ${engine}: ${error}`,
                'error',
                `engine-cmd:stop:${engine}`
            )
        },
        true
    )
}

/**
 * Dispatch a UI engine command to the local `nvpair-engine-manager`. Lifecycle and
 * model operations are **fire-and-forget**: the engine-manager runs each in its
 * own goroutine and reports progress (`engine:install-progress`), completion
 * (`engine:state-changed`), and failures (`errors:report`) through push events.
 * We must not await these RPCs — a download or model pull runs for minutes and
 * would trip the request timeout, fabricating a failure while the operation is
 * actually succeeding.
 */
function routeEngineManagerCommand(payload: WsInvokeRequest<'engine:command'>): void {
    const supervisor = getModularSupervisor()
    const state = getModularBridgeState()
    const engine = engineManagerName(payload.engineType)
    // Use the engine-manager's stable error key. If the manager already reported
    // the operation failure, nvpair-errors upserts this fallback instead of showing
    // a duplicate; admission/transport failures still get a visible error.
    const failPendingOp = (operation: 'install' | 'uninstall' | 'update') => {
        return (error: string, _responseRejected: boolean, data?: JsonValue): void => {
            const retryAt = objectValue(data)?.retryAt
            state.clearPendingEngineOp(payload.engineType)
            supervisor.reportError(
                `Failed to ${operation} ${engine}: ${error}`,
                'error',
                undefined,
                {
                    id: `engine-manager:${operation}-failed:${engine}`,
                    nodeId: payload.nodeId,
                    engineType: payload.engineType,
                    operation,
                    action: 'retry',
                    ...(operation === 'update' && typeof retryAt === 'number' ? { retryAt } : {})
                }
            )
        }
    }
    const failAction =
        (
            action: string,
            context?: Pick<ServiceError, 'nodeId' | 'engineType' | 'operation' | 'modelName'>
        ) =>
        (error: string): void =>
            supervisor.reportError(
                `Failed to ${action} on ${engine}: ${error}`,
                'error',
                `engine-cmd:${action}:${engine}`,
                context
            )
    switch (payload.command) {
        case 'install':
        case 'installAll':
            state.beginLocalEngineOp(payload.engineType, 'installing')
            // Start the engine as soon as the install succeeds. The backend
            // performs install-then-start atomically and persists desired-enabled.
            supervisor.sendProcess(
                'broker',
                'engine:install',
                { engine, start: true },
                failPendingOp('install'),
                true
            )
            break
        case 'uninstall':
            state.beginLocalEngineOp(payload.engineType, 'uninstalling')
            supervisor.sendProcess(
                'broker',
                'engine:uninstall',
                { engine },
                failPendingOp('uninstall'),
                true
            )
            break
        case 'update':
            if (!payload.nodeId || payload.nodeId !== state.getSelfId()) {
                supervisor.reportError(
                    'Select an identified node to update its engine.',
                    'warning',
                    'engine-cmd:update'
                )
                break
            }
            state.beginLocalEngineOp(payload.engineType, 'installing')
            supervisor.sendProcess(
                'broker',
                'engine:update',
                { engine },
                failPendingOp('update'),
                true
            )
            break
        case 'toggle':
            void toggleLocalEngine(engine, payload.engineType)
            break
        case 'stop':
            stopLocalEngine(engine, payload.engineType)
            break
        case 'pullModel':
            // Pulls need UI feedback the backend doesn't emit (progress + failure),
            // so the supervisor owns the optimistic-progress + awaited-completion
            // orchestration. Void it: the command stays fire-and-forget for the UI.
            if (payload.model) {
                void supervisor.pullModel(engine, payload.engineType, payload.model)
            }
            break
        case 'cancelModelPull':
            if (payload.model) {
                void supervisor.cancelModelPull(engine, payload.engineType, payload.model)
            }
            break
        case 'deleteModel':
            if (payload.model) {
                void supervisor.deleteModel(engine, payload.engineType, payload.model)
            }
            break
        case 'loadModel':
            // "Load" warms a model into the engine's memory/VRAM. Ollama has no
            // first-class load action, so we POST its `run_model` HTTP action
            // (`/api/generate`) with no prompt: Ollama loads the model into VRAM
            // and returns immediately (`done_reason: "load"`) without generating.
            // LM Studio and llama.cpp declare real `load_model` manifest actions.
            // vLLM's `load_model` serves the model by restarting a running engine
            // on it, or starting a stopped one, which takes minutes and can fail
            // (the model may not fit), so like Ollama's its rejection is observed
            // and attributed to the pending model row.
            // Ollama, LM Studio and llama.cpp require the engine running (HTTP/CLI
            // action); enabled vLLM can load its first model before a server exists.
            // See docs/services-parity.md#models.
            if (payload.model) {
                if (payload.engineType === 'vllm') {
                    // The reply arrives once the new model is serving, or the
                    // previous one is restored. The renderer's pending Load shows
                    // the engine as starting while it restarts. A Stop or Eject
                    // ends the Load with `stopped` in the reply, not an error.
                    const startedAt = Date.now()
                    void supervisor
                        .callProcess(
                            'broker',
                            'engine:action',
                            { engine, action: 'load_model', params: { model: payload.model } },
                            MODEL_SWITCH_TIMEOUT_MS
                        )
                        .then(result => reportLoadStoppedElsewhere(payload, startedAt, result))
                        .catch(err =>
                            failAction('load model', {
                                nodeId: payload.nodeId,
                                engineType: payload.engineType,
                                operation: 'load',
                                modelName: payload.model
                            })(getErrorString(err))
                        )
                } else if (payload.engineType === 'ollama') {
                    supervisor.sendProcess(
                        'broker',
                        'engine:action',
                        {
                            engine,
                            action: 'run_model',
                            params: { model: payload.model, stream: false }
                        },
                        failAction('load model', {
                            nodeId: payload.nodeId,
                            engineType: payload.engineType,
                            operation: 'load',
                            modelName: payload.model
                        }),
                        true
                    )
                } else {
                    supervisor.sendProcess(
                        'broker',
                        'engine:action',
                        {
                            engine,
                            action: 'load_model',
                            params: { model: payload.model }
                        },
                        failAction('load model')
                    )
                }
            }
            break
        case 'unloadModel':
            if (payload.model) {
                const unloadParams: JsonObject =
                    payload.engineType === 'ollama'
                        ? { model: payload.model, keep_alive: 0 }
                        : { model: payload.model }
                supervisor.sendProcess(
                    'broker',
                    'engine:action',
                    {
                        engine,
                        action: 'unload_model',
                        params: unloadParams
                    },
                    failAction('unload model')
                )
            }
            break
        default:
            supervisor.reportError(
                `${payload.command} is not supported by nvpair-engine-manager yet.`,
                'warning',
                `engine-cmd:${payload.command}`
            )
    }
}

async function toggleRemoteEngine(
    nodeId: string,
    engine: string,
    engineType: EngineType
): Promise<void> {
    const supervisor = getModularSupervisor()
    const running = getModularBridgeState().isRemoteEngineEnabled(nodeId, engineType)
    await supervisor.toggleEngineRemote(nodeId, engine, engineType, running)
}

/**
 * Dispatch a UI engine command to a remote peer via `nvpair-engine-manager`'s
 * `engine:remote-*` client methods (cluster-scoped mTLS `ec` surface). The
 * supervisor tracks progress until the RPC completes and refreshes peer state.
 */
function routeRemoteEngineCommand(payload: WsInvokeRequest<'engine:command'>): void {
    const supervisor = getModularSupervisor()
    const engine = engineManagerName(payload.engineType)
    const nodeId = payload.nodeId

    const refuseRemote = (detail: string): void => {
        supervisor.reportError(detail, 'warning', `engine-cmd:remote:${payload.command}`)
    }

    switch (payload.command) {
        case 'install':
        case 'installAll':
            void supervisor.installOrUpdateEngineRemote(
                nodeId,
                engine,
                payload.engineType,
                'install',
                true
            )
            break
        case 'update':
            if (!getModularBridgeState().canCheckEngineUpdate(nodeId, payload.engineType)) {
                refuseRemote(
                    'Updating requires a connected, paired node with this engine installed.'
                )
                break
            }
            void supervisor.installOrUpdateEngineRemote(
                nodeId,
                engine,
                payload.engineType,
                'update'
            )
            break
        case 'toggle':
            void toggleRemoteEngine(nodeId, engine, payload.engineType)
            break
        case 'stop':
            void supervisor.toggleEngineRemote(nodeId, engine, payload.engineType, true)
            break
        case 'pullModel':
            if (payload.model) {
                void supervisor.pullModelRemote(nodeId, engine, payload.engineType, payload.model)
            }
            break
        case 'cancelModelPull':
            if (payload.model) {
                void supervisor.cancelModelPull(engine, payload.engineType, payload.model, nodeId)
            }
            break
        case 'uninstall':
            refuseRemote('Engines can only be uninstalled on the local node.')
            break
        case 'deleteModel':
        case 'loadModel':
        case 'unloadModel':
            if (payload.model) {
                const startedAt = Date.now()
                void supervisor
                    .modelActionRemote(
                        nodeId,
                        engine,
                        payload.engineType,
                        payload.model,
                        payload.command
                    )
                    .then(result => {
                        if (payload.command === 'loadModel') {
                            reportLoadStoppedElsewhere(payload, startedAt, result)
                        }
                    })
            }
            break
        default:
            supervisor.reportError(
                `${payload.command} is not supported on remote nodes.`,
                'warning',
                `engine-cmd:remote:${payload.command}`
            )
    }
}

async function handleEngineCommand(payload?: WsInvokeRequest<'engine:command'>): Promise<null> {
    if (!payload) return null
    const supervisor = getModularSupervisor()

    // "Load" loads a model into the engine's memory/VRAM — never proxy routing.
    // Proxy node selection is owned by the backend nvpair-job-scheduler (it drives
    // node/set-priority via the broker); PAIR UI never pins node/select, and a user
    // clicking "Load" must not pin a route. Ollama loads via its `run_model` HTTP
    // action; LM Studio and llama.cpp use their manifest `load_model` actions.

    // Remote peers: `nvpair-engine-manager` exposes `engine:remote-*` client methods
    // (cluster mTLS `ec` surface) for lifecycle and model operations.
    // Local-only ops are refused in {@link routeRemoteEngineCommand}.
    noteStopRequest(payload)
    const selfId = getModularBridgeState().getSelfId()
    if (selfId && payload.nodeId && payload.nodeId !== selfId) {
        if (supervisor.hasProcess('broker')) {
            routeRemoteEngineCommand(payload)
            return null
        }
        supervisor.reportError(
            `${payload.command} is not available until the modular backend is running.`,
            'warning',
            `engine-cmd:${payload.command}`,
            {
                nodeId: payload.nodeId,
                engineType: payload.engineType,
                modelName: payload.model
            }
        )
        return null
    }

    // Lifecycle + model management is the local engine-manager's job, reached
    // through the broker's `engine:*` relay (the broker supervises it).
    if (supervisor.hasProcess('broker')) {
        routeEngineManagerCommand(payload)
        return null
    }

    supervisor.reportError(
        `${payload.command} is not available until the modular backend is running.`,
        'warning',
        `engine-cmd:${payload.command}`,
        {
            nodeId: payload.nodeId,
            engineType: payload.engineType,
            modelName: payload.model
        }
    )
    return null
}

async function handleClusterGetInitial(): Promise<ClusterInitialSnapshot> {
    const identity = await getClusterIdentity()
    const members = await getClusterMembers()
    // node-settings owns cluster_friendly_name; the cluster-manager identity does
    // not carry it. Hydrate it here so a cold-start snapshot includes the name.
    const clusterFriendlyName = await nodeSettingString('settings/get-cluster-friendly-name')
    return {
        info: {
            clusterId: identity.clusterId || null,
            isClustered: identity.clusterId !== '',
            clusterFriendlyName
        },
        identity,
        members,
        // The cluster-manager has no list-pending-invites RPC; main accumulates
        // inbound invites from the `cluster:invite-received` push and prunes them
        // as they resolve, so hydrate the snapshot from that authoritative set.
        pendingInvites: getModularBridgeState().getPendingInvites()
    }
}

async function handleErrorsGetInitial(): Promise<ServiceError[]> {
    const supervisor = getModularSupervisor()
    if (supervisor.hasProcess('broker')) {
        try {
            const result = await supervisor.callProcess('broker', 'errors:get-initial')
            // Drop per-node upstream-unreachable warnings here too so the initial
            // snapshot never shows them. The state fallback below already stored
            // only the filtered list, so it needs no extra filtering.
            return parseServiceErrors(result ?? null).filter(
                error => !isUpstreamUnreachableError(error)
            )
        } catch {
            return getModularBridgeState().getErrors()
        }
    }
    return getModularBridgeState().getErrors()
}

/**
 * Fetch the authoritative workload baseline from the broker's durable store
 * (`workloads:get-initial`, added this sync) and seed the bridge catalog with
 * it, mirroring {@link handleErrorsGetInitial}. Falls back to the in-memory map
 * on failure or before the broker is up. Shared by the renderer store and the
 * CLI `workloads list`.
 */
async function handleWorkloadsGetInitial(): Promise<WsInvokeResponse<'workloads:get-initial'>> {
    const supervisor = getModularSupervisor()
    const state = getModularBridgeState()
    if (supervisor.hasProcess('broker')) {
        try {
            const result = await supervisor.callProcess('broker', 'workloads:get-initial')
            return state.seedWorkloads(parseWorkloadsInitial(result ?? null))
        } catch {
            return state.getWorkloads()
        }
    }
    return state.getWorkloads()
}

function handleErrorsClear(id: string): null {
    getModularSupervisor().clearError(id)
    return null
}

async function handleClusterInviteNode(
    payload?: WsInvokeRequest<'cluster:invite-node'>
): Promise<Invite> {
    if (!payload) return emptyInvite()

    // cluster-manager auto-founds a solo cluster on the first invite while
    // unclustered (under inviteMu, with invite-created provenance). Do not
    // pre-call cluster:create here: parallel Invites used to race concurrent
    // creates, and an explicit create clears invite-created so the backend
    // would not dissolve a failed throwaway solo.
    //
    // The renderer never knows the backend pairing port. The cluster-manager's
    // EAP-NOOB pairing server listens on MODULAR_CLUSTER_MANAGER_PORT; inject it
    // here at the backend boundary. See the current client-side responsibilities
    // in docs/services-parity.md.
    return parseInvite(
        await callCluster(
            'cluster:invite-node',
            {
                address: payload.ipAddress,
                port: MODULAR_CLUSTER_MANAGER_PORT
            },
            CLUSTER_PAIRING_CALL_TIMEOUT_MS
        )
    )
}

/**
 * Called by the UI when an outbound pairing reaches a terminal non-paired state
 * (declined / expired / failed / abandoned). Historically dissolved a desktop-
 * marked throwaway solo created via pre-invite cluster:create. Founding now
 * lives entirely in cluster-manager with invite-created provenance, which
 * dissolves itself on terminal outbound invites; this handler is a no-op unless
 * a legacy in-memory mark is still set.
 */
async function handleClusterAbandonIfSolo(): Promise<null> {
    const supervisor = getModularSupervisor()
    if (!supervisor.isAutoCreatedSoloForInvite()) return null

    const members = await getClusterMembers()
    const selfId = getModularBridgeState().getSelfId()
    // Self is keyed by nodeUuid; `id` is the hostname (display only).
    const hasPeer = members.some(m => m.state === 'member' && m.nodeUuid !== selfId)
    if (hasPeer) {
        supervisor.clearAutoCreatedSoloForInvite()
        return null
    }

    // Undo the throwaway solo cluster via the same canonical self-departure as a
    // user leave: `cluster:leave` resets the cluster-manager to unclustered and
    // emits `cluster:identity-changed` (empty) + `nodes:changed` (empty), which
    // the supervisor consumes to persist "unclustered" and collapse the UI.
    supervisor.clearAutoCreatedSoloForInvite()
    await callCluster('cluster:leave', {})
    return null
}

async function handleClusterInviteStatus(
    payload?: WsInvokeRequest<'cluster:invite-status'>
): Promise<Invite> {
    if (!payload) return emptyInvite()
    return parseInvite(await callCluster('cluster:invite-status', { inviteId: payload.inviteId }))
}

async function handleClusterRespondToInvite(
    payload?: WsInvokeRequest<'cluster:respond-to-invite'>
): Promise<Invite> {
    if (!payload) return emptyInvite()
    const params: JsonObject = { inviteId: payload.inviteId, accept: payload.accept }
    if (payload.pin !== undefined) params.pin = payload.pin
    const result = parseInvite(
        await callCluster('cluster:respond-to-invite', params, CLUSTER_PAIRING_CALL_TIMEOUT_MS)
    )
    getModularBridgeState().reconcilePendingInvite(result)
    return result
}

/**
 * Abort a still-pending outbound invite this node originated. Relays to the
 * cluster-manager, which evicts its EAP-NOOB Server session (invalidating the
 * PIN so a later Completion is rejected) and best-effort signals the joiner to
 * drop its pending-inbound invite. Returns the updated `Invite` (`canceled`).
 * Prunes any matching entry from the authoritative set for good measure — the
 * outbound invite lives in the renderer pairing hook, so this is normally a
 * no-op, but it keeps a stray copy from lingering.
 */
async function handleClusterCancelInvite(
    payload?: WsInvokeRequest<'cluster:cancel-invite'>
): Promise<Invite> {
    if (!payload) return emptyInvite()
    const result = parseInvite(
        await callCluster(
            'cluster:cancel-invite',
            { inviteId: payload.inviteId },
            CLUSTER_PAIRING_CALL_TIMEOUT_MS
        )
    )
    getModularBridgeState().prunePendingInvite(payload.inviteId)
    return result
}

async function handleNodeRemoveMember(
    payload?: WsInvokeRequest<'nodes:remove-member'>
): Promise<WsInvokeResponse<'nodes:remove-member'>> {
    if (!payload) return { nodeId: '', removed: false }
    const supervisor = getModularSupervisor()
    const state = getModularBridgeState()
    const selfId = state.getSelfId()
    const isSelfLeave = selfId !== null && payload.nodeId === selfId

    // The broker resolves this node key to its manual entry, if any. Keeping it
    // separate from the worker's entry ID prevents a matching user-supplied name
    // from selecting a different configuration for removal.
    supervisor.callProcess('broker', 'node/remove', { nodeId: payload.nodeId }).catch(() => {})

    if (isSelfLeave) {
        // Self-departure is `cluster:leave`, not `nodes:remove` (the cluster-manager
        // now rejects a self-targeted `nodes:remove`). `cluster:leave` announces a
        // signed self-tombstone to peers, drops every pin/member, resets to
        // unclustered, then emits `cluster:identity-changed` (empty clusterId) and
        // `nodes:changed` (empty) — both already consumed by the supervisor, which
        // persists "unclustered" to node-settings and collapses the UI. No manual
        // identity clear / roster push needed.
        supervisor.clearAutoCreatedSoloForInvite()
        const leaveResult = objectValue(await callCluster('cluster:leave', {}))
        return { nodeId: payload.nodeId, removed: booleanValue(leaveResult?.left) }
    }

    // Peer removal: revoke the peer's membership + pinned trust.
    const result = objectValue(await callCluster('nodes:remove', { nodeId: payload.nodeId }))
    return {
        nodeId: stringValue(result?.nodeId) || payload.nodeId,
        removed: booleanValue(result?.removed)
    }
}

const EMPTY_SERVICE_BRIDGE_HANDLERS: BridgeHandlerMap = {
    'app:get-initial': async () => ({
        connected: getModularSupervisor().ready,
        selfId: await handleGetSelfId()
    }),

    'nodes:get-initial': () => getModularBridgeState().getNodesInitial(),
    'nodes:remove-member': payload => handleNodeRemoveMember(payload),

    'discovery:get-nodes': () => getModularBridgeState().getAvailableNodes(),

    'cluster:get-initial': () => handleClusterGetInitial(),
    'cluster:invite-node': payload => handleClusterInviteNode(payload),
    'cluster:invite-status': payload => handleClusterInviteStatus(payload),
    'cluster:respond-to-invite': payload => handleClusterRespondToInvite(payload),
    'cluster:cancel-invite': payload => handleClusterCancelInvite(payload),
    'cluster:abandon-if-solo': () => handleClusterAbandonIfSolo(),

    // Cluster model aliases ride the broker's verbatim `settings/` relay to
    // nvpair-node-settings. A failed read is deliberately not swallowed (like
    // nodeSettingString does): the alias editor saves the whole list, so an
    // editor that rendered "no aliases" for "cannot read" would be one Save
    // away from erasing a working alias set. The rejection surfaces as an
    // error banner over a closed editor instead.
    'cluster:get-model-aliases': async () => {
        const result = await getModularSupervisor().callProcess(
            'broker',
            'settings/get-cluster-model-aliases'
        )
        return parseModelAliasesFromWire(objectValue(result)?.aliases)
    },
    // A node's alias document, written from here — this computer's own included.
    // Which machine's document it is stays the broker's business: it holds this
    // node's cluster id, so it applies it locally or carries it to the owning
    // node, and a client that had to decide would eventually get it wrong. A node
    // that refuses answers in its own words and those reach the operator
    // untouched, because a sentence from the machine that owns the list is the
    // one worth reading.
    'cluster:set-node-model-aliases': async payload => {
        // Two refusals before a document is replaced, and both are about blast
        // radius: a whole configuration overwritten needs a named destination,
        // and a list that is a list at all. Saving replaces the whole document
        // wherever it lands, so an absent list is never read as "none" — only an
        // explicit [] says that, and it comes from the editor. The settings
        // service checks the same rows again on the document it stores, so a
        // half-typed draft costs a banner here instead of a broken document
        // travelling to another computer and being announced from there.
        const target = payload?.nodeId.trim() ?? ''
        const aliases = payload?.aliases
        if (target === '') {
            throw new Error('A destination node is required.')
        }
        if (!aliases || !Array.isArray(aliases)) {
            throw new Error(
                'A complete alias list is required; an empty list clears the node’s aliases.'
            )
        }
        const invalid = validateModelAliases(aliases)
        if (invalid) throw new Error(invalid)
        await getModularSupervisor().callProcess('broker', 'settings/set-node-model-aliases', {
            nodeId: target,
            aliases: toModelAliasesWire(aliases)
        })
        return null
    },
    // The cluster alias view: what this node's router actually routes by,
    // including names written on other machines. Read-only by construction —
    // the merged answer lives in the proxy child, so there is no settings
    // document this could be saved back through. A failed read stays a
    // rejection; the card renders it as "unknown", never as an empty cluster.
    'cluster:get-router-aliases': async () => {
        const result = await getModularSupervisor().callProcess('broker', 'router/get-aliases')
        return parseClusterModelAliasView(objectValue(result)?.aliases)
    },

    // Cluster routing endpoint. The read of the bound state relays the proxy's
    // live listener; the config write now reaches a service too.
    // `set` applies to the running services through the proxy's process-scoped
    // `router/set-enabled` and persists what the services
    // accepted; a refused apply persists nothing and rejects with the child's
    // message, so a port nobody binds snaps back in the editor instead of
    // sitting there looking applied. Only the bridge's own checks answer from
    // `ui-config.json` without a service call: an unbindable port, and no
    // broker running, which stores the preference for the next start — the
    // argv channel still carries that spawn-time initial
    // condition. Deliberately no `callCluster`: that helper is scoped to
    // cluster-manager methods, and the endpoint lives in the proxy, so this
    // write rides the broker's process-scoped relay like the `router/status`
    // read below.
    'cluster:get-router-config': () => getClusterRouterConfig(),
    'cluster:set-router-config': payload => applyClusterRouterConfig(payload ?? {}),
    // The endpoint's bound state is reported, not echoed from that preference:
    // the proxy answers from its live listener, "no proxy to ask" arrives as
    // `{running:false,port:0}`, and a call that fails stays a rejection. Answering
    // from configuration would list a port somebody else already holds as an
    // endpoint.
    'cluster:get-router-status': async () =>
        parseClusterRouterStatus(
            await getModularSupervisor().callProcess('broker', 'router/status')
        ),

    'engines:get-initial': () => getModularBridgeState().getEngineInitialState(),
    'engines:dismiss-update-notice': async payload => {
        if (!payload?.nodeId || !payload.latestVersion)
            throw new Error('An engine update notice is required.')
        const state = getModularBridgeState()
        const local = payload.nodeId === state.getSelfId()
        if (!local && !state.getClusterPeerIds().has(payload.nodeId)) {
            throw new Error('The node offering this update is no longer in the cluster.')
        }
        const target = {
            engine: engineManagerName(payload.engineType),
            latestVersion: payload.latestVersion
        }
        const supervisor = getModularSupervisor()
        if (local) {
            await supervisor.callProcess('broker', 'engine:dismiss-update-notice', target)
        } else {
            await supervisor.callProcess('broker', 'engine:remote-dismiss-update-notice', {
                ...target,
                node: payload.nodeId
            })
        }
        return null
    },
    'engines:get-settings': async payload =>
        parseEngineSettings(
            await getModularSupervisor().callProcess(
                'broker',
                'engine:get-settings',
                payload ? { ...payload } : undefined
            )
        ),
    'engines:preview-settings': async payload =>
        parseEngineSettingsPreview(
            await getModularSupervisor().callProcess(
                'broker',
                'engine:preview-settings',
                payload ? { ...payload, settings: { ...payload.settings } } : undefined
            )
        ),
    'engines:apply-settings': async payload =>
        parseEngineSettingsReceipt(
            await getModularSupervisor().callProcess(
                'broker',
                'engine:apply-settings',
                payload ? { ...payload, settings: { ...payload.settings } } : undefined,
                MODULAR_ENGINE_LIFECYCLE_CALL_TIMEOUT_MS
            )
        ),
    'engine:command': payload => handleEngineCommand(payload),
    'engine:search-hub': payload =>
        payload
            ? getEngineHubModels(payload.engineType, payload.nodeId, payload.query)
            : { models: [], searchable: false },

    'errors:get-initial': () => handleErrorsGetInitial(),
    'errors:clear': payload => (payload ? handleErrorsClear(payload) : null),

    'workloads:get-initial': () => handleWorkloadsGetInitial()
}

export function handleServiceBridgeInvoke<C extends WsInvokeChannel>(
    channel: C,
    payload: WsInvokeRequest<C>
): Promise<WsInvokeResponse<C>> {
    return Promise.resolve(EMPTY_SERVICE_BRIDGE_HANDLERS[channel](payload))
}
