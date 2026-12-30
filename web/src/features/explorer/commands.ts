import type { FileItem } from './types'

export type ExplorerCommandId =
    | 'open'
    | 'preview'
    | 'download'
    | 'downloadZip'
    | 'rename'
    | 'delete'
    | 'stageCopy'
    | 'stageMove'
    | 'mkdir'

export interface ExplorerCommandContext {
    items: readonly FileItem[]
    readWrite: boolean
    supportsBatch: boolean
    open(item: FileItem): void
    preview(item: FileItem): void
    download(item: FileItem): void
    requestRename(item: FileItem): void
    requestDelete(items: FileItem[]): void
    stageTransfer(items: FileItem[]): void
    requestMkdir(): void
}

export interface ExplorerCommand {
    id: ExplorerCommandId
    requiresWrite: boolean
    supportsMulti: boolean
    shortcut?: string
    isEnabled(ctx: ExplorerCommandContext): boolean
    run(ctx: ExplorerCommandContext): void | Promise<void>
}

export const explorerCommands: Record<ExplorerCommandId, ExplorerCommand> = {
    open: {
        id: 'open',
        requiresWrite: false,
        supportsMulti: false,
        shortcut: 'Enter',
        isEnabled: (ctx) => ctx.items.length === 1,
        run: (ctx) => ctx.open(ctx.items[0]),
    },
    preview: {
        id: 'preview',
        requiresWrite: false,
        supportsMulti: false,
        shortcut: 'Space',
        isEnabled: (ctx) => ctx.items.length === 1 && !ctx.items[0].IsDir,
        run: (ctx) => ctx.preview(ctx.items[0]),
    },
    download: {
        id: 'download',
        requiresWrite: false,
        supportsMulti: false,
        isEnabled: (ctx) => ctx.items.length === 1,
        run: (ctx) => ctx.download(ctx.items[0]),
    },
    downloadZip: {
        id: 'downloadZip',
        requiresWrite: false,
        supportsMulti: true,
        isEnabled: (ctx) => ctx.items.length >= 1 && ctx.supportsBatch,
        run: (ctx) => {
            if (ctx.items.length === 1) ctx.download(ctx.items[0])
        },
    },
    rename: {
        id: 'rename',
        requiresWrite: true,
        supportsMulti: false,
        shortcut: 'F2',
        isEnabled: (ctx) => ctx.readWrite && ctx.items.length === 1,
        run: (ctx) => ctx.requestRename(ctx.items[0]),
    },
    delete: {
        id: 'delete',
        requiresWrite: true,
        supportsMulti: true,
        shortcut: 'Delete',
        isEnabled: (ctx) => ctx.readWrite && ctx.items.length >= 1,
        run: (ctx) => ctx.requestDelete([...ctx.items]),
    },
    stageCopy: {
        id: 'stageCopy',
        requiresWrite: true,
        supportsMulti: true,
        isEnabled: (ctx) => ctx.readWrite && ctx.items.length >= 1,
        run: (ctx) => ctx.stageTransfer([...ctx.items]),
    },
    stageMove: {
        id: 'stageMove',
        requiresWrite: true,
        supportsMulti: true,
        isEnabled: (ctx) => ctx.readWrite && ctx.items.length >= 1,
        run: (ctx) => ctx.stageTransfer([...ctx.items]),
    },
    mkdir: {
        id: 'mkdir',
        requiresWrite: true,
        supportsMulti: false,
        isEnabled: (ctx) => ctx.readWrite,
        run: (ctx) => ctx.requestMkdir(),
    },
}

export function getEnabledExplorerCommands(ctx: ExplorerCommandContext): ExplorerCommand[] {
    return Object.values(explorerCommands).filter((cmd) => cmd.isEnabled(ctx))
}
