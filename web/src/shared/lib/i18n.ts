import en from '@shared/languages/en.json'
import es from '@shared/languages/es.json'
import fr from '@shared/languages/fr.json'
import ja from '@shared/languages/ja.json'
import zh from '@shared/languages/zh.json'
import { useCallback, useSyncExternalStore } from 'react'

export const LANGUAGES = [
    { code: 'fr', label: 'French', emoji: '\u{1F1EB}\u{1F1F7}' },
    { code: 'ja', label: 'Japanese', emoji: '\u{1F1EF}\u{1F1F5}' },
    { code: 'zh', label: 'Chinese', emoji: '\u{1F1E8}\u{1F1F3}' },
    { code: 'es', label: 'Spanish', emoji: '\u{1F1EA}\u{1F1F8}' },
] as const

export type Language = (typeof LANGUAGES)[number]['code']

export type TranslationKey = keyof typeof en

const messages: Record<Language, Partial<Record<TranslationKey, string>>> = {
    fr,
    ja,
    zh,
    es,
}

let activeLanguage: Language | undefined
const listeners = new Set<() => void>()

export function getActiveLanguage(): Language | undefined {
    return activeLanguage
}

export function setActiveLanguage(language: Language | undefined): void {
    if (activeLanguage === language) return
    activeLanguage = language
    for (const listener of listeners) {
        listener()
    }
}

function subscribeLanguage(listener: () => void): () => void {
    listeners.add(listener)
    return () => {
        listeners.delete(listener)
    }
}

function format(template: string, params?: Record<string, string | number>) {
    if (!params) return template
    return template.replace(/\{(\w+)\}/g, (_, k: string) => String(params[k] ?? `{${k}}`))
}

function resolve(key: TranslationKey, language: Language | undefined): string {
    if (language) {
        const localized = messages[language]?.[key]
        if (localized) return localized
    }
    return en[key]
}

/** Reactive hook — re-renders when active language changes. Use in components. */
export function useT() {
    const language = useSyncExternalStore(subscribeLanguage, getActiveLanguage, getActiveLanguage)
    return useCallback(
        (key: TranslationKey, params?: Record<string, string | number>) =>
            format(resolve(key, language), params),
        [language]
    )
}

/** Standalone — reads active language. Use outside components (toasts, mutations). */
export function t(key: TranslationKey, params?: Record<string, string | number>) {
    return format(resolve(key, activeLanguage), params)
}
