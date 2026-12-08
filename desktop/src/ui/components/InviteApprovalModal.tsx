// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useCallback, useEffect, useRef, useState } from 'react'
import {
    Button,
    Flex,
    ModalContent,
    ModalDialog,
    ModalRoot,
    Stack,
    Text,
    TextInput
} from '@nvidia/foundations-react-core'
import { DialogHeader } from './DialogHeader'
import { InlineErrorBanner } from './InlineErrorBanner'
import { useBlurOnOpen } from '@/ui/hooks/useBlurOnOpen'
import getErrorString from '@/shared/utils/get-error-string'
import {
    formatClusterInviteError,
    INCORRECT_PIN_RECEIVER_MESSAGE
} from '@/ui/utils/cluster-invite-error'
import type { Invite } from '@/shared/types/cluster'
import { useClusterInvitationsStore } from '@/ui/stores/cluster-invitations.store'

export function InviteApprovalModal() {
    const activeInvite = useClusterInvitationsStore(state =>
        state.pendingInvites.find(invite => invite.inviteId === state.activeInviteId)
    )
    // Keep the final response visible when the service prunes this invitation
    // before its submit call returns. A new invitation gets a fresh form.
    const [previous, setPrevious] = useState<Invite>()
    useEffect(() => {
        if (activeInvite) setPrevious(activeInvite)
    }, [activeInvite])
    const shown = activeInvite ?? previous
    if (!shown) return null
    return <InviteForm key={shown.inviteId} shown={shown} active={!!activeInvite} />
}

