import { useLayoutEffect, useRef, useState } from 'react'

const ellipsis = '…'
let measureContext: CanvasRenderingContext2D | null = null

function getMeasureContext() {
    measureContext ??= document.createElement('canvas').getContext('2d')
    return measureContext
}

// Shortens a path in the middle so it fits the cell, keeping its beginning and filename.
export function TransferLocationCell({ value }: { value: string }) {
    const ref = useRef<HTMLSpanElement>(null)
    const [label, setLabel] = useState(value)

    useLayoutEffect(() => {
        const element = ref.current
        const context = getMeasureContext()
        if (!element || !context) return

        const update = () => {
            context.font = getComputedStyle(element).font
            const width = element.clientWidth
            const measure = (text: string) => context.measureText(text).width
            if (measure(value) <= width) {
                setLabel(value)
                return
            }

            const characters = Array.from(value)
            const filename = value.slice(
                Math.max(value.lastIndexOf('/'), value.lastIndexOf('\\'), value.lastIndexOf(':')) +
                    1
            )
            const suffixBudget =
                measure(ellipsis + filename) <= width
                    ? width - measure(ellipsis)
                    : Math.max(0, width * 0.8 - measure(ellipsis))

            let low = 0
            let high = characters.length
            while (low < high) {
                const middle = Math.ceil((low + high) / 2)
                if (measure(characters.slice(-middle).join('')) <= suffixBudget) {
                    low = middle
                } else {
                    high = middle - 1
                }
            }
            const suffixLength = Math.min(low, Array.from(filename).length || low)
            const suffix = suffixLength ? characters.slice(-suffixLength).join('') : ''

            low = 0
            high = characters.length - suffixLength
            while (low < high) {
                const middle = Math.ceil((low + high) / 2)
                if (measure(characters.slice(0, middle).join('') + ellipsis + suffix) <= width) {
                    low = middle
                } else {
                    high = middle - 1
                }
            }
            setLabel(characters.slice(0, low).join('') + ellipsis + suffix)
        }

        update()
        const observer = new ResizeObserver(update)
        observer.observe(element)
        return () => observer.disconnect()
    }, [value])

    return (
        <span
            ref={ref}
            title={value}
            className="block w-full min-w-0 overflow-hidden leading-4 whitespace-nowrap"
        >
            <span aria-hidden="true">{label || '—'}</span>
            <span className="sr-only">{value || '—'}</span>
        </span>
    )
}
