import { useEffect, useState } from 'react'
import { formatBytes } from '@shared/lib/format'
import { ResponsiveSheet } from '@shared/layout/ResponsiveSheet'
import { Button } from '@shared/ui/button'
import { Input } from '@shared/ui/input'
import type { ExplorerModal, FileItem } from '../types'
import { formatModTime } from '../utils'

interface ActionModalsProps {
    modal: ExplorerModal
    isPending: boolean
    onClose: () => void
    onCreateFolder: (name: string) => void
    onRename: (item: FileItem, newName: string) => void
    onDelete: (items: FileItem[]) => void
}

/**
 * Single discriminated-union modal renderer.
 * Overlapping rename+delete or mkdir+rename states are unrepresentable.
 */
export function ActionModals({
    modal,
    isPending,
    onClose,
    onCreateFolder,
    onRename,
    onDelete,
}: ActionModalsProps) {
    const [value, setValue] = useState('')

    useEffect(() => {
        if (modal.type === 'mkdir') {
            setValue('')
        } else if (modal.type === 'rename') {
            setValue(modal.item.Name)
        }
    }, [modal])

    if (modal.type === 'none' || modal.type === 'move') {
        return null
    }

    if (modal.type === 'mkdir') {
        return (
            <ResponsiveSheet
                open
                onOpenChange={(open) => !open && onClose()}
                title="New folder"
                description="Create a folder in the current directory."
            >
                <form
                    className="space-y-4"
                    onSubmit={(e) => {
                        e.preventDefault()
                        const trimmed = value.trim()
                        if (trimmed) onCreateFolder(trimmed)
                    }}
                >
                    <Input
                        autoFocus
                        placeholder="Folder name"
                        value={value}
                        onChange={(e) => setValue(e.target.value)}
                    />
                    <div className="flex justify-end gap-2">
                        <Button type="button" variant="outline" onClick={onClose}>
                            Cancel
                        </Button>
                        <Button type="submit" disabled={!value.trim() || isPending}>
                            Create
                        </Button>
                    </div>
                </form>
            </ResponsiveSheet>
        )
    }

    if (modal.type === 'rename') {
        return (
            <ResponsiveSheet
                open
                onOpenChange={(open) => !open && onClose()}
                title={`Rename ${modal.item.IsDir ? 'folder' : 'file'}`}
            >
                <form
                    className="space-y-4"
                    onSubmit={(e) => {
                        e.preventDefault()
                        const trimmed = value.trim()
                        if (trimmed && trimmed !== modal.item.Name) {
                            onRename(modal.item, trimmed)
                        }
                    }}
                >
                    <Input autoFocus value={value} onChange={(e) => setValue(e.target.value)} />
                    <div className="flex justify-end gap-2">
                        <Button type="button" variant="outline" onClick={onClose}>
                            Cancel
                        </Button>
                        <Button
                            type="submit"
                            disabled={!value.trim() || value.trim() === modal.item.Name || isPending}
                        >
                            Rename
                        </Button>
                    </div>
                </form>
            </ResponsiveSheet>
        )
    }

    if (modal.type === 'delete') {
        const count = modal.items.length
        const label =
            count === 1
                ? modal.items[0].Name
                : `${count} items`
        return (
            <ResponsiveSheet
                open
                onOpenChange={(open) => !open && onClose()}
                title={`Delete ${label}?`}
                description="This action cannot be undone."
            >
                <div className="flex justify-end gap-2 pt-2">
                    <Button type="button" variant="outline" onClick={onClose}>
                        Cancel
                    </Button>
                    <Button
                        type="button"
                        variant="destructive"
                        disabled={isPending}
                        onClick={() => onDelete(modal.items)}
                    >
                        Delete
                    </Button>
                </div>
            </ResponsiveSheet>
        )
    }

    // modal.type === 'info'
    return (
        <ResponsiveSheet
            open
            onOpenChange={(open) => !open && onClose()}
            title={modal.item.Name}
        >
            <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-2 text-sm">
                <dt className="text-muted-foreground">Type</dt>
                <dd>{modal.item.IsDir ? 'Folder' : modal.item.MimeType || 'File'}</dd>
                <dt className="text-muted-foreground">Size</dt>
                <dd className="tabular-nums">
                    {modal.item.IsDir ? '—' : formatBytes(modal.item.Size)}
                </dd>
                <dt className="text-muted-foreground">Modified</dt>
                <dd>{formatModTime(modal.item.ModTime)}</dd>
                <dt className="text-muted-foreground">Path</dt>
                <dd className="break-all font-mono text-xs">{modal.item.Path}</dd>
            </dl>
        </ResponsiveSheet>
    )
}