function InviteForm({ shown, active }: { shown: Invite; active: boolean }) {
    const respondToInvite = useClusterInvitationsStore(state => state.respondToInvite)
    const clearActiveInvite = useClusterInvitationsStore(state => state.clearActiveInvite)

    const [terminal, setTerminal] = useState(false)
    const inputRef = useRef<HTMLInputElement>(null)
    const [pin, setPin] = useState('')
    const [processing, setProcessing] = useState(false)
    const [error, setError] = useState<string | null>(null)

    const open = active || processing || terminal
    useBlurOnOpen(open)

    useEffect(() => {
        if (!open || processing || terminal) return
        const id = requestAnimationFrame(() => inputRef.current?.focus())
        return () => cancelAnimationFrame(id)
    }, [open, processing, terminal, shown.attemptsRemaining])

    const close = useCallback(() => {
        setTerminal(false)
        setPin('')
        setProcessing(false)
        setError(null)
        if (useClusterInvitationsStore.getState().activeInviteId === shown.inviteId) {
            clearActiveInvite()
        }
    }, [clearActiveInvite, shown.inviteId])

    // The PIN is a six-digit numeric code, so drop anything that isn't a digit
    // and cap the length at six as the user types or pastes.
    const handlePinChange = useCallback((value: string) => {
        setPin(value.replace(/\D/g, '').slice(0, 6))
    }, [])

    const handleAccept = useCallback(async () => {
        if (processing || terminal || !active) return
        if (pin.length !== 6) {
            setError('Enter the 6-digit PIN shown on the inviting node.')
            return
        }
        setProcessing(true)
        setError(null)
        try {
            const result = await respondToInvite(shown.inviteId, true, pin)
            if (result.state === 'pending') {
                setPin('')
            } else if (result.state === 'failed') {
                setError(
                    result.reason === 'pin-attempts-exhausted'
                        ? 'This invitation closed after three incorrect PIN attempts. To try again, send a new invitation from the other device.'
                        : result.reason === 'incorrect-pin'
                          ? INCORRECT_PIN_RECEIVER_MESSAGE
                          : 'Pairing failed. Ask the other person to send a new invite.'
                )
                setTerminal(true)
            } else {
                close()
            }
        } catch (err) {
            const raw = getErrorString(err) ?? 'Failed to join cluster'
            setError(formatClusterInviteError(raw))
            if (raw.includes('-32001') || raw.toLowerCase().includes('invite session evicted')) {
                setTerminal(true)
            }
        }
        setProcessing(false)
    }, [active, processing, terminal, shown, pin, respondToInvite, close])

    const handleDecline = useCallback(async () => {
        if (processing) return
        setProcessing(true)
        try {
            await respondToInvite(shown.inviteId, false)
        } catch {
            /* handled by service */
        }
        close()
        setProcessing(false)
    }, [processing, shown, respondToInvite, close])

    // Backdrop/Escape dismissal is disabled below; this only handles the explicit
    // header close control. When showing a terminal message there is nothing to
    // decline, so just close.
    const handleDismiss = useCallback(() => {
        if (terminal) {
            close()
            return
        }
        void handleDecline()
    }, [terminal, close, handleDecline])

    return (
        <ModalRoot open={open} onOpenChange={next => !next && handleDismiss()} hideCloseButton>
            <ModalDialog
                closeOnClickOutside={false}
                onEscapeKeyDown={event => event.preventDefault()}
            >
                <ModalContent className="no-drag-elements max-content-modal">
                    <DialogHeader onClose={handleDismiss}>Cluster invitation</DialogHeader>
                    <Stack gap="4" className="pt-2">
                        {error && (
                            <InlineErrorBanner
                                message={error}
                                onClose={terminal ? undefined : () => setError(null)}
                            />
                        )}
                        <Text kind="body/regular/sm">You have been invited to join a cluster:</Text>
                        <Flex align="center" gap="2">
                            <Text kind="body/semibold/sm" className="min-w-15">
                                From
                            </Text>
                            <Text kind="body/regular/sm">
                                {shown.fromNodeName || shown.fromNodeId}
                            </Text>
                        </Flex>
                        {!terminal && (
                            <Stack gap="1">
                                <Text kind="body/regular/sm" className="text-subtle-color">
                                    Enter the 6-digit PIN shown on{' '}
                                    {shown.fromNodeName || 'the inviting node'}.
                                </Text>
                                <TextInput
                                    ref={inputRef}
                                    value={pin}
                                    onValueChange={handlePinChange}
                                    placeholder="000000"
                                    inputMode="numeric"
                                    maxLength={6}
                                    disabled={processing}
                                    aria-label="Pairing PIN"
                                    aria-describedby={
                                        shown.attemptsRemaining ? 'pin-attempts' : undefined
                                    }
                                    onKeyDown={event => {
                                        if (event.key === 'Enter') void handleAccept()
                                    }}
                                    style={{ fontFamily: 'monospace', letterSpacing: '0.3em' }}
                                />
                                {shown.attemptsRemaining !== undefined && (
                                    <Text id="pin-attempts" role="status" kind="body/regular/sm">
                                        Incorrect PIN. {shown.attemptsRemaining}{' '}
                                        {shown.attemptsRemaining === 1 ? 'attempt' : 'attempts'}{' '}
                                        remaining.
                                    </Text>
                                )}
                            </Stack>
                        )}
                        <Flex justify="end" gap="2">
                            {terminal ? (
                                <Button kind="primary" size="small" color="brand" onClick={close}>
                                    Close
                                </Button>
                            ) : (
                                <>
                                    <Button
                                        kind="secondary"
                                        size="small"
                                        onClick={handleDecline}
                                        disabled={processing}
                                    >
                                        Decline
                                    </Button>
                                    <Button
                                        kind="primary"
                                        size="small"
                                        color="brand"
                                        onClick={handleAccept}
                                        disabled={processing || pin.length !== 6}
                                    >
                                        {processing ? (
                                            <span
                                                className="spinner-element"
                                                role="status"
                                                aria-label=""
                                            />
                                        ) : (
                                            'Join cluster'
                                        )}
                                    </Button>
                                </>
                            )}
                        </Flex>
                    </Stack>
                </ModalContent>
            </ModalDialog>
        </ModalRoot>
    )
}
