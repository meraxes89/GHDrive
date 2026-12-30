import { UploadIcon } from 'lucide-react'

export function DropZoneOverlay({ visible }: { visible: boolean }) {
    if (!visible) return null

    return (
        <div className="pointer-events-none fixed inset-0 z-40 flex items-center justify-center bg-background/80 backdrop-blur-xs">
            <div className="flex flex-col items-center gap-2 border-2 border-dashed border-primary bg-card px-10 py-8 shadow-sm">
                <UploadIcon className="size-8 text-primary" />
                <p className="text-sm font-medium">Drop files to upload</p>
            </div>
        </div>
    )
}
