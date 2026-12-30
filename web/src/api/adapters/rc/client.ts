import {
    ApiError,
    buildAuthHeaders,
    getApiLanguage,
    isAuthFailureError,
    notifyAuthFailure,
    resolveApiAuth,
} from '@api/client'
import type { Language } from '@shared/lib/i18n'
import { RcloneTranslationError, translate } from 'rclone-i18n'
import createRCDClient, {
    type AsyncJobResponse,
    type RCDArgs,
    type RCDAsyncPath,
    type RCDData,
    type RCDPath,
} from 'rclone-sdk'

const TRANSLATABLE_PATHS = new Set(['/config/providers', '/options/info'])

let isRedirectingToLogin = false

function throwRcloneError(message: string, status?: number, redirectOnAuthFailure = false): never {
    const error = new ApiError(message, status)

    if (redirectOnAuthFailure && error.isAuthFailure) {
        redirectToLogin()
    }

    throw error
}

function redirectToLogin() {
    if (isRedirectingToLogin) {
        return
    }

    isRedirectingToLogin = true
    notifyAuthFailure()

    if (typeof window === 'undefined') return

    if (window.location.pathname === '/login') {
        const searchParams = new URLSearchParams(window.location.search)
        searchParams.set('reason', 'auth')
        const search = searchParams.toString()
        window.history.replaceState(
            window.history.state,
            '',
            search ? `${window.location.pathname}?${search}` : window.location.pathname
        )
        return
    }

    window.location.replace('/login?reason=auth')
}

function createClient(auth: { url: string; user: string; pass: string }) {
    return createRCDClient({
        baseUrl: auth.url,
        headers: buildAuthHeaders(auth),
    })
}

function stringifyError(error: unknown): string {
    if (typeof error === 'string') {
        return error
    }

    try {
        return JSON.stringify(error)
    } catch {
        return 'Unknown error occurred'
    }
}

function checkResult(
    result: { error?: unknown; data?: unknown; response: Response },
    redirectOnAuthFailure = false
) {
    if (result.error) {
        throwRcloneError(
            stringifyError(result.error),
            result.response.status,
            redirectOnAuthFailure
        )
    }

    const data = result.data as { error?: unknown } | undefined
    if (data?.error) {
        throwRcloneError(stringifyError(data.error), result.response.status, redirectOnAuthFailure)
    }

    if (!result.response.ok) {
        throwRcloneError(
            `${result.response.status} ${result.response.statusText}`,
            result.response.status,
            redirectOnAuthFailure
        )
    }
}

export { isAuthFailureError }

export async function validateConnection({
    url,
    user,
    pass,
}: {
    url: string
    user: string
    pass: string
}) {
    const auth = resolveApiAuth({ url, user, pass })

    try {
        const result = await createClient(auth).POST('/rc/noopauth')
        checkResult(result)
        isRedirectingToLogin = false
        return auth
    } catch (error) {
        if (error instanceof ApiError) throw error
        throw new ApiError(error instanceof Error ? error.message : 'Request failed')
    }
}

export async function rcloneUploadFile({
    fs,
    remote,
    filename,
    contents,
}: {
    fs: string
    remote: string
    filename: string
    contents: string
}) {
    const auth = resolveApiAuth()

    if (!auth.url) {
        throwRcloneError('No rclone RC connection configured.')
    }

    const url = new URL(auth.url.replace(/^\//, ''), '/operations/uploadfile')
    url.searchParams.set('fs', fs)
    url.searchParams.set('remote', remote)

    const formData = new FormData()
    formData.append('file', new Blob([contents], { type: 'text/plain' }), filename)

    try {
        const response = await fetch(url, {
            method: 'POST',
            headers: buildAuthHeaders(auth),
            body: formData,
        })

        if (!response.ok) {
            const text = await response.text()

            if (text) {
                try {
                    const data = JSON.parse(text) as { error?: unknown }
                    if (data?.error) {
                        throwRcloneError(stringifyError(data.error), response.status, true)
                    }
                } catch {}

                throwRcloneError(text, response.status, true)
            }

            throwRcloneError(`${response.status} ${response.statusText}`, response.status, true)
        }

        const contentType = response.headers.get('content-type') ?? ''
        if (contentType.includes('application/json')) {
            const text = await response.text()

            if (text) {
                try {
                    const data = JSON.parse(text) as { error?: unknown } | null
                    if (data?.error) {
                        throwRcloneError(stringifyError(data.error), response.status, true)
                    }
                } catch {}
            }
        }
    } catch (error) {
        if (error instanceof ApiError) throw error
        throw new ApiError(error instanceof Error ? error.message : 'Request failed')
    }
}

export async function rcloneAsync<Path extends RCDAsyncPath>(
    path: Path,
    ...init: RCDArgs<Path>
): Promise<AsyncJobResponse> {
    const auth = resolveApiAuth()

    if (!auth.url) {
        throwRcloneError('No rclone RC connection configured.')
    }

    try {
        const result = await createClient(auth).ASYNC(path, ...(init as [any]))
        checkResult(result, true)
        return result.data as AsyncJobResponse
    } catch (error) {
        if (error instanceof DOMException && error.name === 'AbortError') throw error
        if (error instanceof ApiError) throw error
        throw new ApiError(error instanceof Error ? error.message : 'Request failed')
    }
}

export default async function rclone<Path extends RCDPath>(
    path: Path,
    ...init: RCDArgs<Path>
): Promise<RCDData<Path>> {
    const auth = resolveApiAuth()

    if (!auth.url) {
        throwRcloneError('No rclone RC connection configured.')
    }

    try {
        const result = await createClient(auth).POST(path, ...(init as [any]))

        checkResult(result, true)

        const data = result.data as RCDData<Path>
        const language = getApiLanguage()

        if (!language || !TRANSLATABLE_PATHS.has(path as string)) return data

        try {
            return await translate(data, { lang: language as Language })
        } catch (error) {
            if (error instanceof RcloneTranslationError) return data
            throw error
        }
    } catch (error) {
        if (error instanceof DOMException && error.name === 'AbortError') throw error
        if (error instanceof ApiError) throw error
        throw new ApiError(error instanceof Error ? error.message : 'Request failed')
    }
}
