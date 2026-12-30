/**
 * Single canonical TanStack Query key factory.
 * Every feature and mutation invalidation references these keys.
 */
export const queryKeys = {
    capabilities: () => ['capabilities'] as const,
    core: {
        disks: () => ['core', 'disks'] as const,
        version: () => ['core', 'version'] as const,
        updateCheck: () => ['core', 'updateCheck'] as const,
    },
    explorer: {
        all: () => ['explorer'] as const,
        list: (fs: string, path: string) => ['explorer', 'list', fs, path] as const,
        usage: (fs: string) => ['explorer', 'usage', fs] as const,
    },
    transfers: {
        all: () => ['transfers'] as const,
        stats: () => ['transfers', 'stats'] as const,
        transferred: () => ['transfers', 'transferred'] as const,
        jobs: () => ['transfers', 'jobs'] as const,
    },
    remotes: {
        all: () => ['remotes'] as const,
        list: () => ['remotes', 'list'] as const,
    },
} as const
