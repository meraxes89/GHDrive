import rclone from '@api/adapters/rc/client'
import { fetchJobsSnapshot, type JobRow, stopJob } from '@api/adapters/rc/jobs'

export { fetchJobsSnapshot, type JobRow, stopJob }

/**
 * Transport-agnostic live progress seam.
 * Today backed by RC polling; tomorrow swapped cleanly to GHDrive SSE /api/events.
 */
export interface LiveProgressSource {
    subscribe(onUpdate: (snap: JobRow[]) => void): () => void
    refreshNow(): Promise<JobRow[]>
}

export function createRCPollingProgressSource(intervalMs = 2000): LiveProgressSource {
    return {
        refreshNow: fetchJobsSnapshot,
        subscribe(onUpdate) {
            let active = true
            const poll = async () => {
                try {
                    const snap = await fetchJobsSnapshot()
                    if (active) onUpdate(snap)
                } catch {
                    // Transient poll failures are retried on the next tick.
                }
            }
            void poll()
            const timer = setInterval(() => void poll(), intervalMs)
            return () => {
                active = false
                clearInterval(timer)
            }
        },
    }
}

export async function fetchTransferStats(signal?: AbortSignal) {
    return rclone('/core/stats', { signal })
}

export async function fetchTransferred(signal?: AbortSignal) {
    return rclone('/core/transferred', { signal })
}

export async function fetchJobList(signal?: AbortSignal) {
    return rclone('/job/list', { signal })
}
