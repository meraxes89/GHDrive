import { Button } from '@shared/ui/button'
import { Component, type ErrorInfo, type ReactNode } from 'react'

interface State {
    hasError: boolean
    isChunkError: boolean
    message: string
}

const RELOAD_FLAG = 'ghdrive_chunk_reload_attempted'

function looksLikeChunkLoadError(error: unknown): boolean {
    const message = error instanceof Error ? error.message : String(error)
    return (
        message.includes('Failed to fetch dynamically imported module') ||
        message.includes('Importing a module script failed') ||
        message.includes('Loading chunk') ||
        message.includes('ChunkLoadError')
    )
}

/**
 * Recovers gracefully when an open browser tab holds stale hashed chunk names
 * after `ghdrive selfupdate` replaces the embedded dist.zip.
 */
export class RouteErrorBoundary extends Component<{ children: ReactNode }, State> {
    state: State = { hasError: false, isChunkError: false, message: '' }

    static getDerivedStateFromError(error: unknown): State {
        return {
            hasError: true,
            isChunkError: looksLikeChunkLoadError(error),
            message: error instanceof Error ? error.message : 'Unexpected rendering error.',
        }
    }

    componentDidCatch(error: Error, _info: ErrorInfo) {
        if (looksLikeChunkLoadError(error) && typeof window !== 'undefined') {
            if (!window.sessionStorage.getItem(RELOAD_FLAG)) {
                window.sessionStorage.setItem(RELOAD_FLAG, '1')
                window.location.reload()
            }
        }
    }

    handleReload = () => {
        if (typeof window !== 'undefined') {
            window.sessionStorage.removeItem(RELOAD_FLAG)
            window.location.reload()
        }
    }

    render() {
        if (!this.state.hasError) {
            return this.props.children
        }

        return (
            <div className="flex min-h-[60dvh] flex-col items-center justify-center gap-4 px-6 text-center">
                <h2 className="text-lg font-semibold">
                    {this.state.isChunkError
                        ? 'App updated — reload required'
                        : 'Something went wrong'}
                </h2>
                <p className="max-w-md text-sm text-muted-foreground">
                    {this.state.isChunkError
                        ? 'A newer version of GHDrive is available and cached assets changed.'
                        : this.state.message}
                </p>
                <Button onClick={this.handleReload}>Reload</Button>
            </div>
        )
    }
}
