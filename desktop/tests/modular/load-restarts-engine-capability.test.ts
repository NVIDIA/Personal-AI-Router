// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it } from 'vitest'
import { EngineTypes, EnginesLoadRestartsEngine } from '@/shared/constants/engines'
import { EngineCapabilities } from '@/ui/constants/engine-capabilities'

/**
 * Serving a model by restarting the engine is one fact with two readers, and they
 * are written in different trees:
 *
 * - `EnginesLoadRestartsEngine` decides whether the main process waits for the
 *   Load's reply and attributes its failure to the model row
 *   (`empty-handlers.ts`), which is what `MODEL_SWITCH_TIMEOUT_MS` is for.
 * - `EngineCaps.loadRestartsEngine` decides whether the renderer shows the engine
 *   as starting while its Load is in flight and how long the row stays locked
 *   (`pending-actions.store.ts`).
 *
 * Nothing in the type system ties the two together, so a fifth engine added to one
 * list only would either spin a row the app stopped waiting on or wait on a reply
 * nobody attributed. This test is that tie.
 */
describe('the load restarts the engine in both processes', () => {
    it.each(EngineTypes)('%s main-process path matches the renderer capability', engineType => {
        expect(EngineCapabilities[engineType].loadRestartsEngine).toBe(
            EnginesLoadRestartsEngine.includes(engineType)
        )
    })

    // Both lists are declared by name, so a new engine cannot join by default.
    it('is exactly vLLM and Strata, and no other engine', () => {
        expect(EnginesLoadRestartsEngine).toEqual(['vllm', 'strata'])
        expect(EngineTypes.filter(engine => EngineCapabilities[engine].loadRestartsEngine)).toEqual(
            ['vllm', 'strata']
        )
    })
})
