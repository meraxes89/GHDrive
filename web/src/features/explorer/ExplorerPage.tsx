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
import { useExplorerActions } from './hooks/useExplorerActions'
import { useExplorerModel } from './hooks/useExplorerModel'

export function ExplorerPage() {
    const model = useExplorerModel()
    const { route, capabilities, listing, filteredItems, selection, previewItem, rootLabel } = model

    const actions = useExplorerActions({
        route,
        listing,
        selection,
        readWrite: capabilities.readWrite,
        supportsBatch: capabilities.supportsBatch,
    })

    return (
        <section
            aria-label="File explorer"
            className="flex min-h-0 flex-1 flex-col lg:flex-row"
            onDragOver={(e) => {
                if (!capabilities.readWrite || !listing.canBrowse) return
                e.preventDefault()
                actions.setIsDragging(true)
            }}
            onDragLeave={(e) => {
                if (e.currentTarget.contains(e.relatedTarget as Node | null)) return
                actions.setIsDragging(false)
            }}
            onDrop={(e) => {
                if (!capabilities.readWrite || !listing.canBrowse) return
                e.preventDefault()
                actions.setIsDragging(false)
                actions.enqueueUploads(
                    route.currentFs,
                    route.currentPath,
                    Array.from(e.dataTransfer.files)
                )
            }}
        >
            <ExplorerSidebar
                disks={listing.disks}
                remotes={listing.sortedRemotes}
                activeDisk={route.diskPath}
                activeRemote={route.remoteName}
                isLocalMode={route.isLocalMode}
                usage={listing.usage}
                transferSources={[...actions.transferSources]}
                isTransferPending={actions.isTransferPending}
                onRemoveTransferSource={actions.handleRemoveTransferSource}
                onCancelTransfer={actions.handleCancelTransfer}
                onExecuteTransfer={actions.handleExecuteTransfer}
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
                    onNewFolder={() => actions.setModal({ type: 'mkdir' })}
                    onUploadFiles={(files) =>
                        actions.enqueueUploads(route.currentFs, route.currentPath, files)
                    }
                />

                <div className="flex-1 overflow-y-auto">
                    {!listing.canBrowse ? (
                        <ExplorerEmptyState
                            title={
                                listing.remoteNotFound
                                    ? 'Remote not found'
                                    : 'Select a storage location'
                            }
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
                                onOpen={actions.handleOpen}
                                onDownload={actions.handleDownload}
                                onRename={(item) => actions.setModal({ type: 'rename', item })}
                                onDelete={(item) =>
                                    actions.setModal({ type: 'delete', items: [item] })
                                }
                                onStageTransfer={(item) => actions.handleStageTransfer([item])}
                            />
                            <FileCardList
                                items={filteredItems}
                                selectedIds={selection.selectedIds}
                                readWrite={capabilities.readWrite}
                                isMutating={actions.isMutating}
                                onToggleSelect={selection.toggle}
                                onOpen={actions.handleOpen}
                                onDownload={actions.handleDownload}
                                onRename={(item) => actions.setModal({ type: 'rename', item })}
                                onDelete={(item) =>
                                    actions.setModal({ type: 'delete', items: [item] })
                                }
                                onStageTransfer={(item) => actions.handleStageTransfer([item])}
                            />
                        </>
                    )}
                </div>
            </section>

            <BatchActionBar
                selectedCount={selection.selectedCount}
                readWrite={capabilities.readWrite}
                onStageTransfer={() => actions.handleStageTransfer(selection.selectedItems)}
                onDelete={() =>
                    actions.setModal({ type: 'delete', items: selection.selectedItems })
                }
                onClear={selection.clear}
            />

            <ActionModals
                modal={actions.modal}
                isPending={actions.isMutating}
                onClose={() => actions.setModal({ type: 'none' })}
                onCreateFolder={actions.handleCreateFolder}
                onRename={actions.handleRename}
                onDelete={(items) => void actions.handleDelete(items)}
            />

            <PreviewDrawer
                item={previewItem}
                onClose={() => route.setPreviewTarget(null)}
                onDownload={actions.handleDownload}
            />

            <DropZoneOverlay visible={actions.isDragging} />
        </section>
    )
}
