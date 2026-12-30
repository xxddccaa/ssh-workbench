import { QueryClient } from '@tanstack/react-query'
import { describe, expect, it, vi } from 'vitest'
import type { FileEntry, FileListing } from '../../shared/api/types'
import {
  FILE_LIST_STALE_MS,
  HEAVY_DIRECTORY_NAMES,
  isDirectoryCacheFresh,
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
})
