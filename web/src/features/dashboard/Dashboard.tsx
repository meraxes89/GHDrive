import { PageContent } from '@shared/layout/PageContent'
import { PageHeader } from '@shared/layout/PageHeader'
import { PageWrapper } from '@shared/layout/PageWrapper'
import { RefreshButton } from '@shared/layout/RefreshButton'
import { formatBytes, formatDuration } from '@shared/lib/format'
import { useT } from '@shared/lib/i18n'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@shared/ui/card'
import { Spinner } from '@shared/ui/spinner'
import { ActivityIcon, CloudIcon, GlobeIcon, HardDriveIcon } from 'lucide-react'
import { MetricCard } from './components/MetricCard'
import { useDashboardModel } from './hooks/useDashboardModel'

export function DashboardPage({ checkRemoteUsage = true }: { checkRemoteUsage?: boolean }) {
    const t = useT()
    const m = useDashboardModel(checkRemoteUsage)

    const remoteAttentionItems = [...m.remoteErrors, ...m.remoteAttention]
    const totalUsed = m.remotes.reduce((acc, r) => acc + (r.usage?.used ?? 0), 0)

    return (
        <PageWrapper>
            <PageHeader
                title={t('dashboard.title')}
                description={m.version ? `Backend ${m.version}` : t('dashboard.description')}
            >
                <RefreshButton refetch={() => void m.refresh()} isFetching={m.isFetchingAny} />
            </PageHeader>

            <PageContent>
                <div className="space-y-6">
                    <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-4">
                        <MetricCard
                            title={t('dashboard.remotes')}
                            value={String(m.remotes.length)}
                            icon={CloudIcon}
                            isPending={m.remotesListQuery.isPending}
                            isError={m.remotesListQuery.isError}
                            attention={
                                remoteAttentionItems.length > 0
                                    ? {
                                          heading: t('dashboard.remotes'),
                                          items: remoteAttentionItems,
                                      }
                                    : undefined
                            }
                        />

                        <MetricCard
                            title="Transfers"
                            value={String(m.runningJobsCount)}
                            icon={ActivityIcon}
                            isPending={m.jobsQuery.isPending}
                            isError={m.jobsQuery.isError}
                            attention={
                                m.recentFailedJobs.length > 0
                                    ? {
                                          heading: 'Transfers',
                                          items: m.recentFailedJobs,
                                      }
                                    : undefined
                            }
                        />

                        {m.capabilities.supportsMounts ? (
                            <>
                                <MetricCard
                                    title={t('dashboard.mounts')}
                                    value={String(m.mounts.length)}
                                    icon={HardDriveIcon}
                                    isPending={m.mountsQuery.isPending}
                                    isError={m.mountsQuery.isError}
                                />
                                <MetricCard
                                    title={t('dashboard.serves')}
                                    value={String(m.serves.length)}
                                    icon={GlobeIcon}
                                    isPending={m.servesQuery.isPending}
                                    isError={m.servesQuery.isError}
                                    attention={
                                        m.serveAttention.length > 0
                                            ? {
                                                  heading: t('dashboard.serves'),
                                                  items: m.serveAttention,
                                              }
                                            : undefined
                                    }
                                />
                            </>
                        ) : (
                            <>
                                <MetricCard
                                    title="Vault Used"
                                    value={formatBytes(totalUsed)}
                                    icon={HardDriveIcon}
                                    isPending={m.remotesListQuery.isPending}
                                    isError={m.remotesListQuery.isError}
                                />
                                <MetricCard
                                    title="Mode"
                                    value={m.capabilities.readWrite ? 'Read/Write' : 'Read-only'}
                                    icon={GlobeIcon}
                                    isPending={false}
                                    isError={false}
                                />
                            </>
                        )}
                    </div>

                    <Card>
                        <CardHeader>
                            <CardTitle>Global Stats</CardTitle>
                            <CardDescription>
                                {m.globalStats
                                    ? `Transferred ${formatBytes(m.globalStats.bytes)} · Speed ${formatBytes(m.globalStats.speed)}/s · Uptime ${formatDuration(m.globalStats.elapsedTime ?? 0)}`
                                    : 'Live runtime statistics'}
                            </CardDescription>
                        </CardHeader>
                        <CardContent className="space-y-2 text-sm text-muted-foreground">
                            {m.globalStatsQuery.isPending ? (
                                <Spinner className="size-4" />
                            ) : m.lastError ? (
                                <p className="text-destructive">
                                    {m.lastErrorLocation ? `${m.lastErrorLocation}: ` : ''}
                                    {m.lastError}
                                </p>
                            ) : (
                                <p>{t('dashboard.ok')}</p>
                            )}
                        </CardContent>
                    </Card>
                </div>
            </PageContent>
        </PageWrapper>
    )
}
