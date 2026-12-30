import rclone from '@api/adapters/rc/client'
import {
    extractJobEntries,
    getText,
    type JobRow,
    type JobStatus,
    normalizeCheckingRow,
    normalizeJobGroupStats,
    normalizeTransferredRow,
    normalizeTransferringRow,
    sortJobRows,
    type TransferredItem,
} from './jobsNormalize'

const httpStatusPattern = /^\d{3}\s/

async function fetchJobStatus(jobid: number): Promise<JobStatus | null> {
    try {
        return await rclone('/job/status', { body: { jobid } })
    } catch (error) {
        const errorMessage = error instanceof Error ? error.message : 'Unknown error'
        if (
            errorMessage.includes('job not found') ||
            errorMessage.includes('Failed to fetch') ||
            errorMessage.startsWith('{') ||
            httpStatusPattern.test(errorMessage)
        ) {
            return null
        }
        return {
            executeId: '',
            id: jobid,
            finished: true,
            success: false,
            error: errorMessage,
            duration: 0,
            endTime: '',
            startTime: '',
            group: `job/${jobid}`,
        } satisfies JobStatus
    }
}

export async function fetchJobsSnapshot(): Promise<JobRow[]> {
    const [globalStatsResponse, transferredResponse] = await Promise.all([
        rclone('/core/stats'),
        rclone('/core/transferred'),
    ])

    const globalStats = normalizeJobGroupStats(globalStatsResponse)
    const transferred: TransferredItem[] = Array.isArray(transferredResponse.transferred)
        ? transferredResponse.transferred
        : []

    const transferringEntries = extractJobEntries(globalStats.transferring)
    const checkingEntries = extractJobEntries(globalStats.checking)
    const transferredEntries = extractJobEntries(transferred)
    const jobIds = new Set(
        [...transferringEntries, ...checkingEntries, ...transferredEntries].map(
            ({ jobid }) => jobid
        )
    )

    if (jobIds.size === 0) {
        return []
    }

    const statusMap = new Map(
        await Promise.all(
            Array.from(jobIds).map(async (jobid) => [jobid, await fetchJobStatus(jobid)] as const)
        )
    )

    const getStatus = (jobid: number, finished: boolean, success: boolean, error = ''): JobStatus =>
        statusMap.get(jobid) ?? {
            executeId: '',
            id: jobid,
            finished,
            success,
            error,
            duration: 0,
            endTime: '',
            startTime: '',
            group: `job/${jobid}`,
        }

    const runningRows = [
        ...transferringEntries.map(({ jobid, item, index }) =>
            normalizeTransferringRow({
                jobid,
                item,
                index,
                status: getStatus(jobid, false, false),
            })
        ),
        ...checkingEntries.map(({ jobid, item, index }) =>
            normalizeCheckingRow({
                jobid,
                item,
                index,
                status: getStatus(jobid, false, false),
            })
        ),
    ]
    const failedRows = transferredEntries
        .filter(({ item }) => getText(item.error).length > 0)
        .map(({ jobid, item, index }) =>
            normalizeTransferredRow({
                jobid,
                item,
                index,
                status: getStatus(jobid, true, false, getText(item.error)),
            })
        )
    const completedRows = transferredEntries
        .filter(({ item }) => getText(item.error).length === 0)
        .map(({ jobid, item, index }) =>
            normalizeTransferredRow({
                jobid,
                item,
                index,
                status: getStatus(jobid, true, true),
            })
        )

    return sortJobRows([...runningRows, ...failedRows, ...completedRows])
}

export async function stopJob(jobid: number) {
    await rclone('/job/stop', { body: { jobid } })
}
