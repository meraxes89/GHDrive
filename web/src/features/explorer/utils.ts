import { getFileCategory, getFileExtension } from '@shared/lib/fileTypes'
import {
    ArchiveIcon,
    DownloadIcon,
    FileIcon,
    FileImageIcon,
    FileSpreadsheetIcon,
    FileTextIcon,
    HardDriveIcon,
    HouseIcon,
    ImageIcon,
    MonitorIcon,
    MusicIcon,
    UsbIcon,
    VideoIcon,
} from 'lucide-react'
import type { FileItem, SortSpec, TransferSource } from './types'

export function normalizePath(pathParam: string | null | undefined): string {
    if (!pathParam) return ''
    return pathParam
        .split('/')
        .map((s) => s.trim())
        .filter(Boolean)
        .join('/')
}

export function getPathSegments(path: string): string[] {
    const normalized = normalizePath(path)
    if (!normalized) return []
    return normalized.split('/')
}

export function buildRemotePathHref(remoteName: string, path: string): string {
    const normalized = normalizePath(path)
    if (!normalized) return `/remotes/${remoteName}`
    const query = new URLSearchParams({ path: normalized })
    return `/remotes/${remoteName}?${query.toString()}`
}

export function buildLocalPathHref(disk: string, path: string): string {
    const params = new URLSearchParams({ disk })
    const normalized = normalizePath(path)
    if (normalized) params.set('path', normalized)
    return `/local?${params}`
}

export function getDiskLabel(disk: string): string {
    const last = disk.split(/[/\\]/).filter(Boolean).pop()
    return last ?? disk
}

export function getDiskIcon(disk: string) {
    const last = disk.split(/[/\\]/).filter(Boolean).pop()?.toLowerCase()
    switch (last) {
        case 'desktop':
            return { icon: MonitorIcon, className: 'text-sky-400' }
        case 'documents':
            return { icon: FileTextIcon, className: 'text-blue-400' }
        case 'downloads':
            return { icon: DownloadIcon, className: 'text-green-400' }
        case 'music':
            return { icon: MusicIcon, className: 'text-pink-400' }
        case 'pictures':
            return { icon: ImageIcon, className: 'text-purple-400' }
        case 'videos':
        case 'movies':
            return { icon: VideoIcon, className: 'text-red-400' }
    }
    if (disk === '/' || /^[A-Z]:[\\/]?$/i.test(disk)) {
        return { icon: HardDriveIcon, className: 'text-zinc-400' }
    }
    if (/[\\/](?:media|Volumes|mnt)[\\/]/i.test(disk)) {
        return { icon: UsbIcon, className: 'text-orange-400' }
    }
    return { icon: HouseIcon, className: 'text-amber-400' }
}

export function getFileTypeIcon(name: string) {
    switch (getFileCategory(name)) {
        case 'pdf':
            return { icon: FileTextIcon, className: 'bg-rose-500/10 text-rose-600' }
        case 'spreadsheet':
            return { icon: FileSpreadsheetIcon, className: 'bg-emerald-500/10 text-emerald-600' }
        case 'image':
            return { icon: FileImageIcon, className: 'bg-sky-500/10 text-sky-600' }
        case 'video':
            return { icon: VideoIcon, className: 'bg-violet-500/10 text-violet-600' }
        case 'audio':
            return { icon: MusicIcon, className: 'bg-pink-500/10 text-pink-600' }
        case 'archive':
            return { icon: ArchiveIcon, className: 'bg-amber-500/10 text-amber-600' }
        case 'text':
            return { icon: FileTextIcon, className: 'bg-blue-500/10 text-blue-600' }
        default:
            return { icon: FileIcon, className: 'bg-muted text-muted-foreground' }
    }
}

export function formatModTime(modTime: string | undefined): string {
    if (!modTime) return '\u2014'
    try {
        const date = new Date(modTime)
        if (Number.isNaN(date.getTime())) return '\u2014'
        return date.toLocaleDateString(undefined, {
            month: 'short',
            day: 'numeric',
            year: 'numeric',
        })
    } catch {
        return '\u2014'
    }
}

export function buildServeUrl(rcUrl: string, serveAddr: string): string {
    const parsed = new URL(rcUrl.trim().replace(/\/+$/, ''))
    const portMatch = serveAddr.match(/:(\d+)$/)
    if (!portMatch) throw new Error('Could not parse serve address')
    return `${parsed.protocol}//${parsed.hostname}:${portMatch[1]}`
}

function getModTimeValue(modTime: string): number {
    const time = new Date(modTime).getTime()
    return Number.isNaN(time) ? 0 : time
}

/** Folders always come first; ties fall back to name. */
export function sortFileItems(items: FileItem[], sort: SortSpec): FileItem[] {
    const multiplier = sort.dir === 'asc' ? 1 : -1
    return [...items].sort((a, b) => {
        if (a.IsDir !== b.IsDir) return a.IsDir ? -1 : 1
        let difference = 0
        if (sort.field === 'size' && !a.IsDir) {
            difference = a.Size - b.Size
        } else if (sort.field === 'modTime') {
            difference = getModTimeValue(a.ModTime) - getModTimeValue(b.ModTime)
        } else if (sort.field === 'type' && !a.IsDir) {
            difference = getFileExtension(a.Name).localeCompare(getFileExtension(b.Name))
        }
        if (difference !== 0) return difference * multiplier
        const nameDifference = a.Name.localeCompare(b.Name)
        return sort.field === 'name' ? nameDifference * multiplier : nameDifference
    })
}

export function getTransferKey(source: TransferSource): string {
    return JSON.stringify([source.fs, source.path])
}

export function getSourceDir(source: TransferSource): string {
    return source.path.split('/').slice(0, -1).join('/')
}

export function groupBySourceFolder(sources: TransferSource[]) {
    const groups = new Map<
        string,
        { key: string; fs: string; dir: string; sources: TransferSource[] }
    >()
    for (const source of sources) {
        const dir = getSourceDir(source)
        const key = JSON.stringify([source.fs, dir])
        const group = groups.get(key) ?? { key, fs: source.fs, dir, sources: [] }
        group.sources.push(source)
        groups.set(key, group)
    }
    return [...groups.values()]
}

export function getFolderHref(fs: string, dir: string): string {
    return fs.startsWith('/')
        ? buildLocalPathHref(fs.replace(/\/$/, ''), dir)
        : buildRemotePathHref(fs.replace(/:$/, ''), dir)
}
