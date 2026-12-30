import rclone from '@api/adapters/rc/client'
import { fetchJobsSnapshot } from '@api/adapters/rc/jobs'
import {
    fetchRemotesList,
    fetchRemoteUsage,
    type RemoteWithUsage,
    supportsAbout,
} from '@api/adapters/rc/usage'
import { getRemoteName, getServeAuthLabel } from '@api/adapters/rc/utils'
import { DEFAULT_CAPABILITIES, probeCapabilities } from '@api/capabilities'
import { queryKeys } from '@api/queryKeys'
import { toRecord } from '@shared/lib/record'
import { useQueries, useQuery, useQueryClient } from '@tanstack/react-query'
import { useCallback, useMemo } from 'react'
import {
    getJobAttention,
    getJobLocationLabel,
    getLastErrorJob,
    getRemoteAttention,
    getRemoteErrors,
    getServeAttention,
    type ServeSummary,
} from '../utils/attention'

export function useDashboardModel(checkRemoteUsage = true) {
    const queryClient = useQueryClient()

    const capabilitiesQuery = useQuery({
        queryKey: queryKeys.capabilities(),
        queryFn: probeCapabilities,
        staleTime: Number.POSITIVE_INFINITY,
        retry: false,
    })
    const capabilities = capabilitiesQuery.data ?? DEFAULT_CAPABILITIES

    const remotesListQuery = useQuery({
        queryKey: ['remotes', 'list'],
        queryFn: fetchRemotesList,
    })
    const remotesList = useMemo(() => remotesListQuery.data ?? [], [remotesListQuery.data])

    const usageQueries = useQueries({
        queries: remotesList.map((remote) => ({
            queryKey: ['remotes', 'usage', remote.name] as const,
            queryFn: ({ queryKey: [, , qName] }: { queryKey: readonly string[] }) =>
                fetchRemoteUsage(qName, remote.type),
            staleTime: 5 * 60 * 1000,
            retry: false,
            enabled: checkRemoteUsage || !supportsAbout(remote.type),
        })),
    })

    // Capability-gated: skip mount/serve queries on GHDrive to avoid wasted 501 calls.
    const mountsQuery = useQuery({
        queryKey: ['mounts'],
        enabled: capabilities.supportsMounts,
        queryFn: async () => {
            const response = await rclone('/mount/listmounts')
            return response.mountPoints ?? []
        },
    })

    const servesQuery = useQuery({
        queryKey: ['serves'],
        enabled: capabilities.supportsMounts,
        queryFn: async () => {
            const response = await rclone('/serve/list')
            return response.list ?? []
        },
    })

    const jobsQuery = useQuery({
        queryKey: ['jobs'],
        queryFn: fetchJobsSnapshot,
        refetchInterval: 3000,
    })

    const globalStatsQuery = useQuery({
        queryKey: ['core', 'stats'],
        queryFn: async () => await rclone('/core/stats'),
        refetchInterval: 3000,
    })

    const versionQuery = useQuery({
        queryKey: ['core', 'version'],
        queryFn: async () => await rclone('/core/version'),
        staleTime: Number.POSITIVE_INFINITY,
    })

    const remotes = useMemo((): RemoteWithUsage[] => {
        return remotesList.map((remote, i) => {
            const status = usageQueries[i]?.data
            return {
                ...remote,
                usage: status?.state === 'success' ? status.usage : null,
                reachable: status
                    ? status.state !== 'auth_error' && status.state !== 'error'
                    : true,
            }
        })
    }, [remotesList, usageQueries])

    const mounts = useMemo(() => mountsQuery.data ?? [], [mountsQuery.data])
    const serves = useMemo((): ServeSummary[] => {
        const list = servesQuery.data ?? []
        return list.map((serve) => {
            const params = toRecord(serve.params)
            const fs = typeof params.fs === 'string' ? params.fs : ''
            return {
                id: serve.id,
                address: serve.addr,
                protocol: typeof params.type === 'string' ? params.type : 'unknown',
                remoteName: fs ? getRemoteName(fs) : 'Unknown',
                source: fs,
                auth: getServeAuthLabel(params),
            }
        })
    }, [servesQuery.data])

    const jobs = useMemo(() => jobsQuery.data ?? [], [jobsQuery.data])
    const globalStats = globalStatsQuery.data
    const lastError = typeof globalStats?.lastError === 'string' ? globalStats.lastError.trim() : ''
    const lastErrorJob = useMemo(() => getLastErrorJob(jobs, lastError), [jobs, lastError])
    const lastErrorLocation = useMemo(() => getJobLocationLabel(lastErrorJob), [lastErrorJob])
    const runningJobsCount = new Set(
        jobs.filter((job) => job.status === 'running').map((job) => job.id)
    ).size

    const recentFailedJobs = useMemo(() => getJobAttention(jobs), [jobs])
    const remoteErrors = useMemo(() => getRemoteErrors(remotes), [remotes])
    const remoteAttention = useMemo(() => getRemoteAttention(remotes), [remotes])
    const serveAttention = useMemo(() => getServeAttention(serves), [serves])

    const isFetchingAny =
        remotesListQuery.isFetching ||
        (capabilities.supportsMounts && (servesQuery.isFetching || mountsQuery.isFetching)) ||
        jobsQuery.isFetching ||
        globalStatsQuery.isFetching ||
        versionQuery.isFetching

    const refresh = useCallback(async () => {
        await queryClient.refetchQueries({ type: 'active' })
    }, [queryClient])

    return {
        capabilities,
        remotes,
        mounts,
        serves,
        jobs,
        globalStats,
        version: versionQuery.data?.version ?? null,
        versionPending: versionQuery.isPending,
        lastError,
        lastErrorJob,
        lastErrorLocation,
        runningJobsCount,
        recentFailedJobs,
        remoteErrors,
        remoteAttention,
        serveAttention,
        isFetchingAny,
        remotesListQuery,
        mountsQuery,
        servesQuery,
        jobsQuery,
        globalStatsQuery,
        refresh,
    }
}
