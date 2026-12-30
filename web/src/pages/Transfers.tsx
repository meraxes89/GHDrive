import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import { CircleDotIcon, PlusIcon } from 'lucide-react'
import { useNavigate } from 'react-router-dom'
import { toast } from 'sonner'
import { PageContent } from '@shared/layout/PageContent'
import { PageHeader } from '@shared/layout/PageHeader'
import { PageWrapper } from '@shared/layout/PageWrapper'
import { RefreshButton } from '@shared/layout/RefreshButton'
import { TransfersTable } from '@/components/TransfersTable'
import { Alert, AlertAction, AlertDescription, AlertTitle } from '@shared/ui/alert'
import { Button } from '@shared/ui/button'
import { Empty, EmptyDescription, EmptyHeader, EmptyMedia, EmptyTitle } from '@shared/ui/empty'
import { Spinner } from '@shared/ui/spinner'
import { useT } from '@shared/lib/i18n'
import { fetchJobsSnapshot, stopJob } from '@api/adapters/rc/jobs'
import { fetchRemotesList } from '@api/adapters/rc/usage'

export function TransfersPage() {
    const t = useT()
    const navigate = useNavigate()
    const queryClient = useQueryClient()

    const jobsQuery = useQuery({
        queryKey: ['jobs'],
        queryFn: fetchJobsSnapshot,
        refetchInterval: 1500,
    })

    const remotesListQuery = useQuery({
        queryKey: ['remotes', 'list'],
        queryFn: fetchRemotesList,
    })

    const firstRemote = remotesListQuery.data?.[0]

    const stopMutation = useMutation({
        mutationFn: stopJob,
        onSuccess: () => {
            toast.success(t('transfers.stopSuccess'))
            queryClient.invalidateQueries({ queryKey: ['jobs'] })
        },
        onError: (error) => {
            const message = error instanceof Error ? error.message : t('common.unknownError')
            toast.error(t('transfers.stopError', { message }))
        },
    })

    const jobs = jobsQuery.data ?? []

    return (
        <PageWrapper>
            <PageHeader
                title={t('transfers.title')}
                description={t('transfers.description')}
                actions={
                    <div className="flex items-center gap-2">
                        {firstRemote ? (
                            <Button
                                size="lg"
                                type="button"
                                onClick={() => navigate(`/remotes/${firstRemote.name}`)}
                            >
                                <PlusIcon />
                                {t('transfers.newTransfer')}
                            </Button>
                        ) : null}
                        <RefreshButton
                            isFetching={jobsQuery.isFetching}
                            refetch={jobsQuery.refetch}
                        />
                    </div>
                }
            />
            <PageContent>
                {jobsQuery.isPending ? (
                    <div className="flex items-center justify-center px-6 py-14">
                        <Spinner className="size-8" />
                    </div>
                ) : null}

                {jobsQuery.isError ? (
                    <Alert variant="destructive">
                        <AlertTitle>{t('transfers.loadError')}</AlertTitle>
                        <AlertDescription>
                            {jobsQuery.error instanceof Error
                                ? jobsQuery.error.message
                                : t('common.unknownError')}
                        </AlertDescription>
                        <AlertAction>
                            <Button
                                type="button"
                                variant="outline"
                                size="xs"
                                onClick={() => {
                                    jobsQuery.refetch()
                                }}
                            >
                                {t('common.retry')}
                            </Button>
                        </AlertAction>
                    </Alert>
                ) : null}

                {jobsQuery.isSuccess && jobs.length === 0 ? (
                    <Empty className="rounded-xl border">
                        <EmptyHeader>
                            <EmptyMedia variant="icon">
                                <CircleDotIcon />
                            </EmptyMedia>
                            <EmptyTitle>{t('transfers.emptyTitle')}</EmptyTitle>
                            <EmptyDescription>{t('transfers.emptyDescription')}</EmptyDescription>
                        </EmptyHeader>
                    </Empty>
                ) : null}

                {jobs.length > 0 ? (
                    <TransfersTable
                        jobs={jobs}
                        onStop={(jobid) => stopMutation.mutate(jobid)}
                        isStopping={stopMutation.isPending}
                    />
                ) : null}
            </PageContent>
        </PageWrapper>
    )
}
