import { DownloadIcon } from 'lucide-react'
import { ResponsiveSheet } from '@shared/layout/ResponsiveSheet'
import { classifyFile } from '@shared/lib/fileTypes'
import { formatBytes } from '@shared/lib/format'
import { Button } from '@shared/ui/button'
import type { FileItem } from '../types'
import { formatModTime } from '../utils'

interface PreviewDrawerProps {
    item: FileItem | null
    onClose: () => void
    onDownload: (item: FileItem) => void
}

/**
 * Adaptive preview seam driven by classifyFile() from @shared/lib/fileTypes.
 * Heavy lazy viewers (PDF/Markdown/code) plug in here as dynamic chunks in a follow-up PR.
 */
export function PreviewDrawer({ item, onClose, onDownload }: PreviewDrawerProps) {
    if (!item) return null

    const { kind, ext } = classifyFile(item.Name, item.MimeType)

    return (
        <ResponsiveSheet
            open
            size="wide"
            onOpenChange={(open) => !open && onClose()}
            title={item.Name}
            description={`${formatBytes(item.Size)} · ${formatModTime(item.ModTime)}`}
        >
            <div className="flex flex-col items-center justify-center gap-4 rounded-md border border-dashed py-12 text-center">
                <p className="text-sm text-muted-foreground">
                    {kind === 'none'
                        ? `Inline preview is not enabled for ${ext ? `.${ext}` : 'this'} files.`
                        : `Preview seam ready (${kind}${ext ? ` · .${ext}` : ''}). Viewer chunk plugs in here.`}
                </p>
                <Button onClick={() => onDownload(item)}>
                    <DownloadIcon className="size-4" />
                    Download
                </Button>
            </div>
        </ResponsiveSheet>
    )
}
