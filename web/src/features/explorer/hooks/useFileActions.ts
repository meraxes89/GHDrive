import rclone, { rcloneAsync } from '@api/adapters/rc/client'
import { getApiAuth } from '@api/client'
import { queryKeys } from '@api/queryKeys'
import { uploadQueue } from '@api/uploadQueue'
import { useT } from '@shared/lib/i18n'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { toast } from 'sonner'
import type { TransferMode, TransferResult, TransferSource } from '../types'
import { buildServeUrl, getSourceDir } from '../utils'

async function executeSingleTransfer(
    source: TransferSource,
    dstFs: string,
    dstCurrentPath: string,
    mode: TransferMode
) {
    const dstPath = [dstCurrentPath, source.name].filter(Boolean).join('/')

    if (source.isDir) {
        await rclone('/operations/mkdir', { body: { fs: dstFs, remote: dstPath } })
        const syncBody = {
            srcFs: `${source.fs}${source.path}`,
            dstFs: `${dstFs}${dstPath}`,
            createEmptySrcDirs: true,
        }
        const result =
            mode === 'copy'
                ? await rcloneAsync('/sync/copy', { body: syncBody })
                : await rcloneAsync('/sync/move', { body: syncBody })

        const jobid = result.jobid
        if (!jobid) throw new Error('No job ID returned')
        await new Promise((resolve) => setTimeout(resolve, 1000))
        const status = await rclone('/job/status', { body: { jobid } }).catch(() => null)
        if (!status) throw new Error('Could not verify job status')
        if (status.error) throw new Error(status.error)
        return jobid
    }

    const fileBody = {
        srcFs: `${source.fs}${getSourceDir(source)}`,
        srcRemote: source.name,
        dstFs: `${dstFs}${dstCurrentPath}`,
        dstRemote: source.name,
    }
    const result =
        mode === 'copy'
            ? await rcloneAsync('/operations/copyfile', { body: fileBody })
            : await rcloneAsync('/operations/movefile', { body: fileBody })

    const jobid = result.jobid
    if (!jobid) throw new Error('No job ID returned')
    await new Promise((resolve) => setTimeout(resolve, 1000))
    const status = await rclone('/job/status', { body: { jobid } }).catch(() => null)
    if (!status) throw new Error('Could not verify job status')
    if (status.error) throw new Error(status.error)
    return jobid
}

export function useFileActions() {
    const t = useT()
    const queryClient = useQueryClient()

    const deleteMutation = useMutation({
        mutationFn: async ({ fs, path, isDir }: { fs: string; path: string; isDir: boolean }) => {
            if (isDir) {
                await rclone('/operations/purge', { body: { fs, remote: path } })
            } else {
                await rclone('/operations/deletefile', { body: { fs, remote: path } })
            }
        },
        onSuccess: (_data, { fs, path }) => {
            const parentPath = path.split('/').slice(0, -1).join('/')
            void queryClient.invalidateQueries({
                queryKey: queryKeys.explorer.list(fs, parentPath),
            })
        },
        onError: (error) => {
            toast.error(error instanceof Error ? error.message : t('common.unknownError'))
        },
    })

    const mkdirMutation = useMutation({
        mutationFn: async ({ fs, path }: { fs: string; path: string }) => {
            await rclone('/operations/mkdir', { body: { fs, remote: path } })
        },
        onSuccess: (_data, { fs, path }) => {
            const parentPath = path.split('/').slice(0, -1).join('/')
            void queryClient.invalidateQueries({
                queryKey: queryKeys.explorer.list(fs, parentPath),
            })
        },
        onError: (error) => {
            toast.error(error instanceof Error ? error.message : t('common.unknownError'))
        },
    })

    const renameMutation = useMutation({
        mutationFn: async ({
            fs,
            oldPath,
            newPath,
            isDir,
        }: {
            fs: string
            oldPath: string
            newPath: string
            isDir: boolean
        }) => {
            if (isDir) {
                await rcloneAsync('/sync/move', {
                    body: { srcFs: `${fs}${oldPath}`, dstFs: `${fs}${newPath}` },
                })
            } else {
                await rcloneAsync('/operations/movefile', {
                    body: { srcFs: fs, srcRemote: oldPath, dstFs: fs, dstRemote: newPath },
                })
            }
        },
        onSuccess: (_data, { fs, oldPath }) => {
            const parentPath = oldPath.split('/').slice(0, -1).join('/')
            void queryClient.invalidateQueries({
                queryKey: queryKeys.explorer.list(fs, parentPath),
            })
        },
        onError: (error) => {
            toast.error(error instanceof Error ? error.message : t('common.unknownError'))
        },
    })

    const downloadMutation = useMutation({
        mutationFn: async ({
            fs,
            name,
            path,
            isDir,
        }: {
            fs: string
            name: string
            path: string
            isDir: boolean
        }) => {
            const result = await rclone('/serve/start', {
                body: { type: 'http', fs, addr: ':0', allow_origin: '*' },
            })
            const { id: serveId, addr: serveAddr } = result
            try {
                const { url } = getApiAuth()
                const serveBaseUrl = buildServeUrl(url, serveAddr)
                const downloadUrl = isDir
                    ? `${serveBaseUrl}/${path}/?download=zip`
                    : `${serveBaseUrl}/${path}`
                const response = await fetch(downloadUrl)
                if (!response.ok) {
                    throw new Error(`Download failed: ${response.status} ${response.statusText}`)
                }
                const blob = await response.blob()
                const objectUrl = URL.createObjectURL(blob)
                const a = document.createElement('a')
                a.href = objectUrl
                a.download = isDir ? `${name}.zip` : name
                document.body.appendChild(a)
                a.click()
                document.body.removeChild(a)
                URL.revokeObjectURL(objectUrl)
            } finally {
                try {
                    await rclone('/serve/stop', { body: { id: serveId } })
                } catch {}
            }
        },
        onError: (error) => {
            toast.error(
                t('remotesDetails.downloadError', {
                    message: error instanceof Error ? error.message : t('common.unknownError'),
                })
            )
        },
    })

    const transferMutation = useMutation({
        mutationFn: ({
            sources,
            dstFs,
            dstCurrentPath,
            mode,
        }: {
            sources: TransferSource[]
            dstFs: string
            dstCurrentPath: string
            mode: TransferMode
        }) =>
            Promise.all(
                sources.map((source) =>
                    executeSingleTransfer(source, dstFs, dstCurrentPath, mode).then(
                        (): TransferResult => ({ source }),
                        (error: unknown): TransferResult => ({
                            source,
                            error:
                                error instanceof Error ? error.message : t('common.unknownError'),
                        })
                    )
                )
            ),
    })

    const enqueueUploads = (fs: string, path: string, files: File[]) => {
        if (files.length === 0) return
        uploadQueue.enqueue(fs, path, files)
        toast.success(`Queued ${files.length} upload${files.length === 1 ? '' : 's'}`)
    }

    const isMutating =
        deleteMutation.isPending ||
        mkdirMutation.isPending ||
        renameMutation.isPending ||
        downloadMutation.isPending ||
        transferMutation.isPending

    return {
        deleteMutation,
        mkdirMutation,
        renameMutation,
        downloadMutation,
        transferMutation,
        enqueueUploads,
        isMutating,
    }
}
