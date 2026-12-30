import rclone from '@api/adapters/rc/client'

export { fetchJobsSnapshot, type JobRow, stopJob } from '@api/adapters/rc/jobs'

export async function fetchTransferStats(signal?: AbortSignal) {
    return rclone('/core/stats', { signal })
}

export async function fetchTransferred(signal?: AbortSignal) {
    return rclone('/core/transferred', { signal })
}

export async function fetchJobList(signal?: AbortSignal) {
    return rclone('/job/list', { signal })
}
