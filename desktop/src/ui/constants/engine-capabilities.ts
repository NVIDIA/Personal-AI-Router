// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { EngineType } from '@/shared/types/engines'
import type { EngineCaps } from '@/ui/types/engine-manifest'

export const EngineCapabilities: Record<EngineType, EngineCaps> = {
    ollama: {
        // Ollama has no model keep-alive/expiry UI; unload uses unload_model
        // (POST /api/generate with keep_alive: 0). See docs/services-parity.md#models.
        hasExpiry: false,
        // Ollama unloads via POST /api/generate with keep_alive: 0 (unload_model).
        hasEject: true,
        hasInstall: ['win32', 'darwin', 'linux'],
        hasEnginePort: true,
        hasInstallPath: false,
        hasProxyWebUI: false,
        hasPreferredNode: false,
        hasCrashAlert: false,
        hasModelSearchOnlyWhenRunning: true,
        hasDeleteModel: true,
        // A Load runs the model inside the server Ollama already has.
        loadRestartsEngine: false,
        // Ollama runs with nothing loaded, so it is never waiting on a choice.
        startsAwaitingModel: false,
        engineHub: { label: 'Ollama', url: 'https://ollama.com/library' }
    },
    'lm-studio': {
        hasExpiry: false,
        // LM Studio's `unload_model` action (`lms unload`) is a real eject
        // path. The backend reports which models are loaded in memory, so
        // ModelRow.tsx offers Eject only for a model whose `status` is
        // `'loaded'`.
        hasEject: true,
        hasInstall: ['win32', 'darwin', 'linux'],
        hasEnginePort: true,
        hasInstallPath: false,
        hasProxyWebUI: false,
        hasPreferredNode: false,
        hasCrashAlert: false,
        hasModelSearchOnlyWhenRunning: true,
        hasDeleteModel: true,
        // LM Studio answers /v1/models from an index it builds at startup and
        // exposes no rescan, so nvpair-engine-manager's delete_model restarts the
        // server. Deleting therefore interrupts inference and needs a warning.
        restartsOnModelDelete: true,
        // `load_model` loads into the running server; only deleting restarts it.
        loadRestartsEngine: false,
        // LM Studio serves an empty model list rather than waiting on a choice.
        startsAwaitingModel: false,
        engineHub: { label: 'LM Studio', url: 'https://lmstudio.ai/models' }
    },
    'llama-cpp': {
        hasExpiry: false,
        hasEject: true,
        hasInstall: ['win32', 'darwin', 'linux'],
        hasEnginePort: true,
        hasInstallPath: false,
        hasProxyWebUI: false,
        hasPreferredNode: false,
        hasCrashAlert: false,
        hasModelSearchOnlyWhenRunning: true,
        // The router removes cached models in-process via DELETE /models.
        hasDeleteModel: true,
        // Its manifest `load_model` serves the model from the running server.
        loadRestartsEngine: false,
        // llama.cpp runs serving no model, so turning it on never waits on a choice.
        startsAwaitingModel: false,
        engineHub: {
            label: 'llama.cpp',
            url: 'https://huggingface.co/models?library=gguf'
        }
    },
    vllm: {
        hasExpiry: false,
        // vLLM serves one model per process and cannot drop it while running, so
        // Eject stops the engine, which frees all of its GPU memory. Load starts
        // it again on the chosen model.
        hasEject: true,
        // Linux (NVIDIA) and Apple Silicon macOS (vLLM-Metal). vLLM has no
        // native Windows path.
        hasInstall: ['linux', 'darwin'],
        hasEnginePort: true,
        hasInstallPath: false,
        hasProxyWebUI: false,
        hasPreferredNode: false,
        hasCrashAlert: false,
        // Enabled vLLM can browse its disk cache before a serving model is selected.
        hasModelSearchOnlyWhenRunning: false,
        // delete_model removes a model from the shared Hugging Face cache. The
        // loaded model is refused, so Delete is disabled on it until Eject.
        // Deleting the model an ejected or stopped vLLM is set to serve leaves it
        // with no model selected until Load picks one.
        hasDeleteModel: true,
        deleteBlockedWhileLoaded: true,
        // Load writes the model into the launch arguments and restarts vLLM on it.
        loadRestartsEngine: true,
        // `wait_for_model` in its manifest: enabling vLLM with no model selected
        // keeps it enabled but stopped and reports `awaiting-model` until Load
        // picks one, so turning it on offers the picker.
        startsAwaitingModel: true,
        engineHub: {
            label: 'vLLM',
            url: 'https://huggingface.co/models?pipeline_tag=text-generation&library=safetensors&sort=trending'
        }
    },
    strata: {
        hasExpiry: false,
        // Strata serves one model per instance and has no in-process unload, so
        // Eject stops the instance (`strata launch --stop`). Load writes the
        // model into the launch arguments and restarts on it.
        hasEject: true,
        // Detect-only for now: the manifest ships no install block, so PAIR
        // shows Strata only when the user installed it themselves.
        hasInstall: [],
        hasEnginePort: true,
        hasInstallPath: false,
        hasProxyWebUI: false,
        hasPreferredNode: false,
        hasCrashAlert: false,
        // `strata models list` reads the run-config files from disk.
        hasModelSearchOnlyWhenRunning: false,
        // Strata model files live in a user-chosen library folder under tags;
        // there is no managed delete for them yet.
        hasDeleteModel: false,
        loadRestartsEngine: true,
        // Command mode, and its start command names a family and quantization, so
        // a started Strata is already serving a model: it has no manifest
        // `wait_for_model` and never reports `awaiting-model`. Nothing to pick.
        startsAwaitingModel: false,
        engineHub: {
            label: 'Strata',
            url: 'https://github.com/Niko1221/Strata/blob/main/docs/MODELS.md'
        }
    }
}
