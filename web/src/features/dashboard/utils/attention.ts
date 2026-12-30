import type { JobRow } from '@api/adapters/rc/jobs'
import type { RemoteWithUsage } from '@api/adapters/rc/usage'

export interface ServeSummary {
    id: string
    address: string
    protocol: string
    remoteName: string
    source: string
    auth: string
}

export interface AttentionItem {
    title: string
    description: string
    meta?: string
}

export function getRemoteErrors(remotes: RemoteWithUsage[]): AttentionItem[] {
    return remotes
        .filter((remote) => !remote.reachable)
        .map((remote) => ({
            title: remote.name,
            description: 'Not reachable',
        }))
}

export function getRemoteAttention(remotes: RemoteWithUsage[]): AttentionItem[] {
    return remotes
        .filter((remote) => {
            const percent = remote.usage?.barPercent ?? 0
            const threshold = remote.type === 'local' ? 99 : 85
            return percent >= threshold
        })
        .sort((a, b) => (b.usage?.barPercent ?? 0) - (a.usage?.barPercent ?? 0))
        .map((remote) => ({
            title: remote.name,
            description: `${remote.usage?.percentLabel ?? '--'} used`,
        }))
}

export function getServeAttention(serves: ServeSummary[]): AttentionItem[] {
    return serves
        .filter((serve) => serve.auth === 'none')
        .map((serve) => ({
            title: `${serve.protocol.toUpperCase()} · ${serve.remoteName}`,
            description: serve.address,
        }))
}

export function getJobAttention(jobs: JobRow[]): AttentionItem[] {
    const seen = new Set<number>()
    return jobs
        .filter((job) => job.status === 'failed')
        .sort((a, b) => getJobStartTime(b.startTime) - getJobStartTime(a.startTime))
        .flatMap((job) => {
            if (seen.has(job.id)) return []
            seen.add(job.id)
            return [
                {
                    title: `Job #${job.id}`,
                    description: job.errorText || 'Job failed',
                    meta: job.startTime,
                },
            ]
        })
}

export function getLastErrorJob(jobs: JobRow[], lastError: string): JobRow | null {
    if (!lastError) return null
    const jobsWithErrors = jobs
        .filter((job) => job.errorText.trim().length > 0)
        .sort((a, b) => getJobStartTime(b.startTime) - getJobStartTime(a.startTime))
    const matchedJob = jobsWithErrors.find((job) => jobMatchesLastError(job.errorText, lastError))
    if (matchedJob) return matchedJob
    return jobsWithErrors.length === 1 ? jobsWithErrors[0] : null
}

export function jobMatchesLastError(jobErrorText: string, lastError: string): boolean {
    const normalizedJobError = jobErrorText.trim()
    if (!normalizedJobError) return false
    if (normalizedJobError === lastError) return true
    return normalizedJobError.split('\n').some((line) => {
        const trimmed = line.trim()
        return (
            trimmed === lastError ||
            trimmed.endsWith(`: ${lastError}`) ||
            trimmed.includes(lastError) ||
            lastError.includes(trimmed)
        )
    })
}

export function getJobLocationLabel(job: JobRow | null): string {
    if (!job) return ''
    if (job.source !== '—' && job.destination !== '—') {
        return `${job.source} -> ${job.destination}`
    }
    if (job.source !== '—') return job.source
    if (job.destination !== '—') return job.destination
    return ''
}

export function getJobStartTime(value: string): number {
    const timestamp = new Date(value).getTime()
    return Number.isFinite(timestamp) ? timestamp : 0
}
