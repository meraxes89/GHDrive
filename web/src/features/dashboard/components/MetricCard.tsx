import { AlertTriangleIcon, CheckCircle2Icon, type LucideIcon } from 'lucide-react'
import { Button } from '@shared/ui/button'
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from '@shared/ui/card'
import { Tooltip, TooltipContent, TooltipTrigger } from '@shared/ui/tooltip'
import { formatTime } from '@shared/lib/format'
import { useT } from '@shared/lib/i18n'
import { cn } from '@shared/lib/ui'
import type { AttentionItem } from '../utils/attention'

export function MetricCard({
    title,
    value,
    icon: Icon,
    attention,
    isPending,
    isError,
}: {
    title: string
    value: string
    icon: LucideIcon
    attention?: {
        heading: string
        items: AttentionItem[]
    }
    isPending: boolean
    isError: boolean
}) {
    const t = useT()
    const visibleItems = attention?.items.slice(0, 3) ?? []
    const remainingCount = attention ? Math.max(attention.items.length - visibleItems.length, 0) : 0

    return (
        <Card className={cn(attention && 'bg-amber-500/5 ring-amber-500/25')}>
            <CardHeader className="gap-4">
                <div className="flex items-start justify-between gap-4">
                    <div className="space-y-2">
                        <CardDescription className="text-xs tracking-[0.16em] uppercase">
                            {title}
                        </CardDescription>
                        <CardTitle className="text-4xl font-semibold tracking-tight tabular-nums">
                            {isPending || isError ? '--' : value}
                        </CardTitle>
                    </div>

                    <div className="rounded-lg bg-muted p-2 text-muted-foreground">
                        <Icon className="size-4" />
                    </div>
                </div>
            </CardHeader>

            <CardContent className="space-y-3">
                {isError ? (
                    <div className="text-sm text-muted-foreground">
                        {t('dashboard.refreshToRetry')}
                    </div>
                ) : isPending ? (
                    <div className="text-sm text-muted-foreground">{t('common.loading')}</div>
                ) : attention ? (
                    <Tooltip>
                        <TooltipTrigger
                            render={
                                <Button
                                    type="button"
                                    variant="secondary"
                                    size="xs"
                                    className="w-fit bg-amber-500/10 text-amber-700 hover:bg-amber-500/20 hover:text-amber-800 dark:text-amber-300 dark:hover:text-amber-200"
                                >
                                    <AlertTriangleIcon className="size-3.5" />
                                    {t('dashboard.needsAttention')}
                                </Button>
                            }
                        />
                        <TooltipContent side="bottom" align="start" className="max-w-sm p-3">
                            <div className="space-y-3 text-left">
                                <p className="font-medium">{attention.heading}</p>
                                <div className="space-y-2">
                                    {visibleItems.map((item) => (
                                        <div
                                            key={`${item.title}-${item.description}`}
                                            className="space-y-0.5"
                                        >
                                            <p className="font-medium text-background">
                                                {item.title}
                                            </p>
                                            {item.meta ? (
                                                <p className="text-background/70">
                                                    {formatTime(item.meta)}
                                                </p>
                                            ) : null}
                                            <p className="text-background/80">{item.description}</p>
                                        </div>
                                    ))}
                                </div>
                                {remainingCount > 0 ? (
                                    <p className="text-background/70">
                                        {t('dashboard.countMore', {
                                            count: String(remainingCount),
                                        })}
                                    </p>
                                ) : null}
                            </div>
                        </TooltipContent>
                    </Tooltip>
                ) : (
                    <div className="inline-flex items-center gap-2 text-sm text-muted-foreground">
                        <CheckCircle2Icon className="size-4 text-emerald-500" />
                        {t('dashboard.ok')}
                    </div>
                )}
            </CardContent>
        </Card>
    )
}
