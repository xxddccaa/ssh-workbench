import { QueryClient } from '@tanstack/react-query'
import { describe, expect, it } from 'vitest'
import {
  collectWatchedPaths,
  diffDirectoryStats,
  findUnbaselinedCachedPaths,
  invalidateDirectoryPaths,
} from './use-file-sync'

describe('use-file-sync helpers', () => {
  it('collects current root plus matching expanded subdirectories within the limit', () => {
    const expanded = new Set([
      '/workspace/src',
      '/workspace/src/components',
      '/other/outside',
      '/workspace',
      '/workspace/docs',
    ])

    expect(collectWatchedPaths('/workspace', expanded, 64)).toEqual([
      '/workspace',
      '/workspace/src',
      '/workspace/src/components',
      '/workspace/docs',
    ])

    expect(collectWatchedPaths('/workspace', expanded, 2)).toEqual([
      '/workspace',
      '/workspace/src',
    ])

    expect(collectWatchedPaths('/', new Set(['/etc', '/var']), 64)).toEqual(['/', '/etc', '/var'])
    expect(collectWatchedPaths(undefined, expanded)).toEqual([])
  })

  it('detects mtime changes and deletions while skipping baseline seeds and pruning unwatched paths', () => {
    const known = new Map<string, string>([['/stale/old', '2026-12-30T09:00:00Z']])
    const watched = ['/workspace', '/workspace/src']

    // Initial probe records baselines without reporting spurious changes.
    const baseline = diffDirectoryStats(
      watched,
      {
        '/workspace': { exists: true, modifiedAt: '2026-12-30T10:00:00Z' },
        '/workspace/src': { exists: true, modifiedAt: '2026-12-30T10:00:00Z' },
      },
      known,
    )
    expect(baseline).toEqual({ changedPaths: [], deletedPaths: [] })
    expect(known.has('/stale/old')).toBe(false)
    expect(known.get('/workspace')).toBe('2026-12-30T10:00:00Z')

    // Adding a newly expanded child dir still detects mtime changes on already-baselined root.
    const withNewChild = diffDirectoryStats(
      ['/workspace', '/workspace/src', '/workspace/docs'],
      {
        '/workspace': { exists: true, modifiedAt: '2026-12-30T10:01:00Z' },
        '/workspace/src': { exists: true, modifiedAt: '2026-12-30T10:00:00Z' },
        '/workspace/docs': { exists: true, modifiedAt: '2026-12-30T10:01:00Z' },
      },
      known,
    )
    expect(withNewChild).toEqual({ changedPaths: ['/workspace'], deletedPaths: [] })
    expect(known.get('/workspace/docs')).toBe('2026-12-30T10:01:00Z')

    // Unchanged mtimes produce zero invalidations.
    const unchanged = diffDirectoryStats(
      watched,
      {
        '/workspace': { exists: true, modifiedAt: '2026-12-30T10:01:00Z' },
        '/workspace/src': { exists: true, modifiedAt: '2026-12-30T10:00:00Z' },
      },
      known,
    )
    expect(unchanged).toEqual({ changedPaths: [], deletedPaths: [] })

    // Modified child directory invalidates only that child.
    const modified = diffDirectoryStats(
      watched,
      {
        '/workspace': { exists: true, modifiedAt: '2026-12-30T10:01:00Z' },
        '/workspace/src': { exists: true, modifiedAt: '2026-12-30T10:05:00Z' },
      },
      known,
    )
    expect(modified).toEqual({ changedPaths: ['/workspace/src'], deletedPaths: [] })

    // Deleted child directory invalidates both itself and its watched parent.
    const deleted = diffDirectoryStats(
      watched,
      {
        '/workspace': { exists: true, modifiedAt: '2026-12-30T10:01:00Z' },
        '/workspace/src': { exists: false },
      },
      known,
    )
    expect(deleted.deletedPaths).toEqual(['/workspace/src'])
    expect(deleted.changedPaths).toEqual(['/workspace/src', '/workspace'])
  })

  it('flags newly watched paths served from older prefetch cache for background revalidation', () => {
    const queries = new QueryClient()
    queries.setQueryData(['files', 'term-1', '/workspace'], { path: '/workspace', entries: [] })
    queries.setQueryData(['files', 'term-1', '/workspace/src'], {
      path: '/workspace/src',
      entries: [],
    })
    const known = new Map<string, string>([['/workspace', '2026-12-30T10:00:00Z']])
    const now = Date.now() + 2_000

    expect(
      findUnbaselinedCachedPaths(queries, 'term-1', ['/workspace', '/workspace/src'], known, now),
    ).toEqual(['/workspace/src'])
  })

  it('invalidates only targeted directory queries (including resolved "." alias) and removes deleted subtrees', () => {
    const queries = new QueryClient()
    queries.setQueryData(['files', 'term-1', '.'], { path: '/workspace', entries: [] })
    queries.setQueryData(['files', 'term-1', '/workspace'], { path: '/workspace', entries: [] })
    queries.setQueryData(['files', 'term-1', '/workspace/src'], {
      path: '/workspace/src',
      entries: [],
    })
    queries.setQueryData(['files', 'term-1', '/workspace/old'], {
      path: '/workspace/old',
      entries: [],
    })
    queries.setQueryData(['files', 'term-1', '/workspace/old/nested'], {
      path: '/workspace/old/nested',
      entries: [],
    })
    queries.setQueryData(['files', 'term-1', 'git-status', '/workspace'], { isRepo: true })

    invalidateDirectoryPaths(queries, 'term-1', ['/workspace', '/workspace'], {
      removeSubtrees: ['/workspace/old'],
      includeGitStatus: true,
    })

    // Both the canonical key and the "." alias resolved to /workspace are invalidated.
    expect(queries.getQueryState(['files', 'term-1', '.'])?.isInvalidated).toBe(true)
    expect(queries.getQueryState(['files', 'term-1', '/workspace'])?.isInvalidated).toBe(true)
    expect(
      queries.getQueryState(['files', 'term-1', 'git-status', '/workspace'])?.isInvalidated,
    ).toBe(true)
    // Unrelated /workspace/src stays cached and untouched.
    expect(queries.getQueryState(['files', 'term-1', '/workspace/src'])?.isInvalidated).toBe(false)
    // Deleted subtree and its nested child are evicted.
    expect(queries.getQueryData(['files', 'term-1', '/workspace/old'])).toBeUndefined()
    expect(queries.getQueryData(['files', 'term-1', '/workspace/old/nested'])).toBeUndefined()
  })
})
