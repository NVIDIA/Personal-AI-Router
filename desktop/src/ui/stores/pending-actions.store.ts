// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

/**
 * Pending-action store -- optimistic, memory-only UI state.
 *
 * The modular backend gives little or no immediate feedback for engine/model
 * commands (and on remote nodes a real state push can lag far behind the
 * click). This store flips the clicked control into a disabled/"working" state
 * the instant a command is fired so the user gets feedback and cannot double
 * fire the same operation.
 *
 * It ALWAYS yields to backend truth: every entry is cleared the moment a
 * superseding push arrives (`engines:state-changed` / `engines:progress-changed`
 * / `errors:update`) and, for actions the backend emits no signal for today
 * (model load/eject), after a fixed safety-net timeout.
 *
 * When the modular service is stopped (`connectorStatus === 'disconnected'`) no
 * command -- local or remote -- can reach the broker, so `begin` records
 * nothing and any in-flight entries are dropped the instant the connector
 * reports disconnected. Without this a fired command would otherwise sit in the
 * optimistic "working" state until the safety-net timeout even though it can
 * never complete.
 *
 * This is the single sanctioned exception to the "no local loading state" rule:
 * it is centralized here, never scattered across component `useState`, and it is
 * refresh-safe because it is memory only -- a reload simply shows real backend
 * state.
 */
import { create } from 'zustand'
import { MODEL_SWITCH_TIMEOUT_MS } from '@/shared/constants/modular-runtime'
import { EngineCapabilities } from '@/ui/constants/engine-capabilities'
import type { EngineCommandPayload, EngineCommandType } from '@/shared/types/engine-api'
import type { EngineProcessStatus, EngineType } from '@/shared/types/engines'
import type { ServiceStatus } from '@/shared/types/ipc-channels'
import { engineTypeFromManagerName, isEngineType } from '@/shared/utils/engines'
import { errorTargetNode } from '@/shared/utils/remote-engine-error'
import { useEngineStatusStore } from '@/ui/stores/engine-status.store'

/** Re-enable a control after this long if no superseding push ever arrives. */
const PENDING_TIMEOUT_MS = 60_000
/** Keep Ollama Load locked one safety-net interval beyond the longest (31m) backend path. */
const OLLAMA_LOAD_PENDING_TIMEOUT_MS = 32 * 60_000
/**
 * Keep a Load locked as long as the app waits for it. This is the timeout of a
 * Load that restarts the engine on the new model (`loadRestartsEngine`): vLLM and
 * MTPLX both serve one model per process, so loading means restarting on it.
 */
const RESTART_LOAD_PENDING_TIMEOUT_MS = MODEL_SWITCH_TIMEOUT_MS
/**
 * Safety net for a delete on an engine that has to change itself to remove a
 * model, rather than just losing a file: one that restarts to pick the deletion
 * up (`EngineCaps.restartsOnModelDelete` / the manifest's `restart_after`, LM
 * Studio) and one that quits first and stays down
 * (`EngineCaps.stopsEngineBeforeDelete` / `stop_before`, MTPLX). Neither replies
 * until that is done — LM Studio bounces the server and passes its readiness
 * probe again, `ready.timeout_s` alone being 60s, and MTPLX spends its stop
 * grace plus the 15s it waits for the port to go quiet
 * (`stopBeforeQuietBound`, `actions.go`) before it removes anything. The default
 * net would expire mid-flight and drop the spinner while the operation is still
 * running, and a row that re-enables Delete there hands back a destructive
 * control to fire again. Keep this above
 * `MODULAR_MODEL_ACTION_TIMEOUT_MS` (120s) so the real
 * result, success or failure, always wins the race against the net.
 */
const DELETE_ENGINE_CHANGE_TIMEOUT_MS = 180_000
/** How often the sweep drops expired entries. */
const SWEEP_INTERVAL_MS = 1_000

/** Commands that flip an engine's lifecycle -- only one at a time per engine. */
const LIFECYCLE_COMMANDS: ReadonlySet<EngineCommandType> = new Set<EngineCommandType>([
    'toggle',
    'stop',
    'install',
    'uninstall',
    'update'
])

