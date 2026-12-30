import { FileIcon, FolderIcon, XIcon } from 'lucide-react'
import { useMemo } from 'react'
import { useT } from '@shared/lib/i18n'
import { Button } from '@shared/ui/button'
import { Card, CardContent, CardHeader, CardTitle } from '@shared/ui/card'
import type { TransferMode, TransferSource } from '../types'
import { getTransferKey, groupBySourceFolder } from '../utils'

export function TransferCard({
    sources,
    isPending,
    onRemove,
    onCancel,
    onExecute,
}: {
    sources: TransferSource[]
    isPending: boolean
    onRemove: (source: TransferSource) => void
    onCancel: () => void
    onExecute: (mode: TransferMode) => void
}) {
    const t = useT()
    const groups = useMemo(() => groupBySourceFolder(sources), [sources])

    return (
        <Card size="sm" className="gap-0">
            <CardHeader className="pb-2">
                <div className="flex items-center justify-between gap-2">
                    <CardTitle className="text-sm">
                        {t('remotesDetails.transfer')}
                        <span className="ml-1.5 font-normal text-muted-foreground tabular-nums">
                            {sources.length}
                        </span>
                    </CardTitle>
                    <Button
                        type="button"
                        variant="ghost"
                        size="icon-xs"
                        aria-label={t('remotesDetails.cancelTransfer')}
                        onClick={onCancel}
                    >
                        <XIcon className="size-3.5" />
                    </Button>
                </div>
            </CardHeader>
            <CardContent className="space-y-3">
                <div className="max-h-48 space-y-2 overflow-y-auto">
                    {groups.map((group) => (
                        <div key={group.key} className="space-y-1">
                            <p className="text-xs text-muted-foreground">
                                {t('remotesDetails.transferFrom', {
                                    remote: group.fs.replace(/[/:]+$/, ''),
                                    path: group.dir || '/',
                                })}
                            </p>
                            <ul>
                                {group.sources.map((source) => (
                                    <li
                                        key={getTransferKey(source)}
                                        className="flex items-center gap-2 text-xs"
                                    >
                                        {source.isDir ? (
                                            <FolderIcon className="size-3.5 shrink-0 text-indigo-400" />
                                        ) : (
                                            <FileIcon className="size-3.5 shrink-0 text-muted-foreground" />
                                        )}
                                        <span className="min-w-0 flex-1 truncate font-medium">
                                            {source.name}
                                        </span>
                                        <Button
                                            type="button"
                                            variant="ghost"
                                            size="icon-xs"
                                            aria-label={t('remotesDetails.removeNameFromList', {
                                                name: source.name,
                                            })}
                                            disabled={isPending}
                                            onClick={() => onRemove(source)}
                                        >
                                            <XIcon />
                                        </Button>
                                    </li>
                                ))}
                            </ul>
                        </div>
                    ))}
                </div>
                <p className="text-xs text-muted-foreground">
                    {t('remotesDetails.navigateToDestination')}
                </p>
                <div className="flex gap-2">
                    <Button
                        type="button"
                        size="xs"
                        variant="outline"
                        className="flex-1"
                        disabled={isPending}
                        onClick={() => onExecute('move')}
                    >
                        {t('remotesDetails.moveHere')}
                    </Button>
                    <Button
                        type="button"
                        size="xs"
                        className="flex-1"
                        disabled={isPending}
                        onClick={() => onExecute('copy')}
                    >
                        {t('remotesDetails.copyHere')}
                    </Button>
                </div>
            </CardContent>
        </Card>
    )
}
