import { transferStaging } from '@api/transferStaging'
import { useT } from '@shared/lib/i18n'
import { useCallback, useMemo, useState, useSyncExternalStore } from 'react'
import { useNavigate } from 'react-router-dom'
import { toast } from 'sonner'
import type { ExplorerCommandContext } from '../commands'
import type { ExplorerModal, FileItem, TransferMode, TransferSource } from '../types'
import { getFolderHref } from '../utils'
import type { useDirectoryListing } from './useDirectoryListing'
import type { useExplorerRoute } from './useExplorerRoute'
import { useFileActions } from './useFileActions'
import type { useSelection } from './useSelection'

export function useExplorerActions({
    route,
    listing,
    selection,
    readWrite,
    supportsBatch,
}: {
    route: ReturnType<typeof useExplorerRoute>
    listing: ReturnType<typeof useDirectoryListing>
    selection: ReturnType<typeof useSelection>
    readWrite: boolean
    supportsBatch: boolean
}) {
    const t = useT()
    const navigate = useNavigate()
    const actions = useFileActions()
    const [modal, setModal] = useState<ExplorerModal>({ type: 'none' })
    const [isDragging, setIsDragging] = useState(false)

    const staging = useSyncExternalStore(
        transferStaging.subscribe,
        transferStaging.getSnapshot,
        transferStaging.getSnapshot
    )

    const backToSourceHref = useMemo(() => {
        if (!staging.origin) return null
        if (staging.origin.fs === route.currentFs && staging.origin.dir === route.currentPath) {
            return null
        }
        return getFolderHref(staging.origin.fs, staging.origin.dir)
    }, [staging.origin, route.currentFs, route.currentPath])

    const handleOpen = useCallback(
        (item: FileItem) => {
            if (item.IsDir) {
                route.setPath([route.currentPath, item.Name].filter(Boolean).join('/'))
                return
            }
            route.setPreviewTarget(item.Name)
        },
        [route]
    )

    const handleDownload = useCallback(
        (item: FileItem) => {
            const path = [route.currentPath, item.Name].filter(Boolean).join('/')
            actions.downloadMutation.mutate({
                fs: route.currentFs,
                name: item.Name,
                path,
                isDir: item.IsDir,
            })
        },
        [route.currentFs, route.currentPath, actions.downloadMutation]
    )

    const handleStageTransfer = useCallback(
        (items: FileItem[]) => {
            const sources: TransferSource[] = items.map((item) => ({
                fs: route.currentFs,
                path: [route.currentPath, item.Name].filter(Boolean).join('/'),
                name: item.Name,
                isDir: item.IsDir,
            }))
            transferStaging.stage(sources, { fs: route.currentFs, dir: route.currentPath })
            selection.clear()
        },
        [route.currentFs, route.currentPath, selection]
    )

    const handleCancelTransfer = useCallback(() => {
        transferStaging.clear()
        if (!backToSourceHref) return
        toast(t('remotesDetails.transferCancelled'), {
            position: 'bottom-left',
            action: {
                label: t('remotesDetails.backToSource'),
                onClick: () => navigate(backToSourceHref),
            },
        })
    }, [backToSourceHref, navigate, t])

    const handleExecuteTransfer = useCallback(
        (mode: TransferMode) => {
            if (staging.sources.length === 0) return
            actions.transferMutation.mutate(
                {
                    sources: [...staging.sources],
                    dstFs: route.currentFs,
                    dstCurrentPath: route.currentPath,
                    mode,
                },
                {
                    onSuccess: (results) => {
                        const failed = results.filter((r) => r.error)
                        transferStaging.setSources(failed.map((r) => r.source))
                        if (failed.length < results.length) {
                            toast(
                                mode === 'copy'
                                    ? t('remotesDetails.copyStarted')
                                    : t('remotesDetails.moveStarted'),
                                {
                                    position: 'bottom-left',
                                    cancel: {
                                        label: t('remotesDetails.viewTransfers'),
                                        onClick: () => navigate('/transfers'),
                                    },
                                }
                            )
                            void listing.listQuery.refetch()
                        }
                    },
                }
            )
        },
        [
            staging.sources,
            actions.transferMutation,
            route.currentFs,
            route.currentPath,
            navigate,
            listing.listQuery,
            t,
        ]
    )

    const handleCreateFolder = useCallback(
        (name: string) => {
            const path = [route.currentPath, name].filter(Boolean).join('/')
            actions.mkdirMutation.mutate(
                { fs: route.currentFs, path },
                { onSuccess: () => setModal({ type: 'none' }) }
            )
        },
        [route.currentFs, route.currentPath, actions.mkdirMutation]
    )

    const handleRename = useCallback(
        (item: FileItem, newName: string) => {
            const oldPath = [route.currentPath, item.Name].filter(Boolean).join('/')
            const newPath = [route.currentPath, newName].filter(Boolean).join('/')
            actions.renameMutation.mutate(
                { fs: route.currentFs, oldPath, newPath, isDir: item.IsDir },
                { onSuccess: () => setModal({ type: 'none' }) }
            )
        },
        [route.currentFs, route.currentPath, actions.renameMutation]
    )

    const handleDelete = useCallback(
        async (items: FileItem[]) => {
            for (const item of items) {
                const path = [route.currentPath, item.Name].filter(Boolean).join('/')
                await actions.deleteMutation.mutateAsync({
                    fs: route.currentFs,
                    path,
                    isDir: item.IsDir,
                })
            }
            selection.clear()
            setModal({ type: 'none' })
        },
        [route.currentFs, route.currentPath, actions.deleteMutation, selection]
    )

    const makeCommandContext = useCallback(
        (items: readonly FileItem[]): ExplorerCommandContext => ({
            items,
            readWrite,
            supportsBatch,
            open: handleOpen,
            preview: (item) => route.setPreviewTarget(item.Name),
            download: handleDownload,
            requestRename: (item) => setModal({ type: 'rename', item }),
            requestDelete: (list) => setModal({ type: 'delete', items: list }),
            stageTransfer: handleStageTransfer,
            requestMkdir: () => setModal({ type: 'mkdir' }),
        }),
        [readWrite, supportsBatch, handleOpen, route, handleDownload, handleStageTransfer]
    )

    return {
        modal,
        setModal,
        isDragging,
        setIsDragging,
        isMutating: actions.isMutating,
        isTransferPending: actions.transferMutation.isPending,
        transferSources: staging.sources,
        enqueueUploads: actions.enqueueUploads,
        handleOpen,
        handleDownload,
        handleStageTransfer,
        handleRemoveTransferSource: transferStaging.remove,
        handleCancelTransfer,
        handleExecuteTransfer,
        handleCreateFolder,
        handleRename,
        handleDelete,
        makeCommandContext,
    }
}
