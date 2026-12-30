#!/usr/bin/env node
/**
 * Zero-dependency architecture boundary & cycle enforcer for web/src.
 *
 * Layer DAG (strictly top-down):
 *   app  ->  features/*  ->  api  ->  shared
 *
 * Rules:
 *   1. shared/   must not import from api/, features/, or app/
 *   2. api/      must not import from features/ or app/, and must not import React/UI packages
 *   3. features/<name>/ must not import from app/ or from any sibling features/<other>/
 *   4. Zero circular dependency cycles across local modules in web/src/
 */
import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const srcDir = path.resolve(__dirname, '..', 'src')

const ALIASES = [
    ['@app/', 'app/'],
    ['@features/', 'features/'],
    ['@api/', 'api/'],
    ['@shared/', 'shared/'],
    ['@/', ''],
]

const FORBIDDEN_API_PACKAGES = [
    'react',
    'react-dom',
    'react-router',
    'react-router-dom',
    'lucide-react',
    'sonner',
    '@base-ui/',
    '@tanstack/react-query',
]

const MAX_FILE_LOC = 350

// Shrink-only LOC allowlist for untouched Tier 3 / legacy files above MAX_FILE_LOC.
// Refactored Tier 1 modules (ExplorerPage, Dashboard, TransfersTable, rc/jobs) are held strictly <= 350 LOC.
const MAX_LOC_ALLOWLIST = {
    'features/settings/Settings.tsx': 703,
    'features/legacy/ServesNew.tsx': 584,
    'features/legacy/MountsNew.tsx': 574,
    'features/legacy/Remotes.tsx': 442,
    'features/dashboard/Changelog.tsx': 370,
    'features/legacy/RemotesNew.tsx': 356,
}

const EXTENSIONS = ['.ts', '.tsx', '.js', '.jsx', '/index.ts', '/index.tsx']

function collectFiles(dir) {
    const out = []
    for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
        const full = path.join(dir, entry.name)
        if (entry.isDirectory()) {
            out.push(...collectFiles(full))
        } else if (/\.(ts|tsx)$/.test(entry.name) && !entry.name.endsWith('.d.ts')) {
            out.push(full)
        }
    }
    return out
}

