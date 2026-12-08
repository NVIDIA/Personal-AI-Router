// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// @vitest-environment jsdom

import { act, createElement, type ChangeEvent, type ComponentProps, type ReactNode } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import type { ButtonProps, ModalRootProps, TextInput } from '@nvidia/foundations-react-core'
import { parseInvite } from '@/electron/service-bridge/cluster-json'
import { InviteApprovalModal } from '@/ui/components/InviteApprovalModal'
import { useClusterInvitationsStore as store } from '@/ui/stores/cluster-invitations.store'

vi.mock('@nvidia/foundations-react-core', () => {
    const container = ({ children }: { children?: ReactNode }) =>
        createElement('div', null, children)
    return {
        Stack: container,
        Flex: container,
        Text: container,
        Banner: container,
        ModalDialog: container,
        ModalContent: container,
        Divider: () => null,
        ModalRoot: ({ open, children }: ModalRootProps) =>
            open ? createElement('div', { role: 'dialog' }, children) : null,
        Button: ({ children, onClick, disabled }: ButtonProps) =>
            createElement('button', { onClick, disabled }, children),
        TextInput: ({ ref, value, disabled, onValueChange }: ComponentProps<typeof TextInput>) =>
            createElement('input', {
                ref,
                value,
                disabled,
                onChange: (event: ChangeEvent<HTMLInputElement>) =>
                    onValueChange?.(event.currentTarget.value, event)
            })
    }
})
vi.mock('@/ui/components/icons', () => ({ Close: () => null }))

const invite = parseInvite({ inviteId: 'invite-a', state: 'pending', fromNodeName: 'Spark' })
const respond = vi.fn<ReturnType<typeof store.getState>['respondToInvite']>()
let root: Root
let host: HTMLDivElement

beforeEach(async () => {
    vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
    host = document.createElement('div')
    document.body.append(host)
    root = createRoot(host)
    respond.mockReset()
    store.setState({
        pendingInvites: [invite],
        activeInviteId: invite.inviteId,
        respondToInvite: respond
    })
    await act(() => root.render(createElement(InviteApprovalModal)))
})

afterEach(async () => {
    await act(() => root.unmount())
    host.remove()
    store.setState(store.getInitialState(), true)
    vi.unstubAllGlobals()
})

async function submitPIN() {
    const input = host.querySelector('input')
    if (!input) throw new Error('Missing PIN field')
    await act(() => {
        // Dispatch a native edit so React observes the value change.
        Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set?.call(
            input,
            '123456'
        )
        input.dispatchEvent(new Event('input', { bubbles: true }))
    })
    const join = Array.from(host.querySelectorAll('button')).find(
        b => b.textContent === 'Join cluster'
    )
    if (!join) throw new Error('Missing Join cluster button')
    await act(async () => {
        join.focus()
        join.click()
    })
}

it('keeps the same PIN field through two retries and closes on success', async () => {
    const field = host.querySelector('input')
    for (const { remaining, message } of [
        { remaining: 2, message: '2 attempts remaining' },
        { remaining: 1, message: '1 attempt remaining' }
    ]) {
        const retry = { ...invite, attemptsRemaining: remaining }
        respond.mockImplementationOnce(async () => {
            store.setState({ pendingInvites: [retry] })
            return retry
        })
        await submitPIN()
        expect(host.querySelector('input')).toBe(field)
        expect(field?.value).toBe('')
        expect(host.textContent).toContain(`Incorrect PIN. ${message}.`)
        await vi.waitFor(() => expect(document.activeElement).toBe(field))
    }
    respond.mockResolvedValueOnce({ ...invite, state: 'paired' })
    await submitPIN()
    expect(host.querySelector('[role="dialog"]')).toBeNull()
})

it.each([
    [
        'pin-attempts-exhausted',
        'This invitation closed after three incorrect PIN attempts. To try again, send a new invitation from the other device.'
    ],
    ['', 'Pairing failed. Ask the other person to send a new invite.']
])(
    'keeps the terminal result visible after the invite is removed (%s)',
    async (reason, expected) => {
        respond.mockImplementationOnce(async () => {
            store.setState({ activeInviteId: null, pendingInvites: [] })
            return { ...invite, state: 'failed', reason }
        })
        await submitPIN()
        expect(host.textContent).toContain(expected)
        expect(host.querySelector('input')).toBeNull()
        const close = Array.from(host.querySelectorAll('button')).find(
            b => b.textContent === 'Close'
        )
        if (!close) throw new Error('Missing Close button')
        await act(() => close.click())
        expect(host.querySelector('[role="dialog"]')).toBeNull()
    }
)
