import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import { registerHooks } from 'node:module'

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..', 'src')
const ALIASES = {
    '@app/': 'app/',
    '@features/': 'features/',
    '@api/': 'api/',
    '@shared/': 'shared/',
}

function resolveCandidate(absPath) {
    for (const candidate of [
        absPath,
        `${absPath}.ts`,
        `${absPath}.tsx`,
        path.join(absPath, 'index.ts'),
        path.join(absPath, 'index.tsx'),
    ]) {
        if (fs.existsSync(candidate) && fs.statSync(candidate).isFile()) {
            return pathToFileURL(candidate).href
        }
    }
    return null
}

registerHooks({
    resolve(specifier, context, nextResolve) {
        for (const [prefix, target] of Object.entries(ALIASES)) {
            if (specifier.startsWith(prefix)) {
                const abs = path.join(ROOT, target, specifier.slice(prefix.length))
                const resolved = resolveCandidate(abs)
                if (resolved) return { url: resolved, shortCircuit: true }
            }
        }
        if (specifier.startsWith('.') && context.parentURL?.startsWith('file:')) {
            const abs = path.resolve(path.dirname(fileURLToPath(context.parentURL)), specifier)
            const resolved = resolveCandidate(abs)
            if (resolved) return { url: resolved, shortCircuit: true }
        }
        return nextResolve(specifier, context)
    },
})
