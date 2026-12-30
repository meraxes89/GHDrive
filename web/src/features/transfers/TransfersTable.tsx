import type { JobRow } from '@api/adapters/rc/jobs'
import { useT } from '@shared/lib/i18n'
import { cn } from '@shared/lib/ui'
import { Badge } from '@shared/ui/badge'
import { Button } from '@shared/ui/button'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@shared/ui/table'
import { Tooltip, TooltipContent, TooltipTrigger } from '@shared/ui/tooltip'
import { TransferLocationCell } from './TransferLocationCell'
import { getTransferredLabel, transferStatusUi } from './transferStatusUi'

const columnWidths = {
    id: 'w-[64px]',
    status: 'w-[112px]',
    source: 'w-[240px]',
    destination: 'w-[240px]',
    progress: 'w-[220px]',
    speed: 'w-[100px]',
    eta: 'w-[100px]',
    actions: 'w-[80px]',
} as const

export function TransfersTable({
    jobs,
    onStop,
    isStopping,
}: {
    jobs: JobRow[]
    onStop: (jobid: number) => void
    isStopping: boolean
}) {
    const t = useT()
    return (
        <div className="overflow-hidden rounded-xl border">
            <Table className="min-w-[1156px] table-fixed text-xs">
                <TableHeader className="bg-muted/40">
                    <TableRow className="hover:bg-muted/40">
                        <TableHead
                            className={cn(
                                columnWidths.id,
                                'h-9 px-2 text-left font-semibold text-muted-foreground'
                            )}
                        >
                            {t('transfersTable.group')}
                        </TableHead>
                        <TableHead
                            className={cn(
                                columnWidths.status,
                                'h-9 px-2 text-left font-semibold text-muted-foreground'
                            )}
                        >
                            {t('transfersTable.status')}
                        </TableHead>
                        <TableHead
                            className={cn(
                                columnWidths.source,
                                'h-9 px-2 text-left font-semibold text-muted-foreground'
                            )}
                        >
                            {t('transfersTable.source')}
                        </TableHead>
                        <TableHead
                            className={cn(
                                columnWidths.destination,
                                'h-9 px-2 text-left font-semibold text-muted-foreground'
                            )}
                        >
                            {t('transfersTable.destination')}
                        </TableHead>
                        <TableHead
                            className={cn(
                                columnWidths.progress,
                                'h-9 px-2 text-left font-semibold text-muted-foreground'
                            )}
                        >
                            {t('transfersTable.progress')}
                        </TableHead>
                        <TableHead
                            className={cn(
                                columnWidths.speed,
                                'h-9 px-2 text-left font-semibold text-muted-foreground'
                            )}
                        >
                            {t('transfersTable.speed')}
                        </TableHead>
                        <TableHead
                            className={cn(
                                columnWidths.eta,
                                'h-9 px-2 text-left font-semibold text-muted-foreground'
                            )}
                        >
                            {t('transfersTable.eta')}
                        </TableHead>
                        <TableHead
                            className={cn(
                                columnWidths.actions,
                                'h-9 px-2 text-left font-semibold text-muted-foreground'
                            )}
                        >
                            {t('transfersTable.actions')}
                        </TableHead>
                    </TableRow>
                </TableHeader>
                <TableBody>
                    {jobs.map((job) => {
                        const ui = transferStatusUi[job.status]
                        const StatusIcon = ui.icon
                        const badge = (
                            <Badge
                                className={cn(
                                    'h-6 gap-1 px-1.5 text-xs tracking-wide',
                                    ui.badgeClassName
                                )}
                                variant="secondary"
                            >
                                <StatusIcon
                                    className={cn(
                                        'size-3.5',
                                        job.status === 'running' && 'animate-spin'
                                    )}
                                />
                                {t(ui.label)}
                            </Badge>
                        )

                        return (
                            <TableRow key={job.rowKey} className="hover:bg-muted/20">
                                <TableCell
                                    className={cn(
                                        columnWidths.id,
                                        'px-2 py-1.5 text-left font-mono font-medium text-muted-foreground tabular-nums align-middle'
                                    )}
                                >
                                    #{job.id}
                                </TableCell>
                                <TableCell
                                    className={cn(
                                        columnWidths.status,
                                        'px-2 py-1.5 text-left align-middle'
                                    )}
                                >
                                    <div className="flex justify-start">
                                        {job.status === 'failed' && job.errorText ? (
                                            <Tooltip>
                                                <TooltipTrigger render={badge} />
                                                <TooltipContent
                                                    side="bottom"
                                                    align="start"
                                                    className="max-w-sm p-3 text-left text-sm leading-5 whitespace-pre-wrap break-words"
                                                >
                                                    {job.errorText}
                                                </TooltipContent>
                                            </Tooltip>
                                        ) : (
                                            badge
                                        )}
                                    </div>
                                </TableCell>
                                <TableCell
                                    className={cn(
                                        columnWidths.source,
                                        'px-2 py-1.5 text-left align-middle'
                                    )}
                                >
                                    <TransferLocationCell value={job.source} />
                                </TableCell>
                                <TableCell
                                    className={cn(
                                        columnWidths.destination,
                                        'px-2 py-1.5 text-left align-middle'
                                    )}
                                >
                                    <TransferLocationCell value={job.destination} />
                                </TableCell>
                                <TableCell
                                    className={cn(
                                        columnWidths.progress,
                                        'px-2 py-1.5 text-left align-middle'
                                    )}
                                >
                                    <div className="w-full max-w-[204px] space-y-1">
                                        <div className="flex items-center justify-between gap-2 tabular-nums">
                                            <span className="font-medium">{job.progress}%</span>
                                            <span className="text-muted-foreground">
                                                {getTransferredLabel(job)}
                                            </span>
                                        </div>
                                        <div className="h-1 overflow-hidden rounded-full bg-muted">
                                            <div
                                                className={cn(
                                                    'h-full rounded-full transition-all',
                                                    ui.progressClassName
                                                )}
                                                style={{ width: `${job.progress}%` }}
                                            />
                                        </div>
                                    </div>
                                </TableCell>
                                <TableCell
                                    className={cn(
                                        columnWidths.speed,
                                        'px-2 py-1.5 text-left font-medium tabular-nums align-middle'
                                    )}
                                >
                                    {job.speedLabel}
                                </TableCell>
                                <TableCell
                                    className={cn(
                                        columnWidths.eta,
                                        'px-2 py-1.5 text-left font-medium tabular-nums align-middle'
                                    )}
                                >
                                    {job.etaLabel}
                                </TableCell>
                                <TableCell
                                    className={cn(
                                        columnWidths.actions,
                                        'px-2 py-1.5 text-left align-middle'
                                    )}
                                >
                                    {job.canStop ? (
                                        <div className="flex justify-start">
                                            <Button
                                                size="xs"
                                                variant="destructive"
                                                disabled={isStopping}
                                                onClick={() => onStop(job.id)}
                                            >
                                                {t('common.stop')}
                                            </Button>
                                        </div>
                                    ) : null}
                                </TableCell>
                            </TableRow>
                        )
                    })}
                </TableBody>
            </Table>
        </div>
    )
}
