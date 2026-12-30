import { FolderIcon } from 'lucide-react'
import { Button } from '@shared/ui/button'
import {
    Empty,
    EmptyContent,
    EmptyDescription,
    EmptyHeader,
    EmptyMedia,
    EmptyTitle,
} from '@shared/ui/empty'

interface EmptyStateProps {
    title: string
    description?: string
    actionLabel?: string
    onAction?: () => void
}

export function ExplorerEmptyState({ title, description, actionLabel, onAction }: EmptyStateProps) {
    return (
        <Empty>
            <EmptyHeader>
                <EmptyMedia variant="icon">
                    <FolderIcon />
                </EmptyMedia>
                <EmptyTitle>{title}</EmptyTitle>
                {description ? <EmptyDescription>{description}</EmptyDescription> : null}
            </EmptyHeader>
            {actionLabel && onAction ? (
                <EmptyContent>
                    <Button variant="outline" onClick={onAction}>
                        {actionLabel}
                    </Button>
                </EmptyContent>
            ) : null}
        </Empty>
    )
}
