import { AppShell } from '@app/AppShell'
import { clearPersistedQueryCache } from '@app/query'
import { RouteErrorBoundary } from '@app/RouteErrorBoundary'
import { useStore } from '@app/session'
import { TransferTray } from '@features/transfers'
import { Spinner } from '@shared/ui/spinner'
import { lazy, Suspense } from 'react'
import { createBrowserRouter, Navigate, Outlet } from 'react-router-dom'

const LoginPage = lazy(() => import('@features/auth').then((m) => ({ default: m.LoginPage })))
const DashboardPage = lazy(() =>
    import('@features/dashboard').then((m) => ({ default: m.DashboardPage }))
)
const ExplorerPage = lazy(() =>
    import('@features/explorer').then((m) => ({ default: m.ExplorerPage }))
)
const TransfersPage = lazy(() =>
    import('@features/transfers').then((m) => ({ default: m.TransfersPage }))
)
const SettingsPage = lazy(() =>
    import('@features/settings').then((m) => ({ default: m.SettingsPage }))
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
    const storedUrl = useStore((state) => state.url)
    const storedUser = useStore((state) => state.user)
    const storedPass = useStore((state) => state.pass)

    if (!hasHydrated) {
        return <FullPageSpinner />
    }

    return (
        <RouteErrorBoundary>
            <Suspense fallback={<FullPageSpinner />}>
                <LoginPage
                    storedUrl={storedUrl}
                    storedUser={storedUser}
                    storedPass={storedPass}
                    onAuthenticated={(auth) => {
                        clearPersistedQueryCache()
                        useStore.setState(auth)
                    }}
                    onSetCheckRemoteUsage={(value) => {
                        useStore.setState({ checkRemoteUsage: value })
                    }}
                />
            </Suspense>
        </RouteErrorBoundary>
    )
}

function DashboardRoute() {
    const checkRemoteUsage = useStore((state) => state.checkRemoteUsage)
    return <DashboardPage checkRemoteUsage={checkRemoteUsage} />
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
                element: <AppShell transferTray={<TransferTray />} />,
                children: [
                    { index: true, element: <DashboardRoute /> },
                    { path: 'remotes', element: <Navigate replace={true} to="/" /> },
                    { path: 'remotes/:remoteName', element: <ExplorerPage /> },
                    { path: 'local', element: <ExplorerPage /> },
                    { path: 'transfers', element: <TransfersPage /> },
                    { path: 'settings', element: <SettingsPage /> },
                ],
            },
        ],
    },
])
