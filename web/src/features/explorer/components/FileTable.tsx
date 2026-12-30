import {
    ArrowDownIcon,
    ArrowUpDownIcon,
    ArrowUpIcon,
    DownloadIcon,
    FolderIcon,
    PencilIcon,
    SendIcon,
    TrashIcon,
} from 'lucide-react'
import { formatBytes } from '@shared/lib/format'
import { cn } from '@shared/lib/ui'
import { Button } from '@shared/ui/button'
import { Checkbox } from '@shared/ui/checkbox'
import {
    Table,
    TableBody,
    TableCell,
    TableHead,
    TableHeader,
    TableRow,
} from '@shared/ui/table'
import type { FileItem, SortField, SortSpec } from '../types'
import { formatModTime, getFileTypeIcon } from '../utils'

interface FileTableProps {
    items: FileItem[]
    sort: SortSpec
    selectedIds: Set<string>
    allSelected: boolean
    readWrite: boolean
    isMutating: boolean
    onSort: (field: SortField) => void
    onToggleSelect: (rowKey: string, shiftKey: boolean) => void
    onToggleAll: () => void
    onOpen: (item: FileItem) => void
    onDownload: (item: FileItem) => void
    onRename: (item: FileItem) => void
    onDelete: (item: FileItem) => void
    onStageTransfer: (item: FileItem) => void
}

function SortableHead({
    field,
    label,
    sort,
    onSort,
    className,
}: {
    field: SortField
    label: string
    sort: SortSpec
    onSort: (field: SortField) => void
    className?: string
}) {
    const isActive = sort.field === field
    const SortIcon = !isActive
        ? ArrowUpDownIcon
        : sort.dir === 'asc'
          ? ArrowUpIcon
          : ArrowDownIcon
    return (
        <TableHead
            className={className}
            aria-sort={isActive ? (sort.dir === 'asc' ? 'ascending' : 'descending') : 'none'}
        >
            <button
                type="button"
                onClick={() => onSort(field)}
                className="inline-flex cursor-pointer items-center gap-1 uppercase hover:text-foreground"
            >
                {label}
                <SortIcon className={cn('size-3.5', !isActive && 'opacity-40')} />
            </button>
        </TableHead>
    )
}

export function FileTable({
    items,
    sort,
    selectedIds,
    allSelected,
    readWrite,
    isMutating,
    onSort,
    onToggleSelect,
    onToggleAll,
    onOpen,
    onDownload,
    onRename,
    onDelete,
    onStageTransfer,
}: FileTableProps) {
    return (
        <div className="hidden md:block">
            <Table>
                <TableHeader>
                    <TableRow>
                        <TableHead className="w-10">
                            <Checkbox
                                checked={allSelected}
                                aria-label="Select all items"
                                onCheckedChange={onToggleAll}
                            />
                        </TableHead>
                        <SortableHead field="name" label="Name" sort={sort} onSort={onSort} />
                        <SortableHead
                            field="size"
                            label="Size"
                            sort={sort}
                            onSort={onSort}
                            className="w-28"
                        />
                        <SortableHead
                            field="modTime"
                            label="Modified"
                            sort={sort}
                            onSort={onSort}
                            className="w-36"
                        />
                        <TableHead className="w-40 text-right">Actions</TableHead>
                    </TableRow>
                </TableHeader>
                <TableBody>
                    {items.map((item) => {
                        const selected = selectedIds.has(item.rowKey)
                        const typeIcon = item.IsDir ? null : getFileTypeIcon(item.Name)
                        const FileIconComp = typeIcon?.icon
                        return (
                            <TableRow
                                key={item.rowKey}
                                data-state={selected ? 'selected' : undefined}
                                className="group"
                            >
                                <TableCell>
                                    <Checkbox
                                        checked={selected}
                                        aria-label={`Select ${item.Name}`}
                                        onClick={(e) => {
                                            e.stopPropagation()
                                            onToggleSelect(item.rowKey, e.shiftKey)
                                        }}
                                    />
                                </TableCell>
                                <TableCell className="min-w-0">
                                    <button
                                        type="button"
                                        onClick={() => onOpen(item)}
                                        className="flex min-w-0 cursor-pointer items-center gap-2.5 text-left hover:underline"
                                    >
                                        {item.IsDir ? (
                                            <span className="flex size-7 shrink-0 items-center justify-center rounded bg-indigo-500/10 text-indigo-500">
                                                <FolderIcon className="size-4" />
                                            </span>
                                        ) : FileIconComp ? (
                                            <span
                                                className={cn(
                                                    'flex size-7 shrink-0 items-center justify-center rounded',
                                                    typeIcon.className
                                                )}
                                            >
                                                <FileIconComp className="size-4" />
                                            </span>
                                        ) : null}
                                        <span className="truncate font-medium">{item.Name}</span>
                                    </button>
                                </TableCell>
                                <TableCell className="text-muted-foreground tabular-nums">
                                    {item.IsDir ? '—' : formatBytes(item.Size)}
                                </TableCell>
                                <TableCell className="text-muted-foreground">
                                    {formatModTime(item.ModTime)}
                                </TableCell>
                                <TableCell className="text-right">
                                    <div className="inline-flex items-center justify-end gap-0.5 opacity-80 transition-opacity group-hover:opacity-100">
                                        <Button
                                            size="icon-xs"
                                            variant="ghost"
                                            aria-label={`Download ${item.Name}`}
                                            disabled={isMutating}
                                            onClick={() => onDownload(item)}
                                        >
                                            <DownloadIcon />
                                        </Button>
                                        {readWrite && (
                                            <>
                                                <Button
                                                    size="icon-xs"
                                                    variant="ghost"
                                                    aria-label={`Move or copy ${item.Name}`}
                                                    disabled={isMutating}
                                                    onClick={() => onStageTransfer(item)}
                                                >
                                                    <SendIcon />
                                                </Button>
                                                <Button
                                                    size="icon-xs"
                                                    variant="ghost"
                                                    aria-label={`Rename ${item.Name}`}
                                                    disabled={isMutating}
                                                    onClick={() => onRename(item)}
                                                >
                                                    <PencilIcon />
                                                </Button>
                                                <Button
                                                    size="icon-xs"
                                                    variant="ghost"
                                                    aria-label={`Delete ${item.Name}`}
                                                    disabled={isMutating}
                                                    onClick={() => onDelete(item)}
                                                >
                                                    <TrashIcon className="text-destructive" />
                                                </Button>
                                            </>
                                        )}
                                    </div>
                                </TableCell>
                            </TableRow>
                        )
                    })}
                </TableBody>
            </Table>
        </div>
    )
}
