import type { RemoteUsage } from '@api/adapters/rc/usage'
import { useT } from '@shared/lib/i18n'
import { cn } from '@shared/lib/ui'
import {
    InputGroup,
    InputGroupAddon,
    InputGroupButton,
    InputGroupInput,
} from '@shared/ui/input-group'
import { Progress } from '@shared/ui/progress'
import { CloudIcon, SearchIcon, XIcon } from 'lucide-react'
import { useMemo, useState } from 'react'
import { NavLink } from 'react-router-dom'
import type { TransferMode, TransferSource } from '../types'
import { buildLocalPathHref, buildRemotePathHref, getDiskIcon, getDiskLabel } from '../utils'
import { TransferCard } from './TransferCard'

interface ExplorerSidebarProps {
    disks: string[]
    remotes: string[]
    activeDisk: string
    activeRemote: string
    isLocalMode: boolean
    usage: RemoteUsage | null
    transferSources: TransferSource[]
    isTransferPending: boolean
    onRemoveTransferSource: (source: TransferSource) => void
    onCancelTransfer: () => void
    onExecuteTransfer: (mode: TransferMode) => void
}

export function ExplorerSidebar({
    disks,
    remotes,
    activeDisk,
    activeRemote,
    isLocalMode,
    usage,
    transferSources,
    isTransferPending,
    onRemoveTransferSource,
    onCancelTransfer,
    onExecuteTransfer,
}: ExplorerSidebarProps) {
    const t = useT()
    const [search, setSearch] = useState('')

    const filteredDisks = useMemo(() => {
        const q = search.trim().toLowerCase()
        if (!q) return disks
        return disks.filter((d) => d.toLowerCase().includes(q))
    }, [disks, search])

    const filteredRemotes = useMemo(() => {
        const q = search.trim().toLowerCase()
        if (!q) return remotes
        return remotes.filter((name) => name.toLowerCase().includes(q))
    }, [remotes, search])

    return (
        <aside className="flex w-full shrink-0 flex-col gap-4 border-b p-4 lg:w-64 lg:border-r lg:border-b-0">
            <InputGroup>
                <InputGroupAddon align="inline-start">
                    <SearchIcon className="size-3.5 text-muted-foreground" />
                </InputGroupAddon>
                <InputGroupInput
                    placeholder="Search locations…"
                    value={search}
                    onChange={(e) => setSearch(e.target.value)}
                />
                {search && (
                    <InputGroupAddon align="inline-end">
                        <InputGroupButton
                            size="icon-xs"
                            aria-label="Clear search"
                            onClick={() => setSearch('')}
                        >
                            <XIcon className="size-3.5" />
                        </InputGroupButton>
                    </InputGroupAddon>
                )}
            </InputGroup>

            <div className="flex gap-4 overflow-x-auto lg:flex-1 lg:flex-col lg:overflow-x-visible lg:overflow-y-auto">
                {filteredRemotes.length > 0 && (
                    <div className="shrink-0 space-y-1">
                        <p className="px-2 text-xs font-medium uppercase tracking-wider text-muted-foreground">
                            {t('nav.remotes')}
                        </p>
                        <ul className="flex gap-1 lg:flex-col">
                            {filteredRemotes.map((name) => {
                                const isActive = !isLocalMode && activeRemote === name
                                return (
                                    <li key={name}>
                                        <NavLink
                                            to={buildRemotePathHref(name, '')}
                                            className={cn(
                                                'flex items-center gap-2 rounded-md px-2 py-1.5 text-sm whitespace-nowrap transition-colors hover:bg-muted',
                                                isActive && 'bg-muted font-medium text-foreground'
                                            )}
                                        >
                                            <CloudIcon className="size-4 shrink-0 text-sky-500" />
                                            <span className="truncate">{name}</span>
                                        </NavLink>
                                    </li>
                                )
                            })}
                        </ul>
                    </div>
                )}

                {filteredDisks.length > 0 && (
                    <div className="shrink-0 space-y-1">
                        <p className="px-2 text-xs font-medium uppercase tracking-wider text-muted-foreground">
                            Local
                        </p>
                        <ul className="flex gap-1 lg:flex-col">
                            {filteredDisks.map((disk) => {
                                const { icon: Icon, className } = getDiskIcon(disk)
                                const isActive = isLocalMode && activeDisk === disk
                                return (
                                    <li key={disk}>
                                        <NavLink
                                            to={buildLocalPathHref(disk, '')}
                                            className={cn(
                                                'flex items-center gap-2 rounded-md px-2 py-1.5 text-sm whitespace-nowrap transition-colors hover:bg-muted',
                                                isActive && 'bg-muted font-medium text-foreground'
                                            )}
                                        >
                                            <Icon className={cn('size-4 shrink-0', className)} />
                                            <span className="truncate">{getDiskLabel(disk)}</span>
                                        </NavLink>
                                    </li>
                                )
                            })}
                        </ul>
                    </div>
                )}
            </div>

            {transferSources.length > 0 && (
                <TransferCard
                    sources={transferSources}
                    isPending={isTransferPending}
                    onRemove={onRemoveTransferSource}
                    onCancel={onCancelTransfer}
                    onExecute={onExecuteTransfer}
                />
            )}

            {usage && (
                <div className="hidden space-y-1.5 border-t pt-3 text-xs lg:block">
                    <div className="flex items-center justify-between text-muted-foreground">
                        <span>{usage.usedLabel}</span>
                        {usage.totalLabel ? <span>{usage.totalLabel}</span> : null}
                    </div>
                    {typeof usage.barPercent === 'number' ? (
                        <Progress value={usage.barPercent} />
                    ) : null}
                </div>
            )}
        </aside>
    )
}
