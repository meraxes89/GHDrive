import { create } from 'zustand'
import { createJSONStorage, persist } from 'zustand/middleware'
import { configureApiClient } from '@api/client'
import { rcUploadTransport } from '@api/explorer'
import { queryKeys } from '@api/queryKeys'
import { uploadQueue } from '@api/uploadQueue'
import queryClient, { clearPersistedQueryCache } from '@app/query'
import { type Language, setActiveLanguage } from '@shared/lib/i18n'

type Store = {
    url: string
    user: string
    pass: string
    bannerDismissed: boolean
    language: Language | undefined
    checkRemoteUsage: boolean
    hasHydrated: boolean
}

type PersistedStore = Pick<
    Store,
    'url' | 'user' | 'pass' | 'bannerDismissed' | 'language' | 'checkRemoteUsage'
>

export const useStore = create<Store>()(
    persist(
        (): Store => ({
            url: '',
            user: '',
            pass: '',
            bannerDismissed: false,
            language: undefined,
            checkRemoteUsage: true,
            hasHydrated: false,
        }),
        {
            name: 'lite-auth-store',
            storage: createJSONStorage<PersistedStore>(() => localStorage),
            partialize: ({
                url,
                user,
                pass,
                bannerDismissed,
                language,
                checkRemoteUsage,
            }): PersistedStore => ({
                url,
                user,
                pass,
                bannerDismissed,
                language,
                checkRemoteUsage,
            }),
        }
    )
)

if (useStore.persist.hasHydrated()) {
    setActiveLanguage(useStore.getState().language)
    useStore.setState({ hasHydrated: true })
}
useStore.persist.onFinishHydration(() => {
    setActiveLanguage(useStore.getState().language)
    useStore.setState({ hasHydrated: true })
})
useStore.subscribe((state, prev) => {
    if (state.language !== prev.language) {
        setActiveLanguage(state.language)
    }
})

export function clearAuthSession() {
    useStore.setState({ user: '', pass: '' })
    clearPersistedQueryCache()
}

configureApiClient({
    getAuth: () => {
        const { url, user, pass } = useStore.getState()
        return { url, user, pass }
    },
    getLanguage: () => useStore.getState().language,
    onAuthFailure: clearAuthSession,
})

uploadQueue.setTransport(rcUploadTransport)
uploadQueue.onBatchSettled((targetFs, targetPath) => {
    void queryClient.invalidateQueries({
        queryKey: queryKeys.explorer.list(targetFs, targetPath),
    })
})
