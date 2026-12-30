import { formatBytes } from '@shared/lib/format'
import { cn } from '@shared/lib/ui'
import { Button } from '@shared/ui/button'
import { Checkbox } from '@shared/ui/checkbox'
import { DownloadIcon, FolderIcon, PencilIcon, SendIcon, TrashIcon } from 'lucide-react'
import type { FileItem } from '../types'
import { formatModTime, getFileTypeIcon } from '../utils'

interface FileCardListProps {
    items: FileItem[]
    selectedIds: Set<string>
    readWrite: boolean
    isMutating: boolean
    onToggleSelect: (rowKey: string, shiftKey: boolean) => void
    onOpen: (item: FileItem) => void
    onDownload: (item: FileItem) => void
    onRename: (item: FileItem) => void
    onDelete: (item: FileItem) => void
    onStageTransfer: (item: FileItem) => void
}

/**
 * Adaptive touch-first file list for narrow / portrait viewports.
 * Replaces fragile horizontal table scrolling with compact single-column rows.
 */
export function FileCardList({
    items,
    selectedIds,
    readWrite,
    isMutating,
    onToggleSelect,
    onOpen,
    onDownload,
    onRename,
    onDelete,
    onStageTransfer,
}: FileCardListProps) {
    return (
        <ul className="divide-y md:hidden">
            {items.map((item) => {
                const selected = selectedIds.has(item.rowKey)
                const typeIcon = item.IsDir ? null : getFileTypeIcon(item.Name)
                const FileIconComp = typeIcon?.icon
                return (
                    <li
                        key={item.rowKey}
                        className={cn(
                            'flex items-center gap-3 px-4 py-3 transition-colors',
                            selected && 'bg-muted/60'
                        )}
                    >
                        <Checkbox
                            checked={selected}
                            aria-label={`Select ${item.Name}`}
                            onClick={(e) => {
                                e.stopPropagation()
                                onToggleSelect(item.rowKey, e.shiftKey)
                            }}
                        />
                        <button
                            type="button"
                            onClick={() => onOpen(item)}
                            className="flex min-w-0 flex-1 items-center gap-3 text-left"
                        >
                            {item.IsDir ? (
                                <span className="flex size-9 shrink-0 items-center justify-center rounded bg-indigo-500/10 text-indigo-500">
                                    <FolderIcon className="size-4" />
                                </span>
                            ) : FileIconComp ? (
                                <span
                                    className={cn(
                                        'flex size-9 shrink-0 items-center justify-center rounded',
                                        typeIcon.className
                                    )}
                                >
                                    <FileIconComp className="size-4" />
                                </span>
                            ) : null}
                            <span className="min-w-0 flex-1">
                                <span className="block truncate text-sm font-medium">
                                    {item.Name}
                                </span>
                                <span className="block text-xs text-muted-foreground tabular-nums">
                                    {item.IsDir
                                        ? formatModTime(item.ModTime)
                                        : `${formatBytes(item.Size)} · ${formatModTime(item.ModTime)}`}
                                </span>
                            </span>
                        </button>
                        <div className="flex shrink-0 items-center gap-0.5">
                            <Button
                                size="icon-sm"
                                variant="ghost"
                                aria-label={`Download ${item.Name}`}
                                disabled={isMutating}
                                onClick={() => onDownload(item)}
                            >
                                <DownloadIcon className="size-4" />
                            </Button>
                            {readWrite && (
                                <>
                                    <Button
                                        size="icon-sm"
                                        variant="ghost"
                                        aria-label={`Move or copy ${item.Name}`}
                                        disabled={isMutating}
                                        onClick={() => onStageTransfer(item)}
                                    >
                                        <SendIcon className="size-4" />
                                    </Button>
                                    <Button
                                        size="icon-sm"
                                        variant="ghost"
                                        aria-label={`Rename ${item.Name}`}
                                        disabled={isMutating}
                                        onClick={() => onRename(item)}
                                    >
                                        <PencilIcon className="size-4" />
                                    </Button>
                                    <Button
                                        size="icon-sm"
                                        variant="ghost"
                                        aria-label={`Delete ${item.Name}`}
                                        disabled={isMutating}
                                        onClick={() => onDelete(item)}
                                    >
                                        <TrashIcon className="size-4 text-destructive" />
                                    </Button>
                                </>
                            )}
                        </div>
                    </li>
                )
            })}
        </ul>
    )
}
