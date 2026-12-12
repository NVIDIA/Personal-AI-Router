// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { EngineType, ModelExpiry } from '@/shared/types/engines'

// The engines `nvpair-engine-manager` ships a manifest for, and therefore the
// only ones PAIR can run or route to. PAIR installs only the engines whose
// manifest declares an install step: Strata's does not, so PAIR works with the
// user's own Strata install.
export const EngineTypes = ['ollama', 'lm-studio', 'llama-cpp', 'vllm', 'strata'] as const

// Kept as a distinct export so a future engine can ship behind it rather than
// appearing the moment its type exists.
export const EnabledEngineTypes: EngineType[] = [
    'ollama',
    'lm-studio',
    'llama-cpp',
    'vllm',
    'strata'
]

/**
 * Engines whose model list is read from disk, so it is available while the engine
 * is stopped. For every other engine the list comes from the running engine and is
 * cleared when it stops. Stopped engines keep that inventory internally; the UI
 * exposes model controls only while enabled.
 */
export const EnginesListingModelsWhenStopped: readonly EngineType[] = ['vllm', 'strata']

/**
 * Engines where Load serves a model by restarting the engine on it: one model per
 * process, with no in-process unload. Such a Load runs for minutes, can fail (the
 * model may not fit), and replies only once the new model serves or the previous
 * one is restored, so the app awaits it and attributes a failure to the model row
 * it was started for. Every other engine loads into a process that is already
 * running and needs neither.
 *
 * Both processes key on this list rather than on an engine name: the main
 * process's load path directly, and `EngineCaps.loadRestartsEngine` for the
 * renderer. `tests/modular/load-restarts-engine-capability.test.ts` fails if the
 * two ever disagree.
 */
export const EnginesLoadRestartsEngine: readonly EngineType[] = ['vllm', 'strata']

/**
 * How `nvpair-engine-manager` spells each engine on the wire. This is the
 * single translation table — use `engineManagerName()` and
 * `engineTypeFromManagerName()` rather than re-deriving it from a literal.
 */
export const EngineManagerNames = {
    ollama: 'ollama',
    'lm-studio': 'lmstudio',
    'llama-cpp': 'llamacpp',
    vllm: 'vllm',
    strata: 'strata'
} as const satisfies Record<EngineType, string>

export const EngineSources = ['bundled', 'detected', 'installed'] as const

export const EngineDisplayNames: Record<EngineType, string> = {
    ollama: 'Ollama',
    'lm-studio': 'LM Studio',
    'llama-cpp': 'llama.cpp',
    vllm: 'vLLM',
    strata: 'Strata'
} as const

/** Default docs/install URLs for built-in backends. Single source of truth for UI and adapter buildInfo(). */
export const EngineDefaultLinks: Record<EngineType, { docsUrl: string; installUrl: string }> = {
    ollama: { docsUrl: 'https://docs.ollama.com/', installUrl: 'https://ollama.com/download' },
    'lm-studio': { docsUrl: 'https://lmstudio.ai/docs', installUrl: 'https://lmstudio.ai/' },
    'llama-cpp': {
        docsUrl: 'https://github.com/ggml-org/llama.cpp/tree/master/docs',
        installUrl: 'https://github.com/ggml-org/llama.cpp/releases'
    },
    vllm: {
        docsUrl: 'https://docs.vllm.ai/',
        installUrl: 'https://docs.vllm.ai/en/latest/getting_started/installation.html'
    },
    strata: {
        docsUrl: 'https://github.com/Niko1221/Strata#readme',
        installUrl: 'https://github.com/Niko1221/Strata/releases/latest'
    }
} as const

export const ModelItemStatuses = ['idle', 'loading', 'loaded', 'ejecting', 'pulling'] as const

export const ModelExpiries = ['0', '1s', '10s', '1m', '10m', '-1'] as const

export const ModelExpiryLabels: Record<ModelExpiry, string> = {
    '0': 'Immediately',
    '1s': '1 second',
    '10s': '10 seconds',
    '1m': '1 minute',
    '10m': '10 minutes',
    '-1': 'Never'
} as const

export const EngineProcessStatuses = [
    'running',
    'awaiting-model',
    'stopped',
    'not-installed',
    'installing',
    'uninstalling',
    'starting',
    'stopping',
    'initializing',
    // The node's engine manager does not list the engine because the node
    // cannot run it (vLLM on Windows, Strata on an Intel Mac or on Windows
    // ARM), so it is not shown for that node.
    'unsupported'
] as const

/**
 * Engine progress domain -- delivered from the backend as progress push events.
 * Unified progress channel for all operations: install, pull, load, etc.
 * Keyed by ${nodeId}:${engineType}:${operation}:${model?} for concurrent ops.
 */

export const EngineOperationTypes = [
    'install',
    'uninstall',
    'pull',
    'load',
    'unload',
    'delete'
] as const
