import { useQuery } from '@tanstack/react-query'
import { useCallback, useMemo, useState } from 'react'
import { useNavigate } from 'react-router-dom'
import { toast } from 'sonner'
import { DEFAULT_CAPABILITIES, probeCapabilities } from '@api/capabilities'
import { queryKeys } from '@api/queryKeys'
import { useT } from '@shared/lib/i18n'
import { Spinner } from '@shared/ui/spinner'
import { ActionModals } from './components/ActionModals'
import { BatchActionBar } from './components/BatchActionBar'
import { DropZoneOverlay } from './components/DropZoneOverlay'
import { ExplorerEmptyState } from './components/EmptyState'
import { ExplorerSidebar } from './components/ExplorerSidebar'
import { ExplorerToolbar } from './components/ExplorerToolbar'
import { FileCardList } from './components/FileCardList'
import { FileTable } from './components/FileTable'
import { PreviewDrawer } from './components/PreviewDrawer'
import { useDirectoryListing } from './hooks/useDirectoryListing'
import { useExplorerRoute } from './hooks/useExplorerRoute'
import { useFileActions } from './hooks/useFileActions'
import { useSelection } from './hooks/useSelection'
import type { ExplorerModal, FileItem, TransferMode, TransferSource } from './types'
import { getFolderHref, getTransferKey, sortFileItems } from './utils'

