import { useStore } from '@app/session'
import { LANGUAGES, type Language, useT } from '@shared/lib/i18n'
import { cn } from '@shared/lib/ui'
import { Dialog, DialogContent, DialogHeader, DialogTitle } from '@shared/ui/dialog'
import { Separator } from '@shared/ui/separator'
import { Switch } from '@shared/ui/switch'
import { useQueryClient } from '@tanstack/react-query'
import { CheckIcon, GaugeIcon, MoonIcon, SunIcon } from 'lucide-react'
import { useCallback, useState } from 'react'

interface QuickSettingsDialogProps {
    open: boolean
    onOpenChange: (open: boolean) => void
}

export function QuickSettingsDialog({ open, onOpenChange }: QuickSettingsDialogProps) {
    const t = useT()
    const queryClient = useQueryClient()
    const [isDarkMode, setIsDarkMode] = useState(() =>
        document.documentElement.classList.contains('dark')
    )
    const currentLanguage = useStore((state) => state.language)
    const checkRemoteUsage = useStore((state) => state.checkRemoteUsage)

    const toggleDarkMode = useCallback((dark: boolean) => {
        localStorage.setItem('theme', dark ? 'dark' : 'light')
        document.documentElement.classList.toggle('dark', dark)
        setIsDarkMode(dark)
    }, [])

    const selectLanguage = useCallback(
        (language: Language | undefined) => {
            useStore.setState({ language })
            queryClient.invalidateQueries()
        },
        [queryClient]
    )

    return (
        <Dialog open={open} onOpenChange={onOpenChange}>
            <DialogContent>
                <DialogHeader>
                    <DialogTitle>{t('app.settingsTitle')}</DialogTitle>
                </DialogHeader>

                <div className="-mx-2 space-y-1">
                    <h3 className="px-2 pb-1 text-xs font-medium uppercase tracking-widest text-muted-foreground">
                        {t('app.themeSection')}
                    </h3>
                    <label className="flex cursor-pointer items-center justify-between rounded-md px-3 py-2.5 transition-colors hover:bg-muted">
                        <span className="flex items-center gap-3 text-sm">
                            {isDarkMode ? (
                                <MoonIcon className="size-4 text-muted-foreground" />
                            ) : (
                                <SunIcon className="size-4 text-muted-foreground" />
                            )}
                            {t('app.darkMode')}
                        </span>
                        <Switch checked={isDarkMode} onCheckedChange={toggleDarkMode} />
                    </label>

                    <Separator className="!my-3" />

                    <h3 className="px-2 pb-1 text-xs font-medium uppercase tracking-widest text-muted-foreground">
                        {t('app.remotesSection')}
                    </h3>
                    <label className="flex cursor-pointer items-center justify-between gap-4 rounded-md px-3 py-2.5 transition-colors hover:bg-muted">
                        <span className="flex items-center gap-3 text-sm">
                            <GaugeIcon className="size-4 shrink-0 text-muted-foreground" />
                            <span className="space-y-0.5">
                                <span className="block">{t('app.checkRemoteUsage')}</span>
                                <span className="block text-xs text-muted-foreground">
                                    {t('app.checkRemoteUsageDescription')}
                                </span>
                            </span>
                        </span>
                        <Switch
                            checked={checkRemoteUsage}
                            onCheckedChange={(checked) =>
                                useStore.setState({ checkRemoteUsage: checked })
                            }
                        />
                    </label>

                    <Separator className="!my-3" />

                    <h3 className="px-2 pb-1 text-xs font-medium uppercase tracking-widest text-muted-foreground">
                        {t('app.languageSection')}
                    </h3>
                    <LanguageOption
                        emoji="🌐"
                        label={t('app.defaultLanguage')}
                        isActive={!currentLanguage}
                        onSelect={() => selectLanguage(undefined)}
                    />
                    {LANGUAGES.map((language) => (
                        <LanguageOption
                            key={language.code}
                            emoji={language.emoji}
                            label={language.label}
                            isActive={currentLanguage === language.code}
                            onSelect={() => selectLanguage(language.code)}
                        />
                    ))}
                </div>
            </DialogContent>
        </Dialog>
    )
}

function LanguageOption({
    emoji,
    label,
    isActive,
    onSelect,
}: {
    emoji: string
    label: string
    isActive: boolean
    onSelect: () => void
}) {
    return (
        <button
            type="button"
            onClick={onSelect}
            className={cn(
                'flex w-full items-center gap-3 rounded-md px-3 py-2.5 text-left text-sm transition-colors hover:bg-muted',
                isActive && 'bg-muted'
            )}
        >
            <span className="text-lg leading-none">{emoji}</span>
            <span className="flex-1">{label}</span>
            {isActive ? <CheckIcon className="size-4 text-muted-foreground" /> : null}
        </button>
    )
}
