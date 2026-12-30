import { useCallback, useMemo } from 'react'
import { useLocation, useParams, useSearchParams } from 'react-router-dom'
import type { SortDirection, SortField, SortSpec } from '../types'
import { normalizePath } from '../utils'

const VALID_SORT_FIELDS = new Set<SortField>(['name', 'size', 'modTime', 'type'])

function parseSort(fieldParam: string | null, dirParam: string | null): SortSpec {
    const field: SortField =
        fieldParam && VALID_SORT_FIELDS.has(fieldParam as SortField)
            ? (fieldParam as SortField)
            : 'name'
    const dir: SortDirection = dirParam === 'desc' ? 'desc' : 'asc'
    return { field, dir }
}

/**
 * URL-owned Explorer state:
 *   path, ?sort=name&dir=asc&q=...&preview=<fileName>
 * Browser back closes preview or steps up directories; refresh restores exact view.
 */
export function useExplorerRoute() {
    const location = useLocation()
    const { remoteName = '' } = useParams()
    const [searchParams, setSearchParams] = useSearchParams()

    const isLocalMode = location.pathname === '/local'
    const diskPath = searchParams.get('disk') ?? ''
    const currentFs = isLocalMode ? diskPath.replace(/\/?$/, '/') : `${remoteName}:`
    const currentPath = useMemo(() => normalizePath(searchParams.get('path')), [searchParams])
    const searchQuery = searchParams.get('q') ?? ''
    const previewTarget = searchParams.get('preview')

    const sort = useMemo(
        () => parseSort(searchParams.get('sort'), searchParams.get('dir')),
        [searchParams]
    )

    const setPath = useCallback(
        (path: string) => {
            const normalized = normalizePath(path)
            setSearchParams((prev) => {
                const next = new URLSearchParams(prev)
                next.delete('preview')
                if (normalized) {
                    next.set('path', normalized)
                } else {
                    next.delete('path')
                }
                return next
            })
        },
        [setSearchParams]
    )

    const setSort = useCallback(
        (field: SortField) => {
            setSearchParams(
                (prev) => {
                    const next = new URLSearchParams(prev)
                    const current = parseSort(prev.get('sort'), prev.get('dir'))
                    const nextDir: SortDirection =
                        current.field === field
                            ? current.dir === 'asc'
                                ? 'desc'
                                : 'asc'
                            : field === 'name' || field === 'type'
                              ? 'asc'
                              : 'desc'
                    if (field === 'name' && nextDir === 'asc') {
                        next.delete('sort')
                        next.delete('dir')
                    } else {
                        next.set('sort', field)
                        next.set('dir', nextDir)
                    }
                    return next
                },
                { replace: true }
            )
        },
        [setSearchParams]
    )

    const setSearchQuery = useCallback(
        (value: string) => {
            setSearchParams(
                (prev) => {
                    const next = new URLSearchParams(prev)
                    if (value) {
                        next.set('q', value)
                    } else {
                        next.delete('q')
                    }
                    return next
                },
                { replace: true }
            )
        },
        [setSearchParams]
    )

    const setPreviewTarget = useCallback(
        (fileName: string | null) => {
            setSearchParams((prev) => {
                const next = new URLSearchParams(prev)
                if (fileName) {
                    next.set('preview', fileName)
                } else {
                    next.delete('preview')
                }
                return next
            })
        },
        [setSearchParams]
    )

    return {
        isLocalMode,
        remoteName,
        diskPath,
        currentFs,
        currentPath,
        sort,
        searchQuery,
        previewTarget,
        setPath,
        setSort,
        setSearchQuery,
        setPreviewTarget,
    }
}
