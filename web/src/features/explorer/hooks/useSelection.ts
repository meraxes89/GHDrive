import { useCallback, useEffect, useMemo, useRef, useState } from 'react'

/**
 * Pure batch-selection hook for Explorer rows.
 * - Supports toggle, range shift-select, select-all, and clear.
 * - Resets deterministically whenever scopeKey (fs + path) changes.
 * - Prunes IDs that no longer exist after directory refetch.
 */
export function useSelection<T extends { rowKey: string }>(items: readonly T[], scopeKey: string) {
    const [selectedIds, setSelectedIds] = useState<Set<string>>(() => new Set())
    const anchorIdRef = useRef<string | null>(null)
    const prevScopeRef = useRef(scopeKey)

    useEffect(() => {
        if (prevScopeRef.current !== scopeKey) {
            prevScopeRef.current = scopeKey
            anchorIdRef.current = null
            setSelectedIds(new Set())
        }
    }, [scopeKey])

    useEffect(() => {
        setSelectedIds((prev) => {
            if (prev.size === 0) return prev
            const validIds = new Set(items.map((item) => item.rowKey))
            let pruned = false
            const next = new Set<string>()
            for (const id of prev) {
                if (validIds.has(id)) {
                    next.add(id)
                } else {
                    pruned = true
                }
            }
            return pruned ? next : prev
        })
    }, [items])

    const toggle = useCallback(
        (rowKey: string, shiftKey = false) => {
            setSelectedIds((prev) => {
                const next = new Set(prev)
                if (shiftKey && anchorIdRef.current) {
                    const start = items.findIndex((item) => item.rowKey === anchorIdRef.current)
                    const end = items.findIndex((item) => item.rowKey === rowKey)
                    if (start >= 0 && end >= 0) {
                        const [lo, hi] = start <= end ? [start, end] : [end, start]
                        for (let i = lo; i <= hi; i++) {
                            next.add(items[i].rowKey)
                        }
                        return next
                    }
                }
                if (next.has(rowKey)) {
                    next.delete(rowKey)
                } else {
                    next.add(rowKey)
                }
                anchorIdRef.current = rowKey
                return next
            })
        },
        [items]
    )

    const toggleAll = useCallback(() => {
        setSelectedIds((prev) => {
            if (items.length === 0) return prev
            if (prev.size === items.length) {
                anchorIdRef.current = null
                return new Set()
            }
            return new Set(items.map((item) => item.rowKey))
        })
    }, [items])

    const clear = useCallback(() => {
        anchorIdRef.current = null
        setSelectedIds(new Set())
    }, [])

    const selectedItems = useMemo(
        () => items.filter((item) => selectedIds.has(item.rowKey)),
        [items, selectedIds]
    )

    return {
        selectedIds,
        selectedItems,
        selectedCount: selectedIds.size,
        allSelected: items.length > 0 && selectedIds.size === items.length,
        toggle,
        toggleAll,
        clear,
    }
}
