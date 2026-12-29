// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest'
import {
    EnabledEngineTypes,
    EngineDefaultLinks,
    EngineDisplayNames,
    EngineManagerNames,
    EngineTypes
} from '@/shared/constants/engines'
import { engineManagerName, engineTypeFromManagerName, isEngineType } from '@/shared/utils/engines'
import { EngineCapabilities } from '@/ui/constants/engine-capabilities'
import { getWelcomeEngineCandidates, WELCOME_ENGINE_DEFAULT_SELECTED } from '@/ui/constants/welcome'
import { gatewayEndpointDisplayUrl } from '@/ui/utils/gateway-inference-paths'

describe('engine identity', () => {
    it('enables llama.cpp workflows on every platform', () => {
        expect(EngineTypes).toEqual(['ollama', 'lm-studio', 'llama-cpp', 'vllm', 'basalt-ampere'])
        expect(EnabledEngineTypes).toEqual([
            'ollama',
            'lm-studio',
            'llama-cpp',
            'vllm',
            'basalt-ampere'
        ])
        expect(getWelcomeEngineCandidates('Windows')).toContain('llama-cpp')
        expect(getWelcomeEngineCandidates('MacOS')).toContain('llama-cpp')
        expect(getWelcomeEngineCandidates('Linux')).toContain('llama-cpp')
    })

    it('preselects every installable engine during onboarding', () => {
        expect(WELCOME_ENGINE_DEFAULT_SELECTED).toEqual({
            ollama: true,
            'lm-studio': true,
            'llama-cpp': true,
            vllm: true,
            'basalt-ampere': false
        })
    })

    it('offers vLLM on Linux and macOS, not Windows', () => {
        expect(getWelcomeEngineCandidates('Linux')).toContain('vllm')
        expect(getWelcomeEngineCandidates('Windows')).not.toContain('vllm')
        expect(getWelcomeEngineCandidates('MacOS')).toContain('vllm')
    })

    it('maps vLLM to its engine-manager wire id and one-model-per-process capabilities', () => {
        expect(EngineManagerNames.vllm).toBe('vllm')
        expect(engineManagerName('vllm')).toBe('vllm')
        expect(engineTypeFromManagerName('vllm')).toBe('vllm')
        expect(isEngineType('vllm')).toBe(true)
        expect(EngineDisplayNames.vllm).toBe('vLLM')
        // vLLM cannot unload a model while running, so Eject stops the engine; it
        // downloads from and deletes in the Hugging Face cache, except the model it
        // is serving, and its model list is on disk, so it works while stopped.
        expect(EngineCapabilities.vllm).toMatchObject({
            hasEject: true,
            hasModelSearchOnlyWhenRunning: false,
            hasDeleteModel: true,
            deleteBlockedWhileLoaded: true,
            hasInstall: ['linux', 'darwin'],
            hasEnginePort: true,
            engineHub: { label: 'vLLM' }
        })
    })

    it('maps the desktop id to the sole engine-manager wire id', () => {
        expect(EngineManagerNames['llama-cpp']).toBe('llamacpp')
        expect(engineManagerName('llama-cpp')).toBe('llamacpp')
        expect(engineTypeFromManagerName('llamacpp')).toBe('llama-cpp')
        expect(isEngineType('llama-cpp')).toBe(true)
    })

    it('maps Basalt-Ampere to its wire id and detected-only capabilities', () => {
        expect(EngineManagerNames['basalt-ampere']).toBe('basaltampere')
        expect(engineManagerName('basalt-ampere')).toBe('basaltampere')
        expect(engineTypeFromManagerName('basaltampere')).toBe('basalt-ampere')
        expect(isEngineType('basalt-ampere')).toBe(true)
        expect(EngineDisplayNames['basalt-ampere']).toBe('Basalt-Ampere')
        // Basalt-Ampere is detected-only: PAIR adopts a running server but never
        // installs, stops, or owns its model store. No install, no model ops.
        expect(EngineCapabilities['basalt-ampere']).toMatchObject({
            hasEject: false,
            hasInstall: [],
            hasEnginePort: true,
            hasModelSearchOnlyWhenRunning: false,
            hasDeleteModel: false,
            detectedOnly: true
        })
        // Detected-only engines have no vendor docs/download page to link.
        expect(EngineDefaultLinks['basalt-ampere']).toEqual({ docsUrl: '', installUrl: '' })
        // Detected-only engines are never welcome install candidates.
        expect(getWelcomeEngineCandidates('Linux')).not.toContain('basalt-ampere')
        expect(getWelcomeEngineCandidates('Windows')).not.toContain('basalt-ampere')
        expect(getWelcomeEngineCandidates('MacOS')).not.toContain('basalt-ampere')
    })

    it('provides complete display metadata and capabilities', () => {
        for (const engineType of EngineTypes) {
            expect(EngineDisplayNames[engineType]).toBeTruthy()
            expect(EngineCapabilities[engineType]).toBeDefined()
            // Installable engines point at vendor docs and a download page. A
            // detected-only engine has neither: its users bring their own install.
            if (EngineCapabilities[engineType].hasInstall.length > 0) {
                expect(EngineDefaultLinks[engineType].docsUrl).toMatch(/^https:\/\//)
                expect(EngineDefaultLinks[engineType].installUrl).toMatch(/^https:\/\//)
            }
        }

        expect(EngineDisplayNames['llama-cpp']).toBe('llama.cpp')
        expect(EngineCapabilities['llama-cpp']).toMatchObject({
            hasExpiry: false,
            hasEject: true,
            hasInstall: ['win32', 'darwin', 'linux'],
            hasEnginePort: true,
            hasInstallPath: false,
            hasProxyWebUI: false,
            hasPreferredNode: false,
            hasCrashAlert: false,
            hasModelSearchOnlyWhenRunning: true,
            hasDeleteModel: true,
            engineHub: { label: 'llama.cpp' }
        })
        expect(gatewayEndpointDisplayUrl(8080, 'llama-cpp')).toBe('http://127.0.0.1:8080/v1')
    })
})
