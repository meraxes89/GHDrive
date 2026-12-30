import rclone, { rcloneAsync } from '@api/adapters/rc/client'
import { buildAuthHeaders, resolveApiAuth } from '@api/client'
import type { UploadTransport } from '@api/uploadQueue'

export interface ExplorerItem {
    Path: string
    Name: string
    Size: number
    MimeType: string
    ModTime: string
    IsDir: boolean
    ID?: string
}

export async function listDirectory(
    fs: string,
    remote: string,
    signal?: AbortSignal
): Promise<ExplorerItem[]> {
    const data = await rclone('/operations/list', {
        body: { fs, remote },
        signal,
    })
    return (data?.list ?? []) as ExplorerItem[]
}

export async function makeDirectory(fs: string, remote: string): Promise<void> {
    await rclone('/operations/mkdir', { body: { fs, remote } })
}

export async function deleteFile(fs: string, remote: string): Promise<void> {
    await rclone('/operations/deletefile', { body: { fs, remote } })
}

export async function purgeDirectory(fs: string, remote: string): Promise<void> {
    await rclone('/operations/purge', { body: { fs, remote } })
}

export async function renameOrMove(
    srcFs: string,
    srcRemote: string,
    dstFs: string,
    dstRemote: string
): Promise<void> {
    await rcloneAsync('/operations/movefile', {
        body: { srcFs, srcRemote, dstFs, dstRemote },
    })
}

export async function renameOrMoveDirectory(srcFs: string, dstFs: string): Promise<void> {
    await rcloneAsync('/sync/move', {
        body: { srcFs, dstFs },
    })
}

/**
 * XHR-based upload transport reporting real browser -> server byte progress
 * to the headless UploadQueue.
 */
export const rcUploadTransport: UploadTransport = {
    upload(targetFs, targetPath, file, { onProgress, onCommitting, signal }) {
        const auth = resolveApiAuth()
        const headers = buildAuthHeaders(auth)
        const base = auth.url.replace(/\/+$/, '')
        const url = new URL('/operations/uploadfile', base)
        url.searchParams.set('fs', targetFs)
        url.searchParams.set('remote', targetPath)

        const formData = new FormData()
        formData.append('file', file, file.name)

        return new Promise<void>((resolve, reject) => {
            const xhr = new XMLHttpRequest()
            xhr.open('POST', url.toString())

            if (headers) {
                for (const [k, v] of Object.entries(headers)) {
                    xhr.setRequestHeader(k, v)
                }
            }

            const onAbort = () => xhr.abort()
            signal.addEventListener('abort', onAbort, { once: true })

            xhr.upload.onprogress = (event) => {
                if (event.lengthComputable) {
                    onProgress(event.loaded, event.total)
                }
            }
            xhr.upload.onload = () => {
                onCommitting?.()
            }

            xhr.onload = () => {
                signal.removeEventListener('abort', onAbort)
                if (xhr.status >= 200 && xhr.status < 300) {
                    resolve()
                    return
                }
                reject(new Error(xhr.responseText || `${xhr.status} ${xhr.statusText}`))
            }
            xhr.onerror = () => {
                signal.removeEventListener('abort', onAbort)
                reject(new Error('Network error during upload'))
            }
            xhr.onabort = () => {
                signal.removeEventListener('abort', onAbort)
                reject(new DOMException('Upload canceled', 'AbortError'))
            }

            xhr.send(formData)
        })
    },
}
