import { useCallback, useState } from 'react'

export function useLocalStorageState<T>(
    key: string,
    initialValue: T
): [T, (value: T | ((prev: T) => T)) => void] {
    const [state, setState] = useState<T>(() => {
        if (typeof window === 'undefined') return initialValue
        try {
            const raw = window.localStorage.getItem(key)
            return raw === null ? initialValue : (JSON.parse(raw) as T)
        } catch {
            return initialValue
        }
    })

    const setValue = useCallback(
        (value: T | ((prev: T) => T)) => {
            setState((prev) => {
                const next = typeof value === 'function' ? (value as (p: T) => T)(prev) : value
                try {
                    window.localStorage.setItem(key, JSON.stringify(next))
                } catch {
                    // Ignore storage quota/privacy mode failures.
                }
                return next
            })
        },
        [key]
    )

    return [state, setValue]
}
