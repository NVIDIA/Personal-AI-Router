// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
import { readdirSync, readFileSync } from 'node:fs'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import { expect, it } from 'vitest'

/**
 * An animated SVG primitive (SMIL) forces the renderer to re-rasterize the
 * affected layer every frame, which measurement showed dominates the GPU cost
 * of the running-jobs animation. Motion that must run continuously belongs in
 * composited DOM/CSS instead. See .superpowers/specs/2026-11-28-pair-ui-render-performance-design.md.
 * The scan is raw source, so a comment quoting a `<animateMotion ...>` tag
 * would also trip it - rewrite the comment; keeping the tag out of the file is
 * the invariant either way.
 */
const SMIL_ELEMENT = /<animate(Motion|Transform)?[\s/>]|<set\s/

function renderableFilesUnder(dir: string): string[] {
    const files: string[] = []
    for (const entry of readdirSync(dir, { withFileTypes: true })) {
        const path = join(dir, entry.name)
        if (entry.isDirectory()) {
            files.push(...renderableFilesUnder(path))
        } else if (entry.isFile() && (entry.name.endsWith('.tsx') || entry.name.endsWith('.svg'))) {
            files.push(path)
        }
    }
    return files
}

it('contains no animated SVG primitive in the renderer', () => {
    const uiSrc = fileURLToPath(new URL('../../src/ui', import.meta.url))
    const offenders = renderableFilesUnder(uiSrc)
        .filter(file => SMIL_ELEMENT.test(readFileSync(file, 'utf8')))
        .map(file => file.slice(file.indexOf('src/ui')))
    // Offending files are listed so the next author sees what to change.
    expect(offenders).toEqual([])
})
