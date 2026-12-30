/**
 * Pure file classification seam for icons and future lazy preview viewers.
 * Zero React, DOM, or transport dependencies.
 */
export type PreviewKind = 'image' | 'video' | 'audio' | 'pdf' | 'text' | 'none'

export type FileCategory =
    | 'pdf'
    | 'spreadsheet'
    | 'image'
    | 'video'
    | 'audio'
    | 'archive'
    | 'text'
    | 'other'

// Active HTML/SVG are intentionally excluded from inline preview kind='image'/'text'
// on the authenticated GUI origin to prevent XSS.
const SAFE_IMAGE_EXTS = new Set(['jpg', 'jpeg', 'png', 'gif', 'webp', 'bmp', 'ico', 'avif'])
const ALL_IMAGE_EXTS = new Set([...SAFE_IMAGE_EXTS, 'svg', 'tiff', 'tif'])
const VIDEO_EXTS = new Set(['mp4', 'webm', 'ogg', 'mov', 'mkv', 'avi', 'm4v'])
const AUDIO_EXTS = new Set(['mp3', 'wav', 'flac', 'aac', 'm4a', 'oga', 'opus'])
const PDF_EXTS = new Set(['pdf'])
const SPREADSHEET_EXTS = new Set(['xlsx', 'xls', 'csv', 'ods', 'tsv', 'numbers'])
const ARCHIVE_EXTS = new Set(['zip', 'tar', 'gz', 'bz2', 'rar', '7z', 'xz', 'zst', 'tgz'])
const TEXT_EXTS = new Set([
    'txt',
    'md',
    'markdown',
    'json',
    'yaml',
    'yml',
    'toml',
    'xml',
    'csv',
    'tsv',
    'log',
    'ini',
    'conf',
    'env',
    'sh',
    'bash',
    'zsh',
    'go',
    'ts',
    'tsx',
    'js',
    'jsx',
    'mjs',
    'cjs',
    'py',
    'rs',
    'c',
    'h',
    'cpp',
    'java',
    'kt',
    'sql',
    'css',
    'scss',
    'dockerfile',
    'makefile',
    'gitignore',
])

export function getFileExtension(name: string): string {
    const base = name.split('/').pop() ?? name
    const lastDot = base.lastIndexOf('.')
    if (lastDot < 0) {
        return base.toLowerCase()
    }
    return base.slice(lastDot + 1).toLowerCase()
}

export function getFileCategory(name: string): FileCategory {
    const ext = getFileExtension(name)
    if (PDF_EXTS.has(ext)) return 'pdf'
    if (SPREADSHEET_EXTS.has(ext)) return 'spreadsheet'
    if (ALL_IMAGE_EXTS.has(ext)) return 'image'
    if (VIDEO_EXTS.has(ext)) return 'video'
    if (AUDIO_EXTS.has(ext)) return 'audio'
    if (ARCHIVE_EXTS.has(ext)) return 'archive'
    if (TEXT_EXTS.has(ext)) return 'text'
    return 'other'
}

export function classifyFile(
    name: string,
    mimeType?: string
): { kind: PreviewKind; ext: string } {
    const ext = getFileExtension(name)
    const mime = (mimeType ?? '').split(';')[0].trim().toLowerCase()

    // Security invariant: never classify active HTML/SVG for inline preview on GUI origin.
    if (ext === 'html' || ext === 'htm' || ext === 'svg' || ext === 'xhtml') {
        return { kind: 'none', ext }
    }
    if (mime === 'text/html' || mime === 'image/svg+xml' || mime === 'application/xhtml+xml') {
        return { kind: 'none', ext }
    }

    if (PDF_EXTS.has(ext) || mime === 'application/pdf') {
        return { kind: 'pdf', ext }
    }
    if (SAFE_IMAGE_EXTS.has(ext) || (mime.startsWith('image/') && mime !== 'image/svg+xml')) {
        return { kind: 'image', ext }
    }
    if (VIDEO_EXTS.has(ext) || mime.startsWith('video/')) {
        return { kind: 'video', ext }
    }
    if (AUDIO_EXTS.has(ext) || mime.startsWith('audio/')) {
        return { kind: 'audio', ext }
    }
    if (TEXT_EXTS.has(ext) || mime.startsWith('text/') || mime === 'application/json') {
        return { kind: 'text', ext }
    }
    return { kind: 'none', ext }
}
