import { lazy, Suspense } from 'react'
import { createBrowserRouter, Navigate, Outlet } from 'react-router-dom'
import { AppShell } from '@app/AppShell'
import { RouteErrorBoundary } from '@app/RouteErrorBoundary'
import { useStore } from '@app/session'
import { Spinner } from '@shared/ui/spinner'

const LoginPage = lazy(() => import('@/pages/Login').then((m) => ({ default: m.LoginPage })))
const DashboardPage = lazy(() =>
    import('@/pages/Dashboard').then((m) => ({ default: m.DashboardPage }))
)
const RemotesDetailsPage = lazy(() =>
    import('@/pages/RemotesDetails').then((m) => ({ default: m.RemotesDetailsPage }))
)
const TransfersPage = lazy(() =>
    import('@/pages/Transfers').then((m) => ({ default: m.TransfersPage }))
)
const SettingsPage = lazy(() =>
    import('@/pages/Settings').then((m) => ({ default: m.SettingsPage }))
)
const RemotesPage = lazy(() => import('@/pages/Remotes').then((m) => ({ default: m.RemotesPage })))
const RemotesNewPage = lazy(() =>
    import('@/pages/RemotesNew').then((m) => ({ default: m.RemotesNewPage }))
)
const RemotesEditPage = lazy(() =>
    import('@/pages/RemotesEdit').then((m) => ({ default: m.RemotesEditPage }))
)
const MountsPage = lazy(() => import('@/pages/Mounts').then((m) => ({ default: m.MountsPage })))
const MountsNewPage = lazy(() =>
    import('@/pages/MountsNew').then((m) => ({ default: m.MountsNewPage }))
)
const ServesPage = lazy(() => import('@/pages/Serves').then((m) => ({ default: m.ServesPage })))
const ServesNewPage = lazy(() =>
    import('@/pages/ServesNew').then((m) => ({ default: m.ServesNewPage }))
)

function FullPageSpinner() {
    return (
        <div className="flex min-h-dvh items-center justify-center bg-background">
            <Spinner className="size-6" />
        </div>
    )
}

function AuthGate() {
    const url = useStore((state) => state.url)
    const hasHydrated = useStore((state) => state.hasHydrated)

    if (!hasHydrated) {
        return <FullPageSpinner />
    }

    if (!url) {
        return <Navigate replace={true} to="/login" />
    }

    return <Outlet />
}

function LoginGate() {
    const hasHydrated = useStore((state) => state.hasHydrated)

    if (!hasHydrated) {
        return <FullPageSpinner />
    }

    return (
        <RouteErrorBoundary>
            <Suspense fallback={<FullPageSpinner />}>
                <LoginPage />
            </Suspense>
        </RouteErrorBoundary>
    )
}

export const router = createBrowserRouter([
    {
        path: '/login',
        element: <LoginGate />,
    },
    {
        element: <AuthGate />,
        children: [
            {
                path: '/',
                element: <AppShell />,
                children: [
                    { index: true, element: <DashboardPage /> },
                    { path: 'remotes', element: <RemotesPage /> },
                    { path: 'remotes/new', element: <RemotesNewPage /> },
                    { path: 'remotes/:remoteName', element: <RemotesDetailsPage /> },
                    { path: 'local', element: <RemotesDetailsPage /> },
                    { path: 'remotes/:remoteName/edit', element: <RemotesEditPage /> },
                    { path: 'mounts', element: <MountsPage /> },
                    { path: 'mounts/new', element: <MountsNewPage /> },
                    { path: 'serves', element: <ServesPage /> },
                    { path: 'serves/new', element: <ServesNewPage /> },
                    { path: 'transfers', element: <TransfersPage /> },
                    { path: 'settings', element: <SettingsPage /> },
                ],
            },
        ],
    },
])
