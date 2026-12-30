import { DEFAULT_CAPABILITIES, probeCapabilities } from '@api/capabilities'
import { queryKeys } from '@api/queryKeys'
import { useQuery } from '@tanstack/react-query'
import { useMemo } from 'react'
import { sortFileItems } from '../utils'
import { useDirectoryListing } from './useDirectoryListing'
import { useExplorerRoute } from './useExplorerRoute'
import { useSelection } from './useSelection'

export function useExplorerModel() {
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
        return (
            listing.items.find((item) => !item.IsDir && item.Name === route.previewTarget) ?? null
        )
    }, [listing.items, route.previewTarget])

    const rootLabel = route.isLocalMode ? route.diskPath || 'Local' : route.remoteName || 'Remote'

    return {
        route,
        capabilities,
        listing,
        filteredItems,
        selection,
        previewItem,
        rootLabel,
    }
}