function stripComments(source) {
    return source.replace(/\/\*[\s\S]*?\*\//g, '').replace(/(^|[^:])\/\/.*$/gm, '$1')
}

function extractImports(source) {
    const cleaned = stripComments(source)
    const specs = []
    const patterns = [
        /(?:import|export)\s+(type\s+)?(?:[\s\S]*?\s+from\s+)?['"]([^'"]+)['"]/g,
        /import\(\s*['"]([^'"]+)['"]\s*\)/g,
    ]
    for (const re of patterns) {
        for (const match of cleaned.matchAll(re)) {
            if (match.length === 3) {
                specs.push({ spec: match[2], typeOnly: Boolean(match[1]) })
            } else {
                specs.push({ spec: match[1], typeOnly: false })
            }
        }
    }
    return specs
}

function resolveToSrcRel(fromFile, spec) {
    let candidate = null
    for (const [prefix, target] of ALIASES) {
        if (spec.startsWith(prefix)) {
            candidate = path.join(srcDir, target + spec.slice(prefix.length))
            break
        }
    }
    if (candidate === null && (spec.startsWith('./') || spec.startsWith('../'))) {
        candidate = path.resolve(path.dirname(fromFile), spec)
    }
    if (candidate === null) return null

    if (fs.existsSync(candidate) && fs.statSync(candidate).isFile()) {
        return toPosix(path.relative(srcDir, candidate))
    }
    for (const ext of EXTENSIONS) {
        const withExt = candidate + ext
        if (fs.existsSync(withExt) && fs.statSync(withExt).isFile()) {
            return toPosix(path.relative(srcDir, withExt))
        }
    }
    return toPosix(path.relative(srcDir, candidate))
}

function toPosix(p) {
    return p.split(path.sep).join('/')
}

function classify(relPath) {
    const [top, second] = relPath.split('/')
    if (top === 'app') return { layer: 'app', feature: null }
    if (top === 'api') return { layer: 'api', feature: null }
    if (top === 'shared') return { layer: 'shared', feature: null }
    if (top === 'features') return { layer: 'features', feature: second ?? null }
    return { layer: 'other', feature: null }
}

const files = collectFiles(srcDir)
const violations = []
const graph = new Map()

for (const file of files) {
    const fromRel = toPosix(path.relative(srcDir, file))
    const from = classify(fromRel)
    const source = fs.readFileSync(file, 'utf8')
    const loc =
        source.length === 0 ? 0 : source.split(/\r?\n/).length - (source.endsWith('\n') ? 1 : 0)
    if (from.layer !== 'shared' && from.layer !== 'other') {
        const limit = MAX_LOC_ALLOWLIST[fromRel] ?? MAX_FILE_LOC
        if (loc > limit) {
            violations.push(`[loc-ratchet] ${fromRel} has ${loc} LOC (limit ${limit})`)
        }
    }
    const specs = extractImports(source)
    const edges = []

    for (const { spec, typeOnly } of specs) {
        if (from.layer === 'api') {
            for (const pkg of FORBIDDEN_API_PACKAGES) {
                if (
                    spec === pkg ||
                    spec.startsWith(`${pkg}/`) ||
                    (pkg.endsWith('/') && spec.startsWith(pkg))
                ) {
                    violations.push(`[api-no-ui] ${fromRel} imports UI package "${spec}"`)
                }
            }
        }

        const toRel = resolveToSrcRel(file, spec)
        if (!toRel || toRel.startsWith('..')) continue
        if (!typeOnly) {
            edges.push(toRel)
        }

        const to = classify(toRel)

        if (
            from.layer === 'shared' &&
            (to.layer === 'api' || to.layer === 'features' || to.layer === 'app')
        ) {
            violations.push(`[shared-leaf] ${fromRel} imports ${toRel} (${to.layer})`)
        }
        if (from.layer === 'api' && (to.layer === 'features' || to.layer === 'app')) {
            violations.push(`[api-layer] ${fromRel} imports ${toRel} (${to.layer})`)
        }
        if (from.layer === 'features') {
            if (to.layer === 'app') {
                violations.push(`[feature-no-app] ${fromRel} imports ${toRel}`)
            } else if (
                to.layer === 'features' &&
                to.feature &&
                from.feature &&
                to.feature !== from.feature
            ) {
                violations.push(
                    `[no-cross-feature] ${fromRel} (${from.feature}) imports ${toRel} (${to.feature})`
                )
            }
        }
    }

    graph.set(fromRel, edges)
}

// Detect cycles via DFS
const WHITE = 0
const GRAY = 1
const BLACK = 2
const color = new Map()
const stack = []
const seenCycles = new Set()

function dfs(node) {
    color.set(node, GRAY)
    stack.push(node)

    for (const next of graph.get(node) ?? []) {
        const nextColor = color.get(next) ?? WHITE
        if (nextColor === GRAY) {
            const idx = stack.indexOf(next)
            const cycle = [...stack.slice(idx), next].join(' -> ')
            if (!seenCycles.has(cycle)) {
                seenCycles.add(cycle)
                violations.push(`[cycle] ${cycle}`)
            }
        } else if (nextColor === WHITE && graph.has(next)) {
            dfs(next)
        }
    }

    stack.pop()
    color.set(node, BLACK)
}

for (const node of graph.keys()) {
    if ((color.get(node) ?? WHITE) === WHITE) {
        dfs(node)
    }
}

if (violations.length > 0) {
    console.error(`check-arch failed with ${violations.length} violation(s):`)
    for (const v of violations) {
        console.error(`  - ${v}`)
    }
    process.exit(1)
}

console.log(`check-arch OK (${files.length} files, 0 boundary violations, 0 cycles)`)
