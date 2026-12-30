import type { JobRow } from '@api/adapters/rc/jobs'
import { formatBytes } from '@shared/lib/format'
import type { TranslationKey } from '@shared/lib/i18n'
import { CheckCircle2Icon, RefreshCwIcon, XCircleIcon } from 'lucide-react'

export function getTransferredLabel(job: JobRow) {
    if (job.totalBytes > 0) {
        return `${formatBytes(job.bytes)} / ${formatBytes(job.totalBytes)}`
    }
    return formatBytes(job.bytes)
}

export const transferStatusUi: Record<
    JobRow['status'],
    {
        label: TranslationKey
        icon: typeof RefreshCwIcon
        badgeClassName: string
        progressClassName: string
    }
> = {
    running: {
        label: 'transfersTable.running',
        icon: RefreshCwIcon,
        badgeClassName: 'bg-emerald-500/15 text-emerald-500',
        progressClassName: 'bg-emerald-500',
    },
    completed: {
        label: 'transfersTable.completed',
        icon: CheckCircle2Icon,
        badgeClassName: 'bg-sky-500/15 text-sky-500',
        progressClassName: 'bg-sky-500',
    },
    failed: {
        label: 'transfersTable.failed',
        icon: XCircleIcon,
        badgeClassName: 'bg-destructive/15 text-destructive',
        progressClassName: 'bg-destructive',
    },
}
