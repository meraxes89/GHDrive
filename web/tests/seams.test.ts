import assert from 'node:assert/strict'
import test from 'node:test'
import {
    buildPathLabel,
    extractJobEntries,
    getNumber,
    getProgressPercent,
    getText,
    getTimestamp,
    sortJobRows,
} from '../src/api/adapters/rc/jobsNormalize.ts'
import { createTransferStagingStore } from '../src/api/transferStaging.ts'
import {
    getJobAttention,
    getJobLocationLabel,
    getRemoteAttention,
    getRemoteErrors,
    getServeAttention,
    jobMatchesLastError,
} from '../src/features/dashboard/utils/attention.ts'
import { explorerCommands, getEnabledExplorerCommands } from '../src/features/explorer/commands.ts'

test('transferStaging getSnapshot is referentially stable between mutations', () => {
    const store = createTransferStagingStore()
    const s0 = store.getSnapshot()
    const s1 = store.getSnapshot()
    assert.equal(s0, s1)

    let calls = 0
    const unsub = store.subscribe(() => {
        calls++
    })
    store.stage([{ fs: 'ghdrive:', path: 'docs/a.txt', name: 'a.txt', isDir: false }], {
        fs: 'ghdrive:',
        dir: 'docs',
    })
    const s2 = store.getSnapshot()
    const s3 = store.getSnapshot()
    assert.equal(calls, 1)
    assert.notEqual(s2, s0)
    assert.equal(s2, s3)
    assert.equal(s2.sources.length, 1)

    store.remove({ fs: 'ghdrive:', path: 'docs/a.txt', name: 'a.txt', isDir: false })
    assert.equal(store.getSnapshot().sources.length, 0)
    assert.equal(store.getSnapshot().origin, null)
    unsub()
})

test('explorerCommands enforces readOnly and multi-select truthfully', () => {
    const file = {
        Path: 'a.txt',
        Name: 'a.txt',
        Size: 10,
        ModTime: '',
        IsDir: false,
        rowKey: 'a.txt',
    }
    const file2 = {
        Path: 'b.txt',
        Name: 'b.txt',
        Size: 20,
        ModTime: '',
        IsDir: false,
        rowKey: 'b.txt',
    }
    const noop = () => {}

    const readOnlyIds = getEnabledExplorerCommands({
        items: [file],
        readWrite: false,
        supportsBatch: true,
        open: noop,
        preview: noop,
        download: noop,
        requestRename: noop,
        requestDelete: noop,
        stageTransfer: noop,
        requestMkdir: noop,
    }).map((c) => c.id)
    assert.ok(!readOnlyIds.includes('delete'))
    assert.ok(!readOnlyIds.includes('rename'))
    assert.ok(!readOnlyIds.includes('mkdir'))
    assert.ok(readOnlyIds.includes('preview'))

    const multiZipEnabled = explorerCommands.downloadZip.isEnabled({
        items: [file, file2],
        readWrite: true,
        supportsBatch: true,
        open: noop,
        preview: noop,
        download: noop,
        requestRename: noop,
        requestDelete: noop,
        stageTransfer: noop,
        requestMkdir: noop,
    })
    assert.equal(multiZipEnabled, false)
})

test('jobsNormalize handles coercions, progress math, and sorting', () => {
    assert.equal(getText('  hi  '), 'hi')
    assert.equal(getText(null), '')
    assert.equal(getNumber(42), 42)
    assert.equal(getNumber('bad'), 0)
    assert.ok(getTimestamp('2026-01-01T00:00:00Z') > 0)
    assert.equal(buildPathLabel('ghdrive:', 'docs/a.txt'), 'ghdrive:docs/a.txt')
    assert.equal(
        getProgressPercent({ bytes: 50, totalBytes: 100, isFinished: true, isFailed: false }),
        100
    )
    assert.equal(
        getProgressPercent({ bytes: 50, totalBytes: 100, isFinished: false, isFailed: false }),
        50
    )
    const entries = extractJobEntries([{ group: 'job/42' }, { group: 'gui/upload' }])
    assert.equal(entries.length, 1)
    assert.equal(entries[0].jobid, 42)
    const sorted = sortJobRows([
        { id: 1, key: '1', status: 'completed', startTime: '2026-01-01T00:00:00Z' } as any,
        { id: 2, key: '2', status: 'running', startTime: '2026-01-02T00:00:00Z' } as any,
    ])
    assert.equal(sorted[0].id, 2)
})

test('dashboard attention selectors filter accurately', () => {
    const failed = getJobAttention([
        {
            id: 1,
            key: '1',
            status: 'failed',
            name: 'sync',
            source: 'ghdrive:a',
            destination: 'ghdrive:b',
            errorText: 'timeout',
            endTime: '2026-01-01T00:00:00Z',
            startTime: '2026-01-01T00:00:00Z',
        } as any,
        {
            id: 2,
            key: '2',
            status: 'completed',
            name: 'ok',
            source: '',
            destination: '',
            errorText: '',
            endTime: '2026-01-02T00:00:00Z',
            startTime: '2026-01-02T00:00:00Z',
        } as any,
    ])
    assert.equal(failed.length, 1)
    assert.equal(jobMatchesLastError('network timeout', 'timeout'), true)
    assert.equal(getJobLocationLabel(null), '')
    assert.equal(
        getRemoteErrors([{ name: 'r', type: 's3', usage: null, reachable: false }]).length,
        1
    )
    assert.equal(
        getRemoteAttention([
            {
                name: 'r',
                type: 's3',
                usage: { barPercent: 92, percentLabel: '92%' } as any,
                reachable: true,
            },
        ]).length,
        1
    )
    assert.equal(getServeAttention([]).length, 0)
})
