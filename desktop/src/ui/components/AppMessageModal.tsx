// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useState } from 'react'
import {
    Button,
    Flex,
    ModalContent,
    ModalDialog,
    ModalRoot,
    Stack,
    Text
} from '@nvidia/foundations-react-core'
import { DialogHeader } from './DialogHeader'
import { useOverviewUiStore } from '@/ui/stores/overview-ui.store'
import { useClusterInvitationsStore } from '@/ui/stores/cluster-invitations.store'
import { useConnectionStore } from '@/ui/stores/connection.store'
import type { OverviewMessage } from '@/shared/types/overview'

/**
 * In-Overview replacement for OS notifications. Shows a one-off message (e.g.
 * "Update available", "Service stopped unexpectedly") with an optional action
 * that navigates to the relevant Settings sub-tab.
 */
export function AppMessageModal({
    message,
    onClose
}: {
    message: OverviewMessage
    onClose: () => void
}) {
    const openSettings = useOverviewUiStore(s => s.openSettings)
    const focusNodeEngineSettings = useOverviewUiStore(s => s.focusNodeEngineSettings)
    const selfId = useConnectionStore(s => s.selfId)
    const hasPeers = useClusterInvitationsStore(
        s => selfId !== null && s.members.some(m => m.state === 'member' && m.nodeUuid !== selfId)
    )
    const target = hasPeers ? message.dismissUpdate : undefined
    const [pending, setPending] = useState(false)
    const [failure, setFailure] = useState('')
    const dismiss = async (): Promise<void> => {
        if (!target) {
            onClose()
            return
        }
        setPending(true)
        setFailure('')
        try {
            await window.pairApi.engines.dismissUpdateNotice(target)
            onClose()
        } catch {
            setFailure(
                'Couldn’t dismiss this notice across the cluster. Try again or close it on this device.'
            )
        } finally {
            setPending(false)
        }
    }

    const handleAction = (): void => {
        if (message.action === 'open-update' || message.action === 'open-service') {
            openSettings('service')
        } else if (message.action?.type === 'open-engine-settings') {
            focusNodeEngineSettings(message.action.nodeId)
        }
        onClose()
    }

    return (
        <ModalRoot
            open
            onOpenChange={next => {
                if (!next) onClose()
            }}
            hideCloseButton
        >
            <ModalDialog>
                <ModalContent
                    className={`no-drag-elements ${target ? 'cluster-update-notice' : 'max-w-md'}`}
                >
                    <DialogHeader
                        onClose={onClose}
                        closeLabel={target ? 'Close on this device' : 'Close'}
                    >
                        <Text kind="title/sm" className="pr-6">
                            {message.title}
                        </Text>
                    </DialogHeader>
                    <Stack gap="4" className="pt-2">
                        <Text kind="body/regular/sm" className="text-subtle-color">
                            {message.body}
                        </Text>
                        {failure && <div role="alert">{failure}</div>}
                        <Flex className="app-message-actions" justify="end" gap="2" wrap="wrap">
                            <Button kind="secondary" onClick={dismiss} disabled={pending}>
                                {target ? 'Dismiss across cluster' : 'Dismiss'}
                            </Button>
                            {message.actionLabel && (
                                <Button kind="primary" color="brand" onClick={handleAction}>
                                    {message.actionLabel}
                                </Button>
                            )}
                        </Flex>
                    </Stack>
                </ModalContent>
            </ModalDialog>
        </ModalRoot>
    )
}
