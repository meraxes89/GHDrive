import { uploadQueue } from '@api/uploadQueue'
import { formatBytes } from '@shared/lib/format'
import { Button } from '@shared/ui/button'
import { Progress } from '@shared/ui/progress'
import { CheckCircle2Icon, XCircleIcon, XIcon } from 'lucide-react'
import { useSyncExternalStore } from 'react'

/**
 * Global upload progress tray mounted by AppShell (zero feature-to-feature imports).
 * Adaptive placement: slim bottom pill/card on mobile, bottom-right floating tray on desktop.
 */
export function TransferTray() {
    const tasks = useSyncExternalStore(
        uploadQueue.subscribe,
        uploadQueue.getSnapshot,
        uploadQueue.getSnapshot
    )

    if (tasks.length === 0) return null

    const activeCount = tasks.filter(
        (t) => t.status === 'queued' || t.status === 'uploading' || t.status === 'committing'
    ).length

    return (
        <aside
            aria-label="Upload progress"
            className="fixed right-3 bottom-3 left-3 z-40 max-h-64 overflow-y-auto border bg-background/95 shadow-lg backdrop-blur md:left-auto md:w-80"
        >
            <div className="flex items-center justify-between border-b px-3 py-2 text-xs font-medium">
                <span>
                    {activeCount > 0 ? `Uploading (${activeCount} active)` : 'Uploads finished'}
                </span>
                {activeCount === 0 && (
                    <Button
                        size="icon-xs"
                        variant="ghost"
                        aria-label="Clear completed uploads"
                        onClick={() => uploadQueue.clearCompleted()}
                    >
                        <XIcon className="size-3.5" />
                    </Button>
                )}
            </div>
            <ul className="divide-y">
                {tasks.map((task) => {
                    const pct =
                        task.bytesTotal > 0
                            ? Math.min(100, Math.round((task.bytesLoaded / task.bytesTotal) * 100))
                            : 0
                    return (
                        <li key={task.id} className="space-y-1 px-3 py-2 text-xs">
                            <div className="flex items-center justify-between gap-2">
                                <span className="min-w-0 flex-1 truncate font-medium">
                                    {task.fileName}
                                </span>
                                {task.status === 'done' ? (
                                    <CheckCircle2Icon className="size-3.5 shrink-0 text-emerald-600" />
                                ) : task.status === 'error' || task.status === 'canceled' ? (
                                    <XCircleIcon className="size-3.5 shrink-0 text-destructive" />
                                ) : (
                                    <Button
                                        size="icon-xs"
                                        variant="ghost"
                                        aria-label={`Cancel ${task.fileName}`}
                                        onClick={() => uploadQueue.cancel(task.id)}
                                    >
                                        <XIcon className="size-3" />
                                    </Button>
                                )}
                            </div>
                            {task.status === 'uploading' || task.status === 'committing' ? (
                                <>
                                    <Progress value={task.status === 'committing' ? 100 : pct} />
                                    <p className="text-[11px] text-muted-foreground tabular-nums">
                                        {task.status === 'committing'
                                            ? 'Committing…'
                                            : `${formatBytes(task.bytesLoaded)} / ${formatBytes(task.bytesTotal)} (${pct}%)`}
                                    </p>
                                </>
                            ) : task.status === 'error' && task.error ? (
                                <p className="truncate text-[11px] text-destructive">
                                    {task.error}
                                </p>
                            ) : null}
                        </li>
                    )
                })}
            </ul>
        </aside>
    )
}
