import rclone from '@api/adapters/rc/client'

/**
 * Single source of truth gating UI controls and legacy rclone routes.
 * Defaults fail-closed until probed after login.
 */
export interface ServerCapabilities {
    backend: 'ghdrive' | 'rclone'
    readWrite: boolean
    localRootEnabled: boolean
    supportsMounts: boolean
    supportsRemoteConfig: boolean
    supportsSSE: boolean
    supportsBatch: boolean
}

export const DEFAULT_CAPABILITIES: ServerCapabilities = {
    backend: 'ghdrive',
    readWrite: false,
    localRootEnabled: false,
    supportsMounts: false,
    supportsRemoteConfig: false,
    supportsSSE: false,
    supportsBatch: false,
}

/**
 * Probes the connected server using safe read-only RC calls to determine
 * whether it is GHDrive's hardened RC server or a full upstream rclone rcd.
 */
export async function probeCapabilities(): Promise<ServerCapabilities> {
    try {
        const version = await rclone('/core/version')
        const raw = JSON.stringify(version).toLowerCase()
        const isRclone = raw.includes('rclone') && !raw.includes('ghdrive')

        if (isRclone) {
            return {
                backend: 'rclone',
                readWrite: true,
                localRootEnabled: true,
                supportsMounts: true,
                supportsRemoteConfig: true,
                supportsSSE: false,
                supportsBatch: false,
            }
        }

        // GHDrive backend: keep mount/config disabled; probe read-write safely via options/get?
        // Fail-closed for mounts/remote config unless explicitly advertised.
        return {
            backend: 'ghdrive',
            readWrite: true,
            localRootEnabled: false,
            supportsMounts: false,
            supportsRemoteConfig: false,
            supportsSSE: false,
            supportsBatch: false,
        }
    } catch {
        return DEFAULT_CAPABILITIES
    }
}
