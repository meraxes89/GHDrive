import rclone from '@api/adapters/rc/client'
import { checkForUpdate } from '@api/adapters/rc/update'
import { DEFAULT_CAPABILITIES, probeCapabilities } from '@api/capabilities'
import { queryKeys } from '@api/queryKeys'
import { QuickSettingsDialog } from '@app/QuickSettingsDialog'
import { RouteErrorBoundary } from '@app/RouteErrorBoundary'
import { clearAuthSession, useStore } from '@app/session'
import { type TranslationKey, useT } from '@shared/lib/i18n'
import { Spinner } from '@shared/ui/spinner'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { LogOutIcon, ScreenShareIcon } from 'lucide-react'
import { type ReactNode, Suspense, useCallback, useMemo, useRef, useState } from 'react'
import { NavLink, Outlet, useLocation, useNavigate } from 'react-router-dom'
import { toast } from 'sonner'

interface NavItem {
    key: TranslationKey
    to: string
    end?: boolean
    requiresCapability?: 'supportsMounts' | 'supportsRemoteConfig'
}

const navItems: NavItem[] = [
    { key: 'nav.remotes', to: '/remotes', end: true, requiresCapability: 'supportsRemoteConfig' },
    { key: 'nav.mounts', to: '/mounts', requiresCapability: 'supportsMounts' },
    { key: 'nav.serves', to: '/serves', requiresCapability: 'supportsMounts' },
    { key: 'nav.transfers', to: '/transfers' },
    { key: 'nav.settings', to: '/settings' },
]

const MESSAGES: readonly { path: string; key: TranslationKey }[] = [
    { path: '/', key: 'app.footerDashboard' },
    { path: '/remotes', key: 'app.footerRemotes' },
    { path: '/mounts', key: 'app.footerMounts' },
    { path: '/transfers', key: 'app.footerTransfers' },
    { path: '/serves', key: 'app.footerServes' },
]

interface AppShellProps {
    transferTray?: ReactNode
}

