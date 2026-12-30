import { useMediaQuery } from '@shared/hooks/useMediaQuery'
import { cn } from '@shared/lib/ui'
import {
    Dialog,
    DialogContent,
    DialogDescription,
    DialogHeader,
    DialogTitle,
} from '@shared/ui/dialog'
import type { ReactNode } from 'react'

interface ResponsiveSheetProps {
    open: boolean
    onOpenChange: (open: boolean) => void
    title: ReactNode
    description?: ReactNode
    children: ReactNode
    className?: string
    /** Prefer wider drawer/dialog framing on desktop landscape viewports. */
    size?: 'default' | 'wide'
}

/**
 * Adaptive overlay surface:
 * - Narrow / portrait viewports: bottom-anchored sheet filling up to 90dvh with safe-area padding.
 * - Wider / desktop viewports: centered or side-aligned dialog respecting viewport ratios.
 */
export function ResponsiveSheet({
    open,
    onOpenChange,
    title,
    description,
    children,
    className,
    size = 'default',
}: ResponsiveSheetProps) {
    const isDesktop = useMediaQuery('(min-width: 768px)')

    return (
        <Dialog open={open} onOpenChange={onOpenChange}>
            <DialogContent
                className={cn(
                    isDesktop
                        ? size === 'wide'
                            ? 'max-h-[88dvh] w-[min(92vw,72rem)] max-w-none overflow-y-auto'
                            : 'max-h-[88dvh] overflow-y-auto'
                        : 'top-auto bottom-0 left-0 right-0 m-0 max-h-[90dvh] w-full max-w-none translate-x-0 translate-y-0 overflow-y-auto pb-[max(1rem,env(safe-area-inset-bottom))]',
                    className
                )}
            >
                <DialogHeader>
                    <DialogTitle>{title}</DialogTitle>
                    {description ? <DialogDescription>{description}</DialogDescription> : null}
                </DialogHeader>
                {children}
            </DialogContent>
        </Dialog>
    )
}
