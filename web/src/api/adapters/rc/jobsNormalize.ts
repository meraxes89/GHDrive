import type { RCDData } from 'rclone-sdk'
import { formatBytes, formatDuration } from '@shared/lib/format'

export type JobStatus = RCDData<'/job/status'>
export type JobGroupStats = RCDData<'/core/stats'>
export type TransferredItem = RCDData<'/core/transferred'>['transferred'][number]

export type JobRow = {
    rowKey: string
    id: number
    status: 'running' | 'completed' | 'failed'
    startTime: string
    completedAt: string
    source: string
    destination: string
    bytes: number
    totalBytes: number
    progress: number
    speedLabel: string
    etaLabel: string
    errorText: string
    canStop: boolean
}

export function getText(value: unknown): string {
    return typeof value === 'string' ? value.trim() : ''
}

export function getTimestamp(value: string): number {
    const timestamp = Date.parse(value)
    return Number.isFinite(timestamp) ? timestamp : 0
}

export function getNumber(value: unknown): number {
    return typeof value === 'number' && Number.isFinite(value) ? value : 0
}

export function normalizeJobGroupStats(stats: JobGroupStats | null | undefined) {
    return {
        bytes: getNumber(stats?.bytes),
        totalBytes: getNumber(stats?.totalBytes),
        speed: getNumber(stats?.speed),
        eta: typeof stats?.eta === 'number' && Number.isFinite(stats.eta) ? stats.eta : null,
        checks: getNumber(stats?.checks),
        totalChecks: getNumber(stats?.totalChecks),
        transfers: getNumber(stats?.transfers),
        totalTransfers: getNumber(stats?.totalTransfers),
        transferring: Array.isArray(stats?.transferring) ? stats.transferring : [],
        checking: Array.isArray(stats?.checking) ? stats.checking : [],
    }
}

export function buildPathLabel(fs?: string, remote?: string, fallback?: string): string {
    const normalizedFs = getText(fs)
    const normalizedRemote = getText(remote)
    const normalizedFallback = getText(fallback)

    const join = (base: string, tail: string) =>
        base.endsWith('/') ||
        base.endsWith('\\') ||
        base.endsWith(':') ||
        tail.startsWith('/') ||
        tail.startsWith('\\')
            ? `${base}${tail}`
            : `${base}/${tail}`

    if (normalizedFs && normalizedRemote) return join(normalizedFs, normalizedRemote)
    if (normalizedFs && normalizedFallback) return join(normalizedFs, normalizedFallback)
    return normalizedRemote || normalizedFs || normalizedFallback || ''
}

export function getJobErrorText(status: JobStatus): string {
    const directError = getText(status.error)
    if (directError) return directError

    const output = status.output
    const results =
        output && typeof output === 'object' && 'results' in output && Array.isArray(output.results)
            ? output.results
            : []

    return results
        .map((result) => {
            if (!result || typeof result !== 'object' || !('error' in result)) return ''
            const error = getText(result.error)
            if (!error) return ''

            const input =
                'input' in result && result.input && typeof result.input === 'object'
                    ? (result.input as Record<string, unknown>)
                    : null
            const path = input
                ? buildPathLabel(
                      typeof input.srcFs === 'string' ? input.srcFs : undefined,
                      typeof input.srcRemote === 'string' ? input.srcRemote : undefined,
                      typeof input.dstRemote === 'string'
                          ? input.dstRemote
                          : typeof input._path === 'string'
                            ? input._path
                            : undefined
                  )
                : ''
            return path ? `${path}: ${error}` : error
        })
        .filter((error) => error.length > 0)
        .join('\n')
}

export function getProgressPercent({
    bytes,
    totalBytes,
    percentage,
    isFinished,
    isFailed,
}: {
    bytes: number
    totalBytes: number
    percentage?: number
    isFinished: boolean
    isFailed: boolean
}): number {
    if (totalBytes > 0) {
        if (isFinished && !isFailed) return 100
        return Math.max(0, Math.min(100, Math.round((bytes / totalBytes) * 100)))
    }
    if (typeof percentage === 'number' && Number.isFinite(percentage)) {
        return Math.max(0, Math.min(100, Math.round(percentage)))
    }
    return isFinished && !isFailed ? 100 : 0
}