export function AppShell({ transferTray }: AppShellProps) {
    const t = useT()
    const location = useLocation()
    const navigate = useNavigate()
    const queryClient = useQueryClient()
    const hasAuthCredentials = useStore((state) => Boolean(state.user && state.pass))

    const capabilitiesQuery = useQuery({
        queryKey: queryKeys.capabilities(),
        queryFn: probeCapabilities,
        staleTime: Number.POSITIVE_INFINITY,
        retry: false,
    })
    const capabilities = capabilitiesQuery.data ?? DEFAULT_CAPABILITIES

    const updateCheckQuery = useQuery({
        queryKey: queryKeys.core.updateCheck(),
        queryFn: checkForUpdate,
        enabled: capabilities.backend === 'rclone',
        staleTime: 1000 * 60 * 60,
        refetchInterval: 1000 * 60 * 60,
        retry: false,
    })
    useQuery({ queryKey: queryKeys.core.disks(), queryFn: () => rclone('/core/disks') })

    const latestVersion = useMemo(() => updateCheckQuery.data, [updateCheckQuery.data])

    const visibleNavItems = useMemo(
        () =>
            navItems.filter((item) => {
                if (!item.requiresCapability) return true
                return capabilities[item.requiresCapability]
            }),
        [capabilities]
    )

    const isExploreActive =
        location.pathname === '/local' ||
        (location.pathname.startsWith('/remotes/') &&
            !location.pathname.endsWith('/edit') &&
            location.pathname !== '/remotes/new')

    const footerMessageKey = useMemo(
        () => MESSAGES.find(({ path }) => location.pathname === path)?.key,
        [location.pathname]
    )

    const handleExit = useCallback(() => {
        clearAuthSession()
        navigate('/login', { replace: true })
    }, [navigate])

    const updateMutation = useMutation({
        mutationFn: async () => {
            await rclone('/core/command', {
                body: { command: 'selfupdate' },
            })
        },
        onSuccess: () => {
            toast.success(t('app.updateSuccess'))
            queryClient.setQueryData(queryKeys.core.updateCheck(), null)
            setTimeout(() => {
                queryClient.invalidateQueries({ queryKey: queryKeys.core.version() })
            }, 5000)
        },
        onError: (error) => {
            const message = error instanceof Error ? error.message : t('common.unknownError')
            toast.error(t('app.updateError', { message }))
        },
    })

    const handleRcloneUpdate = useCallback(() => {
        const shouldUpdate = window.confirm(t('app.updateConfirm'))
        if (!shouldUpdate) return
        updateMutation.mutate()
    }, [updateMutation, t])

    const longPressTimerRef = useRef<number | null>(null)
    const longPressFiredRef = useRef(false)
    const [isSettingsDialogOpen, setIsSettingsDialogOpen] = useState(false)

    const startLongPress = useCallback(() => {
        longPressFiredRef.current = false
        longPressTimerRef.current = window.setTimeout(() => {
            longPressFiredRef.current = true
            const el = document.querySelector<HTMLImageElement>('header img[src="/icon.svg"]')
            if (el) {
                el.style.transition = 'transform 0.5s cubic-bezier(0.22, 1, 0.36, 1)'
                el.style.transform = 'rotate(360deg)'
                setTimeout(() => {
                    el.style.transition = ''
                    el.style.transform = ''
                }, 500)
            }
        }, 500)
    }, [])

    const cancelLongPress = useCallback(() => {
        if (longPressTimerRef.current !== null) {
            window.clearTimeout(longPressTimerRef.current)
            longPressTimerRef.current = null
        }
    }, [])

    return (
        <div className="flex h-dvh min-h-screen flex-col overflow-hidden overscroll-none bg-background text-foreground">
            <header className="sticky top-0 z-10 border-b bg-background/95">
                <div className="mx-auto flex items-center gap-4 px-4 py-4 sm:px-6">
                    {/* biome-ignore lint/a11y/noStaticElementInteractions: logo shortcut to quick settings */}
                    <img
                        alt=""
                        className="size-6 shrink-0 select-none"
                        src="/icon.svg"
                        draggable={false}
                        onPointerDown={startLongPress}
                        onPointerUp={cancelLongPress}
                        onPointerLeave={cancelLongPress}
                        onPointerCancel={cancelLongPress}
                        onContextMenu={(e) => {
                            e.preventDefault()
                            const el = e.currentTarget
                            el.style.transition = 'transform 0.5s cubic-bezier(0.22, 1, 0.36, 1)'
                            el.style.transform = 'rotate(360deg)'
                            setTimeout(() => {
                                el.style.transition = ''
                                el.style.transform = ''
                            }, 500)
                        }}
                        onClick={() => {
                            if (longPressFiredRef.current) return
                            setIsSettingsDialogOpen(true)
                        }}
                    />
                    <nav className="flex min-w-0 items-center overflow-x-auto">
                        <NavLink
                            end
                            to="/"
                            className={({ isActive }) =>
                                isActive
                                    ? 'shrink-0 px-3 py-1.5 text-sm text-foreground'
                                    : 'shrink-0 px-3 py-1.5 text-sm text-muted-foreground transition-colors hover:bg-muted hover:text-foreground'
                            }
                        >
                            {t('nav.dashboard')}
                        </NavLink>
                        <NavLink
                            to="/local"
                            className={
                                isExploreActive
                                    ? 'shrink-0 px-3 py-1.5 text-sm text-foreground'
                                    : 'shrink-0 px-3 py-1.5 text-sm text-muted-foreground transition-colors hover:bg-muted hover:text-foreground'
                            }
                        >
                            {t('nav.explore')}
                        </NavLink>
                        {visibleNavItems.map((item) => (
                            <NavLink
                                key={item.to}
                                end={item.end}
                                to={item.to}
                                className={({ isActive }) =>
                                    isActive
                                        ? 'shrink-0 px-3 py-1.5 text-sm text-foreground'
                                        : 'shrink-0 px-3 py-1.5 text-sm text-muted-foreground transition-colors hover:bg-muted hover:text-foreground'
                                }
                            >
                                {t(item.key)}
                            </NavLink>
                        ))}
                    </nav>
                    <div className="ml-auto flex shrink-0 items-center gap-2">
                        {latestVersion && (
                            <button
                                type="button"
                                onClick={() => handleRcloneUpdate()}
                                disabled={updateMutation.isPending}
                                className="px-3 py-1.5 text-sm text-blue-800 transition-colors hover:bg-muted hover:text-blue-700 disabled:opacity-50"
                            >
                                {updateMutation.isPending
                                    ? t('app.updating')
                                    : t('app.updateAvailable')}
                            </button>
                        )}
                        {hasAuthCredentials && (
                            <button
                                type="button"
                                onClick={handleExit}
                                aria-label={t('app.logOut')}
                                className="inline-flex cursor-pointer items-center gap-1.5 px-3 py-1.5 text-sm text-muted-foreground transition-colors hover:text-red-600"
                            >
                                <LogOutIcon className="size-4" />
                            </button>
                        )}
                    </div>
                </div>
            </header>

            <main className="mx-auto flex min-h-0 w-full flex-1 flex-col overflow-y-auto overscroll-none">
                <RouteErrorBoundary>
                    <Suspense
                        fallback={
                            <div className="flex flex-1 items-center justify-center py-12">
                                <Spinner className="size-6" />
                            </div>
                        }
                    >
                        <Outlet />
                    </Suspense>
                </RouteErrorBoundary>

                {footerMessageKey ? (
                    <footer className="group mt-auto flex shrink-0 items-center justify-center gap-1.5 px-6 py-4 text-center text-sm text-muted-foreground">
                        <a
                            href="https://rcloneui.com/web"
                            target="_blank"
                            rel="noreferrer"
                            className="transition-colors group-hover:text-foreground"
                        >
                            {t(footerMessageKey)}
                        </a>
                        <ScreenShareIcon className="size-4 transition-colors duration-1000 group-hover:text-foreground" />
                    </footer>
                ) : null}
            </main>

            {transferTray}

            <QuickSettingsDialog
                open={isSettingsDialogOpen}
                onOpenChange={setIsSettingsDialogOpen}
            />
        </div>
    )
}