export function ExplorerPage() {
    const t = useT()
    const navigate = useNavigate()
    const route = useExplorerRoute()

    const capabilitiesQuery = useQuery({
        queryKey: queryKeys.capabilities(),
        queryFn: probeCapabilities,
        staleTime: Number.POSITIVE_INFINITY,
        retry: false,
    })
    const capabilities = capabilitiesQuery.data ?? DEFAULT_CAPABILITIES

    const listing = useDirectoryListing({
        isLocalMode: route.isLocalMode,
        remoteName: route.remoteName,
        diskPath: route.diskPath,
        currentFs: route.currentFs,
        currentPath: route.currentPath,
    })

    const actions = useFileActions()

    const [modal, setModal] = useState<ExplorerModal>({ type: 'none' })
    const [isDragging, setIsDragging] = useState(false)
    const [transferSources, setTransferSources] = useState<TransferSource[]>([])
    const [transferOrigin, setTransferOrigin] = useState<{ fs: string; dir: string } | null>(null)

    const sortedItems = useMemo(
        () => sortFileItems(listing.items, route.sort),
        [listing.items, route.sort]
    )

    const filteredItems = useMemo(() => {
        const q = route.searchQuery.trim().toLowerCase()
        if (!q) return sortedItems
        return sortedItems.filter((item) => item.Name.toLowerCase().includes(q))
    }, [sortedItems, route.searchQuery])

    const scopeKey = `${route.currentFs}\0${route.currentPath}`
    const selection = useSelection(filteredItems, scopeKey)

    const previewItem = useMemo(() => {
        if (!route.previewTarget) return null
        return listing.items.find((item) => !item.IsDir && item.Name === route.previewTarget) ?? null
    }, [listing.items, route.previewTarget])

    const backToSourceHref = useMemo(() => {
        if (!transferOrigin) return null
        if (transferOrigin.fs === route.currentFs && transferOrigin.dir === route.currentPath) {
            return null
        }
        return getFolderHref(transferOrigin.fs, transferOrigin.dir)
    }, [transferOrigin, route.currentFs, route.currentPath])

    const toTransferSource = useCallback(
        (item: FileItem): TransferSource => ({
            fs: route.currentFs,
            path: [route.currentPath, item.Name].filter(Boolean).join('/'),
            name: item.Name,
            isDir: item.IsDir,
        }),
        [route.currentFs, route.currentPath]
    )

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
            setTransferSources(items.map(toTransferSource))
            setTransferOrigin({ fs: route.currentFs, dir: route.currentPath })
            selection.clear()
        },
        [toTransferSource, route.currentFs, route.currentPath, selection]
    )

    const handleRemoveTransferSource = useCallback((source: TransferSource) => {
        const key = getTransferKey(source)
        setTransferSources((prev) => prev.filter((other) => getTransferKey(other) !== key))
    }, [])

    const handleCancelTransfer = useCallback(() => {
        setTransferSources([])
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
            if (transferSources.length === 0) return
            actions.transferMutation.mutate(
                {
                    sources: transferSources,
                    dstFs: route.currentFs,
                    dstCurrentPath: route.currentPath,
                    mode,
                },
                {
                    onSuccess: (results) => {
                        const failed = results.filter((r) => r.error)
                        setTransferSources(failed.map((r) => r.source))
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
        [transferSources, actions.transferMutation, route.currentFs, route.currentPath, navigate, listing.listQuery, t]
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

    const rootLabel = route.isLocalMode ? route.diskPath || 'Local' : route.remoteName || 'Remote'

    return (
        <div
            className="flex min-h-0 flex-1 flex-col lg:flex-row"
            onDragOver={(e) => {
                if (!capabilities.readWrite || !listing.canBrowse) return
                e.preventDefault()
                setIsDragging(true)
            }}
            onDragLeave={(e) => {
                if (e.currentTarget.contains(e.relatedTarget as Node | null)) return
                setIsDragging(false)
            }}
            onDrop={(e) => {
                if (!capabilities.readWrite || !listing.canBrowse) return
                e.preventDefault()
                setIsDragging(false)
                const files = Array.from(e.dataTransfer.files)
                actions.enqueueUploads(route.currentFs, route.currentPath, files)
            }}
        >
            <ExplorerSidebar
                disks={listing.disks}
                remotes={listing.sortedRemotes}
                activeDisk={route.diskPath}
                activeRemote={route.remoteName}
                isLocalMode={route.isLocalMode}
                usage={listing.usage}
                transferSources={transferSources}
                isTransferPending={actions.transferMutation.isPending}
                onRemoveTransferSource={handleRemoveTransferSource}
                onCancelTransfer={handleCancelTransfer}
                onExecuteTransfer={handleExecuteTransfer}
            />

            <section className="flex min-w-0 flex-1 flex-col pb-20 md:pb-6">
                <ExplorerToolbar
                    rootLabel={rootLabel}
                    currentPath={route.currentPath}
                    searchQuery={route.searchQuery}
                    sort={route.sort}
                    isFetching={listing.listQuery.isFetching}
                    isMutating={actions.isMutating}
                    readWrite={capabilities.readWrite}
                    onNavigatePath={route.setPath}
                    onSearchChange={route.setSearchQuery}
                    onSortChange={route.setSort}
                    onRefresh={() => void listing.listQuery.refetch()}
                    onNewFolder={() => setModal({ type: 'mkdir' })}
                    onUploadFiles={(files) =>
                        actions.enqueueUploads(route.currentFs, route.currentPath, files)
                    }
                />

                <div className="flex-1 overflow-y-auto">
                    {!listing.canBrowse ? (
                        <ExplorerEmptyState
                            title={listing.remoteNotFound ? 'Remote not found' : 'Select a storage location'}
                            description="Choose a remote or local folder from the sidebar to start browsing."
                        />
                    ) : listing.listQuery.isLoading ? (
                        <div className="flex items-center justify-center py-16">
                            <Spinner className="size-6" />
                        </div>
                    ) : listing.listQuery.isError ? (
                        <ExplorerEmptyState
                            title="Failed to load directory"
                            description={
                                listing.listQuery.error instanceof Error
                                    ? listing.listQuery.error.message
                                    : 'Unknown error'
                            }
                            actionLabel="Retry"
                            onAction={() => void listing.listQuery.refetch()}
                        />
                    ) : filteredItems.length === 0 ? (
                        <ExplorerEmptyState
                            title={route.searchQuery ? 'No matching files' : 'This folder is empty'}
                            description={
                                route.searchQuery
                                    ? 'Try clearing or changing your filter.'
                                    : undefined
                            }
                        />
                    ) : (
                        <>
                            <FileTable
                                items={filteredItems}
                                sort={route.sort}
                                selectedIds={selection.selectedIds}
                                allSelected={selection.allSelected}
                                readWrite={capabilities.readWrite}
                                isMutating={actions.isMutating}
                                onSort={route.setSort}
                                onToggleSelect={selection.toggle}
                                onToggleAll={selection.toggleAll}
                                onOpen={handleOpen}
                                onDownload={handleDownload}
                                onRename={(item) => setModal({ type: 'rename', item })}
                                onDelete={(item) => setModal({ type: 'delete', items: [item] })}
                                onStageTransfer={(item) => handleStageTransfer([item])}
                            />
                            <FileCardList
                                items={filteredItems}
                                selectedIds={selection.selectedIds}
                                readWrite={capabilities.readWrite}
                                isMutating={actions.isMutating}
                                onToggleSelect={selection.toggle}
                                onOpen={handleOpen}
                                onDownload={handleDownload}
                                onRename={(item) => setModal({ type: 'rename', item })}
                                onDelete={(item) => setModal({ type: 'delete', items: [item] })}
                                onStageTransfer={(item) => handleStageTransfer([item])}
                            />
                        </>
                    )}
                </div>
            </section>

            <BatchActionBar
                selectedCount={selection.selectedCount}
                readWrite={capabilities.readWrite}
                onStageTransfer={() => handleStageTransfer(selection.selectedItems)}
                onDelete={() => setModal({ type: 'delete', items: selection.selectedItems })}
                onClear={selection.clear}
            />

            <ActionModals
                modal={modal}
                isPending={actions.isMutating}
                onClose={() => setModal({ type: 'none' })}
                onCreateFolder={handleCreateFolder}
                onRename={handleRename}
                onDelete={(items) => void handleDelete(items)}
            />

            <PreviewDrawer
                item={previewItem}
                onClose={() => route.setPreviewTarget(null)}
                onDownload={handleDownload}
            />

            <DropZoneOverlay visible={isDragging} />
        </div>
    )
}
