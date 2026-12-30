/**
 * Headless upload queue store owned below features/.
 * Explorer enqueues tasks here; AppShell mounts <TransferTray /> from features/transfers.
 * Zero feature-to-feature imports; direct input for React's useSyncExternalStore.
 */
export type UploadTaskStatus =
    | 'queued'
    | 'uploading'
    | 'committing'
    | 'done'
    | 'error'
    | 'canceled'

export interface UploadTask {
    id: string
    targetFs: string
    targetPath: string
    fileName: string
    bytesLoaded: number
    bytesTotal: number
    status: UploadTaskStatus
    error?: string
}

export interface UploadTransport {
    upload(
        targetFs: string,
        targetPath: string,
        file: File,
        hooks: {
            onProgress: (loaded: number, total: number) => void
            onCommitting?: () => void
            signal: AbortSignal
        }
    ): Promise<void>
}

export interface UploadQueue {
    enqueue(targetFs: string, targetPath: string, files: File[]): string[]
    cancel(taskId: string): void
    clearCompleted(): void
    getSnapshot(): readonly UploadTask[]
    subscribe(listener: () => void): () => void
    setTransport(transport: UploadTransport | null): void
    onBatchSettled(callback: (targetFs: string, targetPath: string) => void): () => void
}

let nextTaskSeq = 1

function isTerminal(status: UploadTaskStatus): boolean {
    return status === 'done' || status === 'error' || status === 'canceled'
}

export function createUploadQueue(initialTransport: UploadTransport | null = null): UploadQueue {
    let tasks: UploadTask[] = []
    let transport: UploadTransport | null = initialTransport
    const controllers = new Map<string, AbortController>()
    const listeners = new Set<() => void>()
    const settledCallbacks = new Set<(targetFs: string, targetPath: string) => void>()

    function emit() {
        for (const listener of listeners) {
            listener()
        }
    }

    function updateTask(id: string, patch: Partial<UploadTask>) {
        let changed = false
        tasks = tasks.map((task) => {
            if (task.id !== id) return task
            changed = true
            return { ...task, ...patch }
        })
        if (changed) emit()
    }

    async function runTask(task: UploadTask, file: File) {
        if (!transport) {
            updateTask(task.id, {
                status: 'error',
                error: 'No upload transport configured.',
            })
            return
        }

        const controller = new AbortController()
        controllers.set(task.id, controller)
        updateTask(task.id, { status: 'uploading' })

        try {
            await transport.upload(task.targetFs, task.targetPath, file, {
                signal: controller.signal,
                onProgress: (loaded, total) => {
                    if (controller.signal.aborted) return
                    updateTask(task.id, {
                        bytesLoaded: loaded,
                        bytesTotal: total > 0 ? total : task.bytesTotal,
                    })
                },
                onCommitting: () => {
                    if (controller.signal.aborted) return
                    updateTask(task.id, { status: 'committing' })
                },
            })

            if (controller.signal.aborted) return
            updateTask(task.id, {
                status: 'done',
                bytesLoaded: task.bytesTotal,
            })
        } catch (error) {
            if (controller.signal.aborted) {
                updateTask(task.id, { status: 'canceled' })
            } else {
                updateTask(task.id, {
                    status: 'error',
                    error: error instanceof Error ? error.message : 'Upload failed',
                })
            }
        } finally {
            controllers.delete(task.id)
        }
    }

    async function runBatch(
        targetFs: string,
        targetPath: string,
        entries: { task: UploadTask; file: File }[]
    ) {
        for (const entry of entries) {
            const current = tasks.find((t) => t.id === entry.task.id)
            if (!current || current.status === 'canceled') continue
            await runTask(entry.task, entry.file)
        }

        for (const cb of settledCallbacks) {
            cb(targetFs, targetPath)
        }
    }

    return {
        enqueue(targetFs, targetPath, files) {
            const entries = files.map((file) => {
                const task: UploadTask = {
                    id: `upload-${nextTaskSeq++}`,
                    targetFs,
                    targetPath,
                    fileName: file.name,
                    bytesLoaded: 0,
                    bytesTotal: file.size,
                    status: 'queued',
                }
                return { task, file }
            })

            if (entries.length === 0) return []

            tasks = [...tasks, ...entries.map((e) => e.task)]
            emit()

            void runBatch(targetFs, targetPath, entries)
            return entries.map((e) => e.task.id)
        },

        cancel(taskId) {
            const controller = controllers.get(taskId)
            if (controller) {
                controller.abort()
            }
            const task = tasks.find((t) => t.id === taskId)
            if (task && !isTerminal(task.status)) {
                updateTask(taskId, { status: 'canceled' })
            }
        },

        clearCompleted() {
            const next = tasks.filter((task) => !isTerminal(task.status))
            if (next.length !== tasks.length) {
                tasks = next
                emit()
            }
        },

        getSnapshot() {
            return tasks
        },

        subscribe(listener) {
            listeners.add(listener)
            return () => {
                listeners.delete(listener)
            }
        },

        setTransport(nextTransport) {
            transport = nextTransport
        },

        onBatchSettled(callback) {
            settledCallbacks.add(callback)
            return () => {
                settledCallbacks.delete(callback)
            }
        },
    }
}

export const uploadQueue = createUploadQueue()
