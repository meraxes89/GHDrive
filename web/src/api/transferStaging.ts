/**
 * Headless cross-route staging store for copy/move operations.
 * Owned in api/ so selections survive route navigation without coupling features.
 */

export interface StagedTransferSource {
    fs: string
    path: string
    name: string
    isDir: boolean
}

export interface TransferStagingSnapshot {
    sources: readonly StagedTransferSource[]
    origin: { fs: string; dir: string } | null
}

export function getStagedTransferKey(source: StagedTransferSource): string {
    return `${source.fs}\0${source.path}`
}

export function createTransferStagingStore() {
    let snapshot: TransferStagingSnapshot = {
        sources: [],
        origin: null,
    }
    const listeners = new Set<() => void>()

    function emit() {
        for (const listener of listeners) {
            listener()
        }
    }

    return {
        stage(sources: StagedTransferSource[], origin: { fs: string; dir: string }) {
            snapshot = { sources: [...sources], origin }
            emit()
        },
        setSources(sources: StagedTransferSource[]) {
            snapshot = {
                sources: [...sources],
                origin: sources.length === 0 ? null : snapshot.origin,
            }
            emit()
        },
        remove(source: StagedTransferSource) {
            const key = getStagedTransferKey(source)
            const next = snapshot.sources.filter((item) => getStagedTransferKey(item) !== key)
            if (next.length === snapshot.sources.length) return
            snapshot = {
                sources: next,
                origin: next.length === 0 ? null : snapshot.origin,
            }
            emit()
        },
        clear() {
            if (snapshot.sources.length === 0 && snapshot.origin === null) return
            snapshot = { sources: [], origin: null }
            emit()
        },
        getSnapshot(): TransferStagingSnapshot {
            return snapshot
        },
        subscribe(listener: () => void): () => void {
            listeners.add(listener)
            return () => {
                listeners.delete(listener)
            }
        },
    }
}

export const transferStaging = createTransferStagingStore()
