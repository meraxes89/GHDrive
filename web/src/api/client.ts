/**
 * Transport-level client configuration and typed error contract.
 * Pure TypeScript — zero React JSX or UI dependencies.
 *
 * app/session.ts calls configureApiClient(...) once at startup so api/ never
 * imports app/ or holds a hidden global auth singleton.
 */
export interface ApiAuth {
    url: string
    user: string
    pass: string
}

export interface ApiClientConfig {
    getAuth: () => ApiAuth
    getLanguage: () => string | undefined
    onAuthFailure: () => void
}

export class ApiError extends Error {
    readonly status?: number
    readonly isAuthFailure: boolean

    constructor(message: string, status?: number) {
        super(message)
        this.name = 'ApiError'
        this.status = status
        this.isAuthFailure = status === 401 || status === 403
    }
}

export function isAuthFailureError(error: unknown): error is ApiError & { isAuthFailure: true } {
    return error instanceof ApiError && error.isAuthFailure
}

let config: ApiClientConfig = {
    getAuth: () => ({ url: '', user: '', pass: '' }),
    getLanguage: () => undefined,
    onAuthFailure: () => {},
}

export function configureApiClient(next: Partial<ApiClientConfig>): void {
    config = { ...config, ...next }
}

export function getApiAuth(): ApiAuth {
    return config.getAuth()
}

export function getApiLanguage(): string | undefined {
    return config.getLanguage()
}

export function notifyAuthFailure(): void {
    config.onAuthFailure()
}

export function resolveApiAuth(auth: ApiAuth = getApiAuth()): ApiAuth {
    const normalizedUrl = auth.url.trim().replace(/\/+$/, '')
    const normalizedUser = auth.user.trim()

    if (!normalizedUrl) {
        throw new ApiError('Server URL is required.')
    }

    if (Boolean(normalizedUser) !== Boolean(auth.pass)) {
        throw new ApiError('User and password must both be provided.')
    }

    return { url: normalizedUrl, user: normalizedUser, pass: auth.pass }
}

export function buildAuthHeaders(auth: ApiAuth = getApiAuth()): Record<string, string> | undefined {
    if (auth.user && auth.pass) {
        return { Authorization: `Basic ${btoa(`${auth.user}:${auth.pass}`)}` }
    }
    return undefined
}
