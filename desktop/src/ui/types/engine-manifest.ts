// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

/**
 * Engine manifest -- the single, immutable declaration of what an engine is.
 * Never broadcast over the wire; loaded locally from the engine registry.
 * Replaces BackendManifest, BackendCapabilities, BackendDisplayNames, BackendDefaultLinks.
 */
import type { SupportedPlatform } from '@/shared/types/platform'

export interface EngineHubConfig {
    /** Display label shown in the hub source selector (e.g. 'Ollama'). */
    label: string
    /** Public catalog URL that returns a JSON model list. */
    url: string
}

export interface EngineCaps {
    hasExpiry: boolean
    hasEject: boolean
    /** Platforms where PAIR can auto-install this engine. Empty = no auto-install. */
    hasInstall: SupportedPlatform[]
    /** Whether the engine has its own server port (vs CLI-per-request). */
    hasEnginePort: boolean
    /** Whether the engine requires a user-configured install path. */
    hasInstallPath: boolean
    /** When true, show an "open in browser" button that opens the proxy URL when running. */
    hasProxyWebUI: boolean
    /** When true, show a preferred node picker to pin proxy routing to a specific cluster node. */
    hasPreferredNode: boolean
    /** When true, surface a global error alert when the engine process crashes. */
    hasCrashAlert: boolean
    /** When true, show the model search/pull dropdown only while the engine process is running. */
    hasModelSearchOnlyWhenRunning: boolean
    /** When true, show the Delete action in the model action menu. */
    hasDeleteModel: boolean
    /**
     * When true, Load serves a model by restarting the engine on it (one model
     * per process), so while a Load is in flight the engine passes through
     * stopped and is shown as starting, the app waits on the Load for as long as
     * a switch may take, and the pending Load covers the engine's card too.
     *
     * The engines this is true for are declared once in
     * `EnginesLoadRestartsEngine`, which the main process's load path reads
     * directly; a new engine states it here as well.
     */
    loadRestartsEngine: boolean
    /**
     * When true, the engine can be enabled with no model chosen and reports
     * `awaiting-model` until the user picks one, so turning it on offers the model
     * picker and the model list warns while it waits. An engine that always starts
     * on a model never reports that state and leaves both false.
     */
    startsAwaitingModel: boolean
    /**
     * When true, the engine restarts as part of deleting a model, so Delete asks
     * for confirmation first. The engine manager owns the restart; this flag only
     * tells the UI that deleting has that side effect.
     */
    restartsOnModelDelete?: boolean
    /**
     * When true, the model an engine is serving cannot be deleted, so Delete is
     * disabled for it. An engine that serves one model per process breaks if its
     * model files go, so the backend refuses it and the UI does not offer it.
     */
    deleteBlockedWhileLoaded?: boolean
    /**
     * If the engine has its own public model catalog (e.g. ollama.com), provide the
     * hub config here. Presence doubles as the truthy flag for the hub source selector.
     */
    engineHub?: EngineHubConfig
}
