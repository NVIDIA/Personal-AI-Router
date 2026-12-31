// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { expect, it } from 'vitest'
import pkg from '../../package.json' with { type: 'json' }

const scripts: Record<string, string> = pkg.scripts

it.each(['start', 'build', 'build:electron', 'build:renderer'])(
    '%s uses the checked-in styles and third-party notices',
    target => {
        const hooks = [`pre${target}`, target, `post${target}`]
        const commands = hooks.map(name => scripts[name]).join(' ')

        expect(commands).not.toContain('npm run vendor:kaizen-css')
        expect(commands).not.toContain('npm run licenses')
    }
)

it.each(['win:x64', 'win:arm64', 'linux:x64', 'linux:arm64', 'mac:x64', 'mac:arm64'])(
    'the %s installer refreshes notices before packaging',
    target => {
        const command = scripts[`build:electron:${target}`]

        expect(command).toMatch(/npm run licenses && .*electron-builder/)
    }
)
