/**
 * Native GHDrive adapter seam (SSE /api/events, POST /api/batch, POST /api/zip,
 * direct Range preview URLs).
 *
 * Intentionally minimal in the refactor PR — wire endpoints land in feature PRs
 * without changing UI components.
 */
export interface GhdriveAdapterStatus {
    sseAvailable: boolean
    batchAvailable: boolean
    zipAvailable: boolean
}

export const GHDRIVE_ADAPTER_STATUS: GhdriveAdapterStatus = {
    sseAvailable: false,
    batchAvailable: false,
    zipAvailable: false,
}