/** Commands that act on a single named model. */
const MODEL_COMMANDS: ReadonlySet<EngineCommandType> = new Set<EngineCommandType>([
    'pullModel',
    'loadModel',
    'unloadModel',
    'deleteModel'
])

/**
 * Operations this store covers. Applying engine settings travels its own
 * `engines:apply-settings` channel rather than `engine:command`, but it needs
 * the same cover between the click and the backend's first push, so it is
 * tracked here instead of growing a second optimistic mechanism.
 */
type PendingOperation = EngineCommandType | 'applySettings'

/**
 * Read a stored operation back as an engine command. A settings apply keeps its
 * own key and is read through `isSettingsPending`, so it can never appear under
 * a lifecycle or model key.
 */
function asCommand(action: PendingOperation | undefined): EngineCommandType | undefined {
    return action === undefined || action === 'applySettings' ? undefined : action
}

interface PendingAction {
    nodeId: string
    engineType: EngineType
    action: PendingOperation
    model?: string
    requestId?: string
    /**
     * Engine process status captured when a lifecycle command fired. The entry
     * clears on the first `engines:state-changed` whose status differs from
     * this, i.e. the backend acknowledged the transition.
     */
    baselineStatus?: EngineProcessStatus
    expiresAt: number
}

/**
 * How long the safety net waits for a command before re-enabling its control.
 * Slow Ollama loads and engine-changing Loads or deletes outlast the default net;
 * every other command keeps 60 seconds. A delete is graded by how the engine
 * reacts to it, not by which engine it is: the two delete flags name the two
 * ways an engine changes to lose a model, and no manifest declares both.
 */
function timeoutFor(command: EngineCommandType, engineType: EngineType): number {
    if (command === 'loadModel' && engineType === 'ollama') {
        return OLLAMA_LOAD_PENDING_TIMEOUT_MS
    }
    if (command === 'loadModel' && EngineCapabilities[engineType]?.loadRestartsEngine) {
        return RESTART_LOAD_PENDING_TIMEOUT_MS
    }
    if (
        command === 'deleteModel' &&
        (EngineCapabilities[engineType]?.restartsOnModelDelete ||
            EngineCapabilities[engineType]?.stopsEngineBeforeDelete)
    ) {
        return DELETE_ENGINE_CHANGE_TIMEOUT_MS
    }
    return PENDING_TIMEOUT_MS
}

function lifecycleKey(nodeId: string, engineType: EngineType): string {
    return `${nodeId}:${engineType}:lifecycle`
}

function modelKey(nodeId: string, engineType: EngineType, model: string): string {
    return `${nodeId}:${engineType}:model:${model}`
}

/** The pending entries without the engine's model Loads on that node. */
function withoutPendingLoads(
    pending: Map<string, PendingAction>,
    nodeId: string,
    engineType: EngineType
): Map<string, PendingAction> {
    const prefix = `${nodeId}:${engineType}:model:`
    const next = new Map(pending)
    for (const [key, p] of pending) {
        if (key.startsWith(prefix) && p.action === 'loadModel') next.delete(key)
    }
    return next
}

function settingsKey(nodeId: string, engineType: EngineType): string {
    return `${nodeId}:${engineType}:settings`
}

interface PendingActionsState {
    pending: Map<string, PendingAction>
    /** Record an optimistic pending entry for a fired command. No-op for non-lifecycle/non-model commands. */
    begin(payload: EngineCommandPayload): void
    /**
     * The pending lifecycle action for an engine, or undefined when none is in
     * flight. A Load on an engine whose Load restarts it (`loadRestartsEngine`)
     * counts, as `loadModel`.
     */
    getLifecyclePending(nodeId: string, engineType: EngineType): EngineCommandType | undefined
    /** The pending action for a specific model, or undefined when none is in flight. */
    getModelPending(
        nodeId: string,
        engineType: EngineType,
        model: string
    ): EngineCommandType | undefined
    /**
     * Cover an engine settings apply from the click until the backend's first
     * snapshot for it. From there `snapshot.phase === 'applying'` is authoritative,
     * so this entry only has to outlast one round trip.
     */
    beginSettings(nodeId: string, engineType: EngineType, requestId: string): void
    /** Release the cover when validation refuses the change before it is sent. */
    endSettings(nodeId: string, engineType: EngineType, requestId: string): void
    /** Whether a settings apply is in flight and not yet reflected in a snapshot. */
    isSettingsPending(nodeId: string, engineType: EngineType): boolean
    initialize(): void
    cleanup(): void
}

