/**
 * Domain types for the Explorer feature.
 * Discriminated unions prevent impossible overlapping modal states.
 */
export interface FileItem {
    rowKey: string
    Name: string
    Path: string
    Size: number
    ModTime: string
    IsDir: boolean
    MimeType?: string
}

export type SortField = 'name' | 'size' | 'modTime' | 'type'
export type SortDirection = 'asc' | 'desc'
export type SortSpec = { field: SortField; dir: SortDirection }

export type ExplorerModal =
    | { type: 'none' }
    | { type: 'mkdir' }
    | { type: 'rename'; item: FileItem }
    | { type: 'delete'; items: FileItem[] }
    | { type: 'move'; items: FileItem[] }
    | { type: 'info'; item: FileItem }

export type TransferMode = 'copy' | 'move'

export interface TransferSource {
    fs: string
    path: string
    name: string
    isDir: boolean
}

export interface TransferResult {
    source: TransferSource
    error?: string
}
