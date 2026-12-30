import { cn } from '@shared/lib/ui'
import { Button } from '@shared/ui/button'
import { RefreshCwIcon } from 'lucide-react'

interface RefreshButtonProps {
    isFetching: boolean
    refetch: () => void
}

export function RefreshButton({ isFetching, refetch }: RefreshButtonProps) {
    return (
        <Button size="lg" type="button" variant="outline" disabled={isFetching} onClick={refetch}>
            <RefreshCwIcon className={cn(isFetching && 'animate-spin')} />
            Refresh
        </Button>
    )
}
