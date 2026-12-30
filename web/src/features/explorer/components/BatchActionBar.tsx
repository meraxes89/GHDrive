import { Button } from '@shared/ui/button'
import { SendIcon, TrashIcon, XIcon } from 'lucide-react'

interface BatchActionBarProps {
    selectedCount: number
    readWrite: boolean
    onStageTransfer: () => void
    onDelete: () => void
    onClear: () => void
}

/**
 * Adaptive selection bar:
 * - Mobile / narrow screens: full-width sticky bottom bar respecting safe-area insets.
 * - Desktop: centered floating toolbar anchored above bottom edge.
 */
export function BatchActionBar({
    selectedCount,
    readWrite,
    onStageTransfer,
    onDelete,
    onClear,
}: BatchActionBarProps) {
    if (selectedCount === 0) return null

    return (
        <div
            role="toolbar"
            aria-label="Batch actions"
            className="fixed right-0 bottom-0 left-0 z-30 flex items-center justify-between gap-3 border-t bg-background/95 px-4 py-3 pb-[max(0.75rem,env(safe-area-inset-bottom))] backdrop-blur md:right-auto md:bottom-5 md:left-1/2 md:w-auto md:-translate-x-1/2 md:border md:px-5 md:py-2.5 md:pb-2.5 md:shadow-lg"
        >
            <span className="text-sm font-medium tabular-nums">{selectedCount} selected</span>
            <div className="flex items-center gap-2">
                {readWrite && (
                    <>
                        <Button size="sm" variant="outline" onClick={onStageTransfer}>
                            <SendIcon className="size-3.5" />
                            Move / Copy
                        </Button>
                        <Button size="sm" variant="destructive" onClick={onDelete}>
                            <TrashIcon className="size-3.5" />
                            Delete
                        </Button>
                    </>
                )}
                <Button
                    size="icon-sm"
                    variant="ghost"
                    aria-label="Clear selection"
                    onClick={onClear}
                >
                    <XIcon className="size-4" />
                </Button>
            </div>
        </div>
    )
}