let unsubs: Array<() => void> = []
let sweepTimer: ReturnType<typeof setInterval> | null = null

/**
 * Last-known modular connector status. The store only initializes on connect,
 * so `'connected'` is the correct optimistic default until the first
 * `service:get-status` / `service:status` corrects it.
 */
let connectorStatus: ServiceStatus['connectorStatus'] = 'connected'

export const usePendingActionsStore = create<PendingActionsState>((set, get) => ({
    pending: new Map(),

    begin: payload => {
        // With the modular service stopped, no engine command (local or remote)
        // can reach the broker, so recording an optimistic entry would only spin
        // the control until the safety-net timeout. The main process still
        // reports the "not available" warning.
        if (connectorStatus === 'disconnected') return

        const { command, engineType, nodeId, model } = payload
        const expiresAt = Date.now() + timeoutFor(command, engineType)

        // On an engine whose Load starts it, a Stop or Eject ends a Load still in
        // flight. The engine-manager replies that it was stopped, which clears
        // nothing here, so the stop itself ends the pending Load.
        const current =
            (command === 'stop' || command === 'unloadModel') &&
            EngineCapabilities[engineType]?.loadRestartsEngine
                ? withoutPendingLoads(get().pending, nodeId, engineType)
                : get().pending

        if (LIFECYCLE_COMMANDS.has(command)) {
            const baselineStatus = useEngineStatusStore
                .getState()
                .getStatus(nodeId, engineType).processStatus
            const next = new Map(current)
            next.set(lifecycleKey(nodeId, engineType), {
                nodeId,
                engineType,
                action: command,
                baselineStatus,
                expiresAt
            })
            set({ pending: next })
            return
        }

        if (MODEL_COMMANDS.has(command) && model) {
            const next = new Map(current)
            next.set(modelKey(nodeId, engineType, model), {
                nodeId,
                engineType,
                action: command,
                model,
                expiresAt
            })
            set({ pending: next })
            return
        }
        if (current !== get().pending) set({ pending: current })
    },

    getLifecyclePending: (nodeId, engineType) => {
        const lifecycle = asCommand(get().pending.get(lifecycleKey(nodeId, engineType))?.action)
        if (lifecycle || !EngineCapabilities[engineType]?.loadRestartsEngine) return lifecycle
        // A Load on an engine that restarts to serve the model is a lifecycle
        // change too: one entry, the model row's, covers both the row and the
        // engine, cleared by the same backend truth and timeout.
        const prefix = `${nodeId}:${engineType}:model:`
        for (const [key, p] of get().pending) {
            if (key.startsWith(prefix) && p.action === 'loadModel') return 'loadModel'
        }
        return undefined
    },

    getModelPending: (nodeId, engineType, model) =>
        asCommand(get().pending.get(modelKey(nodeId, engineType, model))?.action),

    beginSettings: (nodeId, engineType, requestId) => {
        if (connectorStatus === 'disconnected') return
        const next = new Map(get().pending)
        next.set(settingsKey(nodeId, engineType), {
            nodeId,
            engineType,
            action: 'applySettings',
            requestId,
            expiresAt: Date.now() + PENDING_TIMEOUT_MS
        })
        set({ pending: next })
    },

    endSettings: (nodeId, engineType, requestId) => {
        const key = settingsKey(nodeId, engineType)
        if (get().pending.get(key)?.requestId !== requestId) return
        const next = new Map(get().pending)
        next.delete(key)
        set({ pending: next })
    },

    isSettingsPending: (nodeId, engineType) => get().pending.has(settingsKey(nodeId, engineType)),

    initialize: () => {
        // Guard against double-subscribe: initialize() runs on connect and again
        // after a leave-cluster refresh without an intervening cleanup().
        if (sweepTimer !== null) return

        const clearKeys = (keys: string[]): void => {
            if (keys.length === 0) return
            const current = get().pending
            let next: Map<string, PendingAction> | null = null
            for (const key of keys) {
                if (current.has(key)) {
                    if (!next) next = new Map(current)
                    next.delete(key)
                }
            }
            if (next) set({ pending: next })
        }

        if (window.pairApi) {
            unsubs.push(
                window.pairApi.engines.onStateChanged(patch => {
                    // Lifecycle: clear once the backend reports a status that
                    // differs from the one captured when the command fired.
                    if (patch.status) {
                        const key = lifecycleKey(patch.nodeId, patch.engineType)
                        const entry = get().pending.get(key)
                        if (entry && patch.status.processStatus !== entry.baselineStatus) {
                            clearKeys([key])
                        }
                    }
                    // Model patches resolve delete (model gone), pull (model now
                    // present), and — since the backend stamps `ModelItem.status`
                    // — load (now `'loaded'`) and eject (present but no longer
                    // `'loaded'`), so the optimistic entry clears on real backend
                    // truth instead of the safety-net timeout.
                    if (patch.models) {
                        const statuses = new Map(patch.models.models.map(m => [m.name, m.status]))
                        const prefix = `${patch.nodeId}:${patch.engineType}:model:`
                        const toClear: string[] = []
                        for (const [key, p] of get().pending) {
                            if (!key.startsWith(prefix) || !p.model) continue
                            const present = statuses.has(p.model)
                            const loaded = statuses.get(p.model) === 'loaded'
                            if (p.action === 'deleteModel' && !present) {
                                toClear.push(key)
                            } else if (p.action === 'pullModel' && present) {
                                toClear.push(key)
                            } else if (p.action === 'loadModel' && loaded) {
                                toClear.push(key)
                            } else if (p.action === 'unloadModel' && present && !loaded) {
                                toClear.push(key)
                            }
                        }
                        clearKeys(toClear)
                    }
                }),
                window.pairApi.engines.onProgress(progress => {
                    // Any real progress event for a model supersedes the optimistic
                    // entry -- the progress store now owns the visual.
                    if (!progress.model) return
                    clearKeys([modelKey(progress.nodeId, progress.engineType, progress.model)])
                }),
                window.pairApi.engines.onSettingsChanged(snapshot => {
                    // The snapshot's own phase takes over from here.
                    const engineType = engineTypeFromManagerName(snapshot.engine)
                    if (!engineType) return
                    const key = settingsKey(snapshot.nodeId, engineType)
                    if (get().pending.get(key)?.requestId === snapshot.requestId) clearKeys([key])
                }),
                window.pairApi.errors.onUpdate(errors => {
                    const toClear: string[] = []
                    for (const e of errors) {
                        const target = errorTargetNode(e)
                        if (!target || !isEngineType(e.engineType)) continue
                        toClear.push(
                            e.modelName
                                ? modelKey(target, e.engineType, e.modelName)
                                : lifecycleKey(target, e.engineType)
                        )
                    }
                    clearKeys(toClear)
                })
            )
        }

        // Track the modular connector so `begin` can refuse optimism while the
        // service is stopped, and so any entry still in flight is dropped the
        // instant the broker goes down (e.g. an unexpected crash). Seed the
        // cache once, then follow live `service:status` pushes.
        if (window.windowApi?.service) {
            window.windowApi.service
                .getStatus()
                .then(status => {
                    connectorStatus = status.connectorStatus
                })
                .catch(() => {})
            unsubs.push(
                window.windowApi.service.onStatusChanged(status => {
                    connectorStatus = status.connectorStatus
                    if (status.connectorStatus === 'disconnected' && get().pending.size > 0) {
                        set({ pending: new Map() })
                    }
                })
            )
        }

        sweepTimer = setInterval(() => {
            const now = Date.now()
            const toClear: string[] = []
            for (const [key, p] of get().pending) {
                if (now >= p.expiresAt) toClear.push(key)
            }
            clearKeys(toClear)
        }, SWEEP_INTERVAL_MS)
    },

    cleanup: () => {
        unsubs.forEach(u => u())
        unsubs = []
        if (sweepTimer !== null) {
            clearInterval(sweepTimer)
            sweepTimer = null
        }
        if (get().pending.size > 0) set({ pending: new Map() })
    }
}))
