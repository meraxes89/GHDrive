import { FolderPlusIcon, SearchIcon, UploadIcon, XIcon } from 'lucide-react'
import { Fragment, useRef } from 'react'
import { RefreshButton } from '@shared/layout/RefreshButton'
import { useT } from '@shared/lib/i18n'
import {
    Breadcrumb,
    BreadcrumbItem,
    BreadcrumbList,
    BreadcrumbPage,
    BreadcrumbSeparator,
} from '@shared/ui/breadcrumb'
import { Button } from '@shared/ui/button'
import {
    InputGroup,
    InputGroupAddon,
    InputGroupButton,
    InputGroupInput,
} from '@shared/ui/input-group'
import type { SortField, SortSpec } from '../types'
import { getPathSegments } from '../utils'

interface ExplorerToolbarProps {
    rootLabel: string
    currentPath: string
    searchQuery: string
    sort: SortSpec
    isFetching: boolean
    isMutating: boolean
    readWrite: boolean
    onNavigatePath: (path: string) => void
    onSearchChange: (value: string) => void
    onSortChange: (field: SortField) => void
    onRefresh: () => void
    onNewFolder: () => void
    onUploadFiles: (files: File[]) => void
}

export function ExplorerToolbar({
    rootLabel,
    currentPath,
    searchQuery,
    sort,
    isFetching,
    isMutating,
    readWrite,
    onNavigatePath,
    onSearchChange,
    onSortChange,
    onRefresh,
    onNewFolder,
    onUploadFiles,
}: ExplorerToolbarProps) {
    const t = useT()
    const fileInputRef = useRef<HTMLInputElement>(null)
    const segments = getPathSegments(currentPath)

    return (
        <div className="space-y-3 border-b px-4 py-3 sm:px-6">
            <div className="flex flex-wrap items-center justify-between gap-3">
                <Breadcrumb className="min-w-0">
                    <BreadcrumbList>
                        <BreadcrumbItem>
                            {segments.length === 0 ? (
                                <BreadcrumbPage>{rootLabel}</BreadcrumbPage>
                            ) : (
                                <button
                                    type="button"
                                    className="cursor-pointer transition-colors hover:text-foreground"
                                    onClick={() => onNavigatePath('')}
                                >
                                    {rootLabel}
                                </button>
                            )}
                        </BreadcrumbItem>
                        {segments.map((segment, index) => {
                            const isLast = index === segments.length - 1
                            const path = segments.slice(0, index + 1).join('/')
                            return (
                                <Fragment key={path}>
                                    <BreadcrumbSeparator />
                                    <BreadcrumbItem>
                                        {isLast ? (
                                            <BreadcrumbPage className="max-w-[14rem] truncate">
                                                {segment}
                                            </BreadcrumbPage>
                                        ) : (
                                            <button
                                                type="button"
                                                className="max-w-[10rem] cursor-pointer truncate transition-colors hover:text-foreground"
                                                onClick={() => onNavigatePath(path)}
                                            >
                                                {segment}
                                            </button>
                                        )}
                                    </BreadcrumbItem>
                                </Fragment>
                            )
                        })}
                    </BreadcrumbList>
                </Breadcrumb>

                <div className="flex flex-wrap items-center gap-2">
                    <RefreshButton isFetching={isFetching} refetch={onRefresh} />
                    {readWrite && (
                        <>
                            <Button
                                size="sm"
                                variant="outline"
                                disabled={isMutating}
                                onClick={onNewFolder}
                            >
                                <FolderPlusIcon className="size-4" />
                                <span className="hidden sm:inline">
                                    {t('remotesDetails.newFolder')}
                                </span>
                            </Button>
                            <Button
                                size="sm"
                                disabled={isMutating}
                                onClick={() => fileInputRef.current?.click()}
                            >
                                <UploadIcon className="size-4" />
                                <span className="hidden sm:inline">
                                    {t('remotesDetails.upload')}
                                </span>
                            </Button>
                            <input
                                ref={fileInputRef}
                                type="file"
                                multiple
                                className="hidden"
                                onChange={(e) => {
                                    const files = Array.from(e.target.files ?? [])
                                    if (files.length > 0) onUploadFiles(files)
                                    e.target.value = ''
                                }}
                            />
                        </>
                    )}
                </div>
            </div>

            <div className="flex flex-wrap items-center gap-2">
                <InputGroup className="min-w-0 flex-1 sm:max-w-xs">
                    <InputGroupAddon align="inline-start">
                        <SearchIcon className="size-3.5 text-muted-foreground" />
                    </InputGroupAddon>
                    <InputGroupInput
                        placeholder="Filter files…"
                        value={searchQuery}
                        onChange={(e) => onSearchChange(e.target.value)}
                    />
                    {searchQuery && (
                        <InputGroupAddon align="inline-end">
                            <InputGroupButton
                                size="icon-xs"
                                aria-label="Clear filter"
                                onClick={() => onSearchChange('')}
                            >
                                <XIcon className="size-3.5" />
                            </InputGroupButton>
                        </InputGroupAddon>
                    )}
                </InputGroup>

                {/* Mobile sort selector (table headers handle sorting on desktop) */}
                <label className="flex items-center gap-1.5 text-xs text-muted-foreground md:hidden">
                    <span>Sort:</span>
                    <select
                        value={sort.field}
                        onChange={(e) => onSortChange(e.target.value as SortField)}
                        className="h-8 border bg-background px-2 text-xs text-foreground"
                    >
                        <option value="name">Name</option>
                        <option value="size">Size</option>
                        <option value="modTime">Modified</option>
                        <option value="type">Type</option>
                    </select>
                </label>
            </div>
        </div>
    )
}
