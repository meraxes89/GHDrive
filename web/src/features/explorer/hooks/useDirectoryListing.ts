import { useQuery } from '@tanstack/react-query'
import { useMemo } from 'react'
import rclone from '@api/adapters/rc/client'
import { fetchLocalUsage, fetchRemotesList, fetchRemoteUsage } from '@api/adapters/rc/usage'
import { queryKeys } from '@api/queryKeys'
import type { FileItem } from '../types'

interface UseDirectoryListingParams {
    isLocalMode: boolean
    remoteName: string
    diskPath: string
    currentFs: string
    currentPath: string
}

export function useDirectoryListing({
    isLocalMode,
    remoteName,
    diskPath,
    currentFs,
    currentPath,
}: UseDirectoryListingParams) {
    const disksQuery = useQuery({
        queryKey: queryKeys.core.disks(),
        queryFn: () => rclone('/core/disks'),
    })
    const disks = useMemo(() => disksQuery.data?.disks ?? [], [disksQuery.data])

    const remotesListQuery = useQuery({
        queryKey: queryKeys.remotes.list(),
        queryFn: fetchRemotesList,
    })
    const remotes = useMemo(() => remotesListQuery.data ?? [], [remotesListQuery.data])
    const remoteNames = useMemo(() => remotes.map((r) => r.name), [remotes])
    const sortedRemotes = useMemo(
        () => [...remoteNames].sort((a, b) => a.localeCompare(b)),
        [remoteNames]
    )

    const remoteExists =
        Boolean(remoteName) && (!remotesListQuery.isSuccess || remoteNames.includes(remoteName))
    const canBrowse = remoteExists || (isLocalMode && Boolean(diskPath))

    const listQuery = useQuery({
        queryKey: queryKeys.explorer.list(currentFs, currentPath),
        queryFn: async ({ signal }) => {
            const response = await rclone('/operations/list', {
                body: { fs: currentFs, remote: currentPath, opt: { noMimeType: true } },
                signal,
            })
            const rawList = response.list ?? []
            return rawList.map((item, index): FileItem => {
                const name = String(item.Name ?? '')
                const path = String(item.Path ?? name)
                const size = Number(item.Size ?? 0)
                const modTime = String(item.ModTime ?? '')
                const isDir = Boolean(item.IsDir || item.IsBucket)
                const id = String(item.ID ?? '')
                const origId = String(item.OrigID ?? '')
                const encryptedPath = String(item.EncryptedPath ?? '')

                return {
                    rowKey: JSON.stringify([
                        currentFs,
                        currentPath,
                        id,
                        origId,
                        encryptedPath,
                        path,
                        name,
                        modTime,
                        size,
                        isDir ? 'dir' : 'file',
                        index,
                    ]),
                    Name: name,
                    Path: path,
                    Size: size,
                    ModTime: modTime,
                    IsDir: isDir,
                    MimeType: item.MimeType ? String(item.MimeType) : undefined,
                }
            })
        },
        enabled: canBrowse,
    })

    const usageKey = isLocalMode ? diskPath : remoteName
    const usageQuery = useQuery({
        queryKey: queryKeys.explorer.usage(usageKey),
        queryFn: () =>
            isLocalMode
                ? fetchLocalUsage(usageKey)
                : fetchRemoteUsage(
                      usageKey,
                      remotes.find((r) => r.name === usageKey)?.type ?? 'unknown'
                  ),
        enabled: isLocalMode ? Boolean(diskPath) : remoteExists,
        staleTime: 5 * 60 * 1000,
        retry: false,
    })

    const usage = useMemo(() => {
        const data = usageQuery.data
        return data?.state === 'success' ? data.usage : null
    }, [usageQuery.data])

    const remoteNotFound =
        !isLocalMode &&
        remotesListQuery.isSuccess &&
        remoteName !== '' &&
        !sortedRemotes.includes(remoteName)

    return {
        disks,
        sortedRemotes,
        canBrowse,
        remoteNotFound,
        usage,
        items: useMemo(() => listQuery.data ?? [], [listQuery.data]),
        listQuery,
        remotesListQuery,
    }
}
