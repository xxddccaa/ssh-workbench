import { QueryClient, QueryObserver } from '@tanstack/react-query'
import { describe, expect, it, vi } from 'vitest'
import type { FileEntry, FileListing } from '../../shared/api/types'
import {
  bumpPathInvalidationVersion,
  clearTerminalPrefetchTracking,
  consumePrefetchedPath,
  FILE_LIST_STALE_MS,
  HEAVY_DIRECTORY_NAMES,
  isDirectoryCacheFresh,
  prefetchSingleDirectory,
  prefetchSubdirectories,
  selectPrefetchDirectories,
} from './file-prefetch'

function makeEntry(overrides: Partial<FileEntry> & { name: string }): FileEntry {
  return {
    path: `/workspace/${overrides.name}`,
    size: 0,
    directory: true,
    symlink: false,
    accessible: true,
    mode: '0755',
    modifiedAt: '2026-12-30T10:00:00Z',
    ...overrides,
  }
}

describe('file-prefetch', () => {
  it('selects expandable non-heavy directories up to limit while respecting hidden and freshness', () => {
    const entries: FileEntry[] = [
      makeEntry({ name: 'src' }),
      makeEntry({ name: 'node_modules' }),
      makeEntry({ name: '.git' }),
      makeEntry({ name: '.github' }),
      makeEntry({ name: 'link-dir', symlink: true }),
      makeEntry({ name: 'inaccessible', accessible: false }),
      makeEntry({ name: 'README.md', directory: false }),
      makeEntry({ name: 'docs' }),
      makeEntry({ name: 'already-fresh' }),
      makeEntry({ name: 'in-flight' }),
      makeEntry({ name: 'tests' }),
    ]

    expect(HEAVY_DIRECTORY_NAMES.has('node_modules')).toBe(true)
    expect(HEAVY_DIRECTORY_NAMES.has('.git')).toBe(true)

    const selected = selectPrefetchDirectories(entries, {
      hidden: false,
      limit: 2,
      isFresh: (path) => path === '/workspace/already-fresh',
      inFlight: new Set(['/workspace/in-flight']),
    })
    expect(selected).toEqual(['/workspace/src', '/workspace/docs'])

    const withHidden = selectPrefetchDirectories(entries, {
      hidden: true,
      limit: 10,
      isFresh: (path) => path === '/workspace/already-fresh',
      inFlight: new Set(['/workspace/in-flight']),
    })
    expect(withHidden).toEqual(['/workspace/src', '/workspace/.github', '/workspace/docs', '/workspace/tests'])
  })

  it('populates React Query cache via batch prefetch and ignores aborted or failed responses', async () => {
    const queries = new QueryClient()
    const listingSrc: FileListing = {
      path: '/workspace/src',
      entries: [makeEntry({ name: 'app.ts', path: '/workspace/src/app.ts', directory: false })],
    }
    const fetchBatch = vi.fn(async () => ({ listings: [listingSrc] }))

    const count = await prefetchSubdirectories({
      queries,
      terminalID: 'term-1',
      paths: ['/workspace/src', '/workspace/docs'],
      fetchBatch,
    })

    expect(count).toBe(1)
    expect(fetchBatch).toHaveBeenCalledWith('term-1', ['/workspace/src', '/workspace/docs'], undefined)
    expect(queries.getQueryData(['files', 'term-1', '/workspace/src'])).toEqual(listingSrc)
    expect(isDirectoryCacheFresh(queries, 'term-1', '/workspace/src')).toBe(true)
    expect(
      isDirectoryCacheFresh(
        queries,
        'term-1',
        '/workspace/src',
        Date.now() + FILE_LIST_STALE_MS + 1,
      ),
    ).toBe(false)

    // Aborted signal does not write stale responses to cache.
    const abort = new AbortController()
    const lateListing: FileListing = { path: '/workspace/late', entries: [] }
    const countAborted = await prefetchSubdirectories({
      queries,
      terminalID: 'term-1',
      paths: ['/workspace/late'],
      signal: abort.signal,
      fetchBatch: async () => {
        abort.abort()
        return { listings: [lateListing] }
      },
    })
    expect(countAborted).toBe(0)
    expect(queries.getQueryData(['files', 'term-1', '/workspace/late'])).toBeUndefined()

    // Network/transport failure degrades silently without throwing.
    const countErr = await prefetchSubdirectories({
      queries,
      terminalID: 'term-1',
      paths: ['/workspace/fail'],
      fetchBatch: async () => {
        throw new Error('network down')
      },
    })
    expect(countErr).toBe(0)
  })

  it('does not overwrite newer cache entries updated or invalidated while batch prefetch is in flight', async () => {
    const queries = new QueryClient()
    const oldSrc: FileListing = {
      path: '/workspace/src',
      entries: [makeEntry({ name: 'old.ts', path: '/workspace/src/old.ts', directory: false })],
    }
    const newerSrc: FileListing = {
      path: '/workspace/src',
      entries: [makeEntry({ name: 'new.ts', path: '/workspace/src/new.ts', directory: false })],
    }
    const docsListing: FileListing = {
      path: '/workspace/docs',
      entries: [makeEntry({ name: 'guide.md', path: '/workspace/docs/guide.md', directory: false })],
    }
    queries.setQueryData(['files', 'term-1', '/workspace/src'], oldSrc)

    let releaseBatch!: (resp: { listings: FileListing[] }) => void
    const batchPromise = prefetchSubdirectories({
      queries,
      terminalID: 'term-1',
      paths: ['/workspace/src', '/workspace/docs'],
      fetchBatch: () =>
        new Promise((resolve) => {
          releaseBatch = resolve
        }),
    })

    // Simulate a faster explicit hover/click fetch updating /workspace/src while batch is in flight.
    queries.setQueryData(['files', 'term-1', '/workspace/src'], newerSrc)

    releaseBatch({ listings: [oldSrc, docsListing] })
    const written = await batchPromise

    expect(written).toBe(1)
    expect(queries.getQueryData(['files', 'term-1', '/workspace/src'])).toEqual(newerSrc)
    expect(queries.getQueryData(['files', 'term-1', '/workspace/docs'])).toEqual(docsListing)
  })

  it('skips writing first-time prefetch results if path was invalidated while batch was in flight', async () => {
    const queries = new QueryClient()
    const staleFirst: FileListing = {
      path: '/workspace/new-upload-dir',
      entries: [],
    }
    let releaseBatch!: (resp: { listings: FileListing[] }) => void
    const batchPromise = prefetchSubdirectories({
      queries,
      terminalID: 'term-1',
      paths: ['/workspace/new-upload-dir'],
      fetchBatch: () =>
        new Promise((resolve) => {
          releaseBatch = resolve
        }),
    })

    // Upload completed and invalidated the path before it was ever cached.
    bumpPathInvalidationVersion('term-1', ['/workspace/new-upload-dir'])

    releaseBatch({ listings: [staleFirst] })
    const written = await batchPromise

    expect(written).toBe(0)
    expect(queries.getQueryData(['files', 'term-1', '/workspace/new-upload-dir'])).toBeUndefined()
  })

  it('tags single hover/focus prefetch and skips writing when invalidated mid-flight', async () => {
    const queries = new QueryClient()
    const buildListing: FileListing = {
      path: '/workspace/build',
      entries: [makeEntry({ name: 'out.js', path: '/workspace/build/out.js', directory: false })],
    }

    const ok = await prefetchSingleDirectory({
      queries,
      terminalID: 'term-1',
      dirPath: '/workspace/build',
      fetchOne: async () => buildListing,
    })
    expect(ok).toBe(true)
    expect(queries.getQueryData(['files', 'term-1', '/workspace/build'])).toEqual(buildListing)
    expect(consumePrefetchedPath('term-1', '/workspace/build')).toBe(true)

    // Invalidation while single prefetch is in flight discards stale response.
    let releaseOne!: (listing: FileListing) => void
    const pending = prefetchSingleDirectory({
      queries,
      terminalID: 'term-1',
      dirPath: '/workspace/dist',
      fetchOne: () =>
        new Promise((resolve) => {
          releaseOne = resolve
        }),
    })
    bumpPathInvalidationVersion('term-1', ['/workspace/dist'])
    releaseOne({ path: '/workspace/dist', entries: [] })
    expect(await pending).toBe(false)
    expect(queries.getQueryData(['files', 'term-1', '/workspace/dist'])).toBeUndefined()
  })

  it('deduplicates concurrent hover/focus prefetches, refreshes pre-invalidated entries, and blocks writes after terminal teardown or subtree delete', async () => {
    const queries = new QueryClient()
    let calls = 0
    let releaseFirst!: (listing: FileListing) => void
    const fetchOne = vi.fn(
      () =>
        new Promise<FileListing>((resolve) => {
          calls++
          releaseFirst = resolve
        }),
    )

    // 1. Concurrent hover + focus share 1 in-flight request.
    const p1 = prefetchSingleDirectory({
      queries,
      terminalID: 'term-1',
      dirPath: '/workspace/build',
      fetchOne,
    })
    const p2 = prefetchSingleDirectory({
      queries,
      terminalID: 'term-1',
      dirPath: '/workspace/build',
      fetchOne,
    })
    expect(calls).toBe(1)
    const v1: FileListing = {
      path: '/workspace/build',
      entries: [makeEntry({ name: 'v1.js', path: '/workspace/build/v1.js', directory: false })],
    }
    releaseFirst(v1)
    expect(await p1).toBe(true)
    expect(await p2).toBe(false)
    expect(queries.getQueryData(['files', 'term-1', '/workspace/build'])).toEqual(v1)

    // 2. Previously invalidated entry can be re-warmed via single or batch prefetch.
    await queries.invalidateQueries({ queryKey: ['files', 'term-1', '/workspace/build'] })
    const v2: FileListing = {
      path: '/workspace/build',
      entries: [makeEntry({ name: 'v2.js', path: '/workspace/build/v2.js', directory: false })],
    }
    expect(
      await prefetchSingleDirectory({
        queries,
        terminalID: 'term-1',
        dirPath: '/workspace/build',
        fetchOne: async () => v2,
      }),
    ).toBe(true)
    expect(queries.getQueryData(['files', 'term-1', '/workspace/build'])).toEqual(v2)
    expect(queries.getQueryState(['files', 'term-1', '/workspace/build'])?.isInvalidated).toBe(
      false,
    )

    // 3. Terminal teardown during in-flight first prefetch blocks late write & tag.
    let releaseClosed!: (listing: FileListing) => void
    const pClosed = prefetchSingleDirectory({
      queries,
      terminalID: 'term-closed',
      dirPath: '/workspace/late',
      fetchOne: () =>
        new Promise((resolve) => {
          releaseClosed = resolve
        }),
    })
    clearTerminalPrefetchTracking('term-closed')
    releaseClosed({ path: '/workspace/late', entries: [] })
    expect(await pClosed).toBe(false)
    expect(queries.getQueryData(['files', 'term-closed', '/workspace/late'])).toBeUndefined()
    expect(consumePrefetchedPath('term-closed', '/workspace/late')).toBe(false)

    // 4. Parent subtree deletion during in-flight child prefetch blocks late write.
    let releaseSubtree!: (listing: FileListing) => void
    const pSub = prefetchSingleDirectory({
      queries,
      terminalID: 'term-1',
      dirPath: '/workspace/src/build',
      fetchOne: () =>
        new Promise((resolve) => {
          releaseSubtree = resolve
        }),
    })
    bumpPathInvalidationVersion('term-1', ['/workspace'], ['/workspace/src'])
    releaseSubtree({ path: '/workspace/src/build', entries: [] })
    expect(await pSub).toBe(false)
    expect(queries.getQueryData(['files', 'term-1', '/workspace/src/build'])).toBeUndefined()
  })

  it('refetches cleanly for active observers invalidated mid-prefetch and revalidates reused in-flight prefetches', async () => {
    const queries = new QueryClient()

    // 1. Active observer attaches to an in-flight prefetch, then manual refresh invalidates it -> refetches cleanly (no AbortError in UI).
    let callCount = 0
    let releaseFirst!: (listing: FileListing) => void
    const freshListing: FileListing = {
      path: '/workspace/active',
      entries: [makeEntry({ name: 'fresh.ts', path: '/workspace/active/fresh.ts', directory: false })],
    }
    const prefetch1 = prefetchSingleDirectory({
      queries,
      terminalID: 'term-1',
      dirPath: '/workspace/active',
      fetchOne: async () => {
        callCount++
        if (callCount === 1) {
          return new Promise<FileListing>((resolve) => {
            releaseFirst = resolve
          })
        }
        return freshListing
      },
    })
    const observer1 = new QueryObserver<FileListing>(queries, {
      queryKey: ['files', 'term-1', '/workspace/active'],
      queryFn: async () => freshListing,
    })
    const unsub1 = observer1.subscribe(() => undefined)
    bumpPathInvalidationVersion('term-1', ['/workspace/active'])
    releaseFirst({ path: '/workspace/active', entries: [] })
    expect(await prefetch1).toBe(true)
    expect(observer1.getCurrentResult().isError).toBe(false)
    expect(observer1.getCurrentResult().data).toEqual(freshListing)
    expect(callCount).toBe(2)
    unsub1()

    // 2. Active observer reuses a non-invalidated in-flight prefetch -> triggers one background revalidation.
    let releaseSecond!: (listing: FileListing) => void
    const staleSnap: FileListing = {
      path: '/workspace/reused',
      entries: [makeEntry({ name: 'old.ts', path: '/workspace/reused/old.ts', directory: false })],
    }
    const updatedSnap: FileListing = {
      path: '/workspace/reused',
      entries: [makeEntry({ name: 'new.ts', path: '/workspace/reused/new.ts', directory: false })],
    }
    const revalidateFetch = vi.fn(async () => updatedSnap)
    const prefetch2 = prefetchSingleDirectory({
      queries,
      terminalID: 'term-1',
      dirPath: '/workspace/reused',
      fetchOne: () =>
        new Promise<FileListing>((resolve) => {
          releaseSecond = resolve
        }),
    })
    const observer2 = new QueryObserver<FileListing>(queries, {
      queryKey: ['files', 'term-1', '/workspace/reused'],
      queryFn: revalidateFetch,
    })
    const unsub2 = observer2.subscribe(() => undefined)
    releaseSecond(staleSnap)
    expect(await prefetch2).toBe(true)
    await Promise.resolve()
    await Promise.resolve()
    expect(revalidateFetch).toHaveBeenCalledTimes(1)
    expect(observer2.getCurrentResult().data).toEqual(updatedSnap)
    unsub2()

    // 3. Failed pre-invalidation prefetch (e.g. transient 404 before dir recreated) refetches cleanly when active observer refreshes.
    let errCalls = 0
    let rejectFirst!: (reason: Error) => void
    const recreated: FileListing = {
      path: '/workspace/recreated',
      entries: [makeEntry({ name: 'born.ts', path: '/workspace/recreated/born.ts', directory: false })],
    }
    const prefetch3 = prefetchSingleDirectory({
      queries,
      terminalID: 'term-1',
      dirPath: '/workspace/recreated',
      fetchOne: async () => {
        errCalls++
        if (errCalls === 1) {
          return new Promise<FileListing>((_resolve, reject) => {
            rejectFirst = reject
          })
        }
        return recreated
      },
    })
    const observer3 = new QueryObserver<FileListing>(queries, {
      queryKey: ['files', 'term-1', '/workspace/recreated'],
      queryFn: async () => recreated,
    })
    const unsub3 = observer3.subscribe(() => undefined)
    bumpPathInvalidationVersion('term-1', ['/workspace/recreated'])
    rejectFirst(new Error('远端文件或目录不存在'))
    expect(await prefetch3).toBe(true)
    expect(observer3.getCurrentResult().isError).toBe(false)
    expect(observer3.getCurrentResult().data).toEqual(recreated)
    expect(errCalls).toBe(2)
    unsub3()
  })
})
