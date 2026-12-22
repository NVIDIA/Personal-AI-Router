// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useMemo, useState } from 'react'
import { Dropdown, type DropdownEntry } from '@nvidia/foundations-react-core'
import type { WorkloadCancelRequest } from '@/shared/types/workloads'
import getErrorString from '@/shared/utils/get-error-string'
import { ConfirmModal } from '@/ui/components/ConfirmModal'
import { MoreHoriz } from '@/ui/components/icons'
import { useDropdownClickable } from '@/ui/hooks/useDropdownClickable'

/**
 * The job card's action menu. Its one action, "Cancel job", asks for
 * confirmation and then cancels the job through the broker. The card does not
 * change here: it turns "Cancelled" when the job's own record arrives.
 */
export function WorkloadCancelMenu({
    request,
    modelName,
    onError
}: {
    request: WorkloadCancelRequest
    modelName: string
    onError: (message: string | null) => void
}) {
    const dropdown = useDropdownClickable()
    const menu = dropdown.get(`workload-${request.runId}-${request.id}`)
    const [confirming, setConfirming] = useState(false)
    // Stays set after a successful cancel: the card is about to turn
    // "Cancelled", and a second cancel in the meantime would only fail.
    const [cancelling, setCancelling] = useState(false)

    const items: DropdownEntry[] = useMemo(
        () => [
            {
                children: cancelling ? 'Cancelling…' : 'Cancel job',
                danger: true,
                disabled: cancelling,
                onSelect: () => setConfirming(true)
            }
        ],
        [cancelling]
    )

    const cancel = () => {
        setCancelling(true)
        onError(null)
        window.pairApi.workloads.cancel(request).catch(error => {
            setCancelling(false)
            onError(`Couldn't cancel this job: ${getErrorString(error)}`)
        })
    }

    return (
        <>
            <Dropdown
                items={items}
                showChevron={false}
                size="small"
                className="compact-dropdown shrink-0"
                aria-label={`Open ${modelName} job menu`}
                onOpenChange={menu.onOpenChange}
                attributes={{ DropdownContent: { className: menu.dropDownContentClassName } }}
            >
                <MoreHoriz style={{ fontSize: 16 }} />
            </Dropdown>
            <ConfirmModal
                open={confirming}
                onOpenChange={setConfirming}
                title="Cancel job?"
                message={`The ${modelName} job stops, and the app that sent it gets an error instead of a full response.`}
                confirmLabel="Cancel job"
                confirmColor="danger"
                dismissLabel="Keep job"
                onConfirm={cancel}
            />
        </>
    )
}