export function extractJobEntries<T extends { group?: string }>(items: T[]) {
    return items.flatMap((item, index) => {
        const match = /^job\/(\d+)$/.exec(getText(item.group))
        if (!match) return []
        const jobid = Number.parseInt(match[1], 10)
        return Number.isFinite(jobid) ? [{ jobid, item, index }] : []
    })
}

export function normalizeTransferringRow({
    jobid,
    item,
    status,
    index,
}: {
    jobid: number
    item: NonNullable<JobGroupStats['transferring']>[number]
    status: JobStatus
    index: number
}): JobRow {
    const source = buildPathLabel(item.srcFs, item.name)
    const destination = buildPathLabel(item.dstFs, item.name)
    const bytes = getNumber(item.bytes)
    const totalBytes = getNumber(item.size)
    return {
        rowKey: `${jobid}:transferring:${source || getText(item.name)}:${destination}:${index}`,
        id: jobid,
        status: 'running',
        startTime: status.startTime,
        completedAt: '',
        source: source || '—',
        destination: destination || '—',
        bytes,
        totalBytes,
        progress: getProgressPercent({
            bytes,
            totalBytes,
            percentage: item.percentage,
            isFinished: false,
            isFailed: false,
        }),
        speedLabel: `${formatBytes(getNumber(item.speed))}/s`,
        etaLabel:
            typeof item.eta === 'number' && Number.isFinite(item.eta) && item.eta > 0
                ? formatDuration(item.eta)
                : '—',
        errorText: getJobErrorText(status),
        canStop: true,
    }
}

export function normalizeCheckingRow({
    jobid,
    item,
    status,
    index,
}: {
    jobid: number
    item: NonNullable<JobGroupStats['checking']>[number]
    status: JobStatus
    index: number
}): JobRow {
    const source = getText(item.name)
    return {
        rowKey: `${jobid}:checking:${source || 'checking'}::${index}`,
        id: jobid,
        status: 'running',
        startTime: status.startTime,
        completedAt: '',
        source: source || '—',
        destination: '—',
        bytes: 0,
        totalBytes: getNumber(item.size),
        progress: 0,
        speedLabel: `${formatBytes(0)}/s`,
        etaLabel: 'Checking',
        errorText: getJobErrorText(status),
        canStop: true,
    }
}

export function normalizeTransferredRow({
    jobid,
    item,
    status,
    index,
}: {
    jobid: number
    item: TransferredItem
    status: JobStatus
    index: number
}): JobRow {
    const source = buildPathLabel(item.srcFs, item.name)
    const destination = buildPathLabel(item.dstFs, item.name)
    const bytes = getNumber(item.bytes)
    const totalBytes = getNumber(item.size)
    const itemError = getText(item.error)
    const isFailed = itemError.length > 0
    return {
        rowKey: `${jobid}:transferred:${source || getText(item.name)}:${destination}:${index}`,
        id: jobid,
        status: isFailed ? 'failed' : 'completed',
        startTime: status.startTime,
        completedAt: getText(item.completed_at),
        source: source || '—',
        destination: destination || '—',
        bytes,
        totalBytes,
        progress: getProgressPercent({ bytes, totalBytes, isFinished: true, isFailed }),
        speedLabel: `${formatBytes(0)}/s`,
        etaLabel: isFailed ? 'Stopped' : 'Done',
        errorText: itemError || getJobErrorText(status),
        canStop: false,
    }
}

const statusOrder: Record<JobRow['status'], number> = {
    running: 0,
    failed: 1,
    completed: 2,
}

export function sortJobRows(rows: JobRow[]): JobRow[] {
    return [...rows].sort(
        (a, b) =>
            statusOrder[a.status] - statusOrder[b.status] ||
            getTimestamp(b.completedAt) - getTimestamp(a.completedAt)
    )
}
