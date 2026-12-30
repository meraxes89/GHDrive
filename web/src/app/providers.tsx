import { QueryClientProvider } from '@tanstack/react-query'
import type { ReactNode } from 'react'
import queryClient from '@app/query'
import { Toaster } from '@shared/ui/sonner'
import { TooltipProvider } from '@shared/ui/tooltip'

export function AppProviders({ children }: { children: ReactNode }) {
    return (
        <QueryClientProvider client={queryClient}>
            <TooltipProvider>
                {children}
                <Toaster />
            </TooltipProvider>
        </QueryClientProvider>
    )
}
