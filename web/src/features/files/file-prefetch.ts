import { useEffect, useMemo, useRef } from 'react'
import { useQueryClient, type QueryClient } from '@tanstack/react-query'
import { api } from '../../shared/api/client'
import type { BatchListResponse, FileEntry, FileListing } from '../../shared/api/types'

export const FILE_LIST_STALE_MS = 15_000
export const PREFETCH_MAX_DIRS = 16
export const HOVER_PREFETCH_DELAY_MS = 100
const MAX_TRACKED_PREFETCH_TAGS_PER_TERMINAL = 256

/**
 * Directories that frequently contain thousands of files and are skipped during
 * automatic background second-level prefetch. Explicit hover/focus/click still
 * prefetches or opens them on demand.
 */
export const HEAVY_DIRECTORY_NAMES: ReadonlySet<string> = new Set([
  '.git',
  'node_modules',
  'dist',
  'build',
  'out',
  '.next',
  '.nuxt',
  '.svelte-kit',
  'target',
  'vendor',
  '__pycache__',
  '.venv',
  'venv',
  '.tox',
  '.mypy_cache',
  '.pytest_cache',
  '.ruff_cache',
  '.cache',
  '.gradle',
  '.idea',
  'coverage',
  'Pods',
])

let globalEpoch = 0
const terminalInvalidationVersions = new Map<string, number>()
const pathInvalidationVersions = new Map<string, number>()
const activePrefetchCounts = new Map<string, number>()
const activeTerminalCounts = new Map<string, number>()
const prefetchedPathsByTerminal = new Map<string, Set<string>>()

function pathVersionKey(terminalID: string, dirPath: string): string {
  return `${terminalID}\0${dirPath}`
}

function isSameOrSubtree(candidate: string, prefix: string): boolean {
  if (!candidate || !prefix) return false
  if (candidate === prefix) return true
  if (prefix === '/') return candidate.startsWith('/')
  const withSlash = prefix.endsWith('/') ? prefix : `${prefix}/`
  return candidate.startsWith(withSlash)
}

function retainPathTracking(terminalID: string, dirPath: string): () => void {
  const key = pathVersionKey(terminalID, dirPath)
  activePrefetchCounts.set(key, (activePrefetchCounts.get(key) ?? 0) + 1)
  activeTerminalCounts.set(terminalID, (activeTerminalCounts.get(terminalID) ?? 0) + 1)
  if (!terminalInvalidationVersions.has(terminalID)) {
    terminalInvalidationVersions.set(terminalID, ++globalEpoch)
  }
  return () => {
    const nextPath = (activePrefetchCounts.get(key) ?? 1) - 1
    if (nextPath <= 0) {
      activePrefetchCounts.delete(key)
      pathInvalidationVersions.delete(key)
    } else {
      activePrefetchCounts.set(key, nextPath)
    }
    const nextTerm = (activeTerminalCounts.get(terminalID) ?? 1) - 1
    if (nextTerm <= 0) {
      activeTerminalCounts.delete(terminalID)
      terminalInvalidationVersions.delete(terminalID)
    } else {
      activeTerminalCounts.set(terminalID, nextTerm)
    }
  }
}

/**
 * Bumps invalidation versions so any in-flight batch or hover/focus prefetch
 * that started before a mutation/upload/manual refresh/subtree deletion cannot
 * write stale data even when the target path was not yet in React Query cache.
 */
export function bumpPathInvalidationVersion(
  terminalID: string,
  dirPaths?: Iterable<string>,
  subtreePrefixes?: Iterable<string>,
): void {
  if (!terminalID) return
  if (!dirPaths && !subtreePrefixes) {
    if (activeTerminalCounts.has(terminalID)) {
      terminalInvalidationVersions.set(terminalID, ++globalEpoch)
    }
    prefetchedPathsByTerminal.delete(terminalID)
    return
  }
  const tagged = prefetchedPathsByTerminal.get(terminalID)
  if (dirPaths) {
    for (const dirPath of dirPaths) {
      if (!dirPath) continue
      const key = pathVersionKey(terminalID, dirPath)
      if (activePrefetchCounts.has(key)) {
        pathInvalidationVersions.set(key, (pathInvalidationVersions.get(key) ?? 0) + 1)
      }
      tagged?.delete(dirPath)
    }
  }
  if (subtreePrefixes) {
    const prefixes = Array.from(subtreePrefixes).filter(Boolean)
    if (prefixes.length > 0) {
      const termPrefix = `${terminalID}\0`
      for (const activeKey of Array.from(activePrefetchCounts.keys())) {
        if (!activeKey.startsWith(termPrefix)) continue
        const activePath = activeKey.slice(termPrefix.length)
        if (prefixes.some((prefix) => isSameOrSubtree(activePath, prefix))) {
          pathInvalidationVersions.set(activeKey, (pathInvalidationVersions.get(activeKey) ?? 0) + 1)
        }
      }
      if (tagged) {
        for (const cached of Array.from(tagged)) {
          if (prefixes.some((prefix) => isSameOrSubtree(cached, prefix))) {
            tagged.delete(cached)
          }
        }
      }
    }
  }
}

export function getPathInvalidationToken(terminalID: string, dirPath: string): string {
  const termVer = terminalInvalidationVersions.get(terminalID) ?? 0
  const pathVer = pathInvalidationVersions.get(pathVersionKey(terminalID, dirPath)) ?? 0
  return `${termVer}:${pathVer}`
}

export function markPrefetchedPath(terminalID: string, dirPath: string): void {
  if (!terminalID || !dirPath) return
  let set = prefetchedPathsByTerminal.get(terminalID)
  if (!set) {
    set = new Set()
    prefetchedPathsByTerminal.set(terminalID, set)
  }
  // Refresh insertion order and cap tracked entries per terminal.
  set.delete(dirPath)
  set.add(dirPath)
  while (set.size > MAX_TRACKED_PREFETCH_TAGS_PER_TERMINAL) {
    const oldest = set.values().next().value
    if (oldest === undefined) break
    set.delete(oldest)
  }
}

export function consumePrefetchedPath(terminalID: string, dirPath: string): boolean {
  const set = prefetchedPathsByTerminal.get(terminalID)
  if (!set || !set.has(dirPath)) return false
  set.delete(dirPath)
  if (set.size === 0) prefetchedPathsByTerminal.delete(terminalID)
  return true
}

/**
 * Invalidates all in-flight prefetches for a closed/replaced terminal using a
 * monotonic epoch so late responses can never match their pre-close token, and
 * drops cached prefetch tags.
 */
export function clearTerminalPrefetchTracking(terminalID: string): void {
  prefetchedPathsByTerminal.delete(terminalID)
  if (activeTerminalCounts.has(terminalID)) {
    terminalInvalidationVersions.set(terminalID, ++globalEpoch)
  } else {
    terminalInvalidationVersions.delete(terminalID)
  }
  const prefix = `${terminalID}\0`
  for (const key of Array.from(pathInvalidationVersions.keys())) {
    if (key.startsWith(prefix)) {
      if (activePrefetchCounts.has(key)) {
        pathInvalidationVersions.set(key, (pathInvalidationVersions.get(key) ?? 0) + 1)
      } else {
        pathInvalidationVersions.delete(key)
      }
    }
  }
}

export function isDirectoryCacheFresh(
  queries: QueryClient,
  terminalID: string,
  dirPath: string,
  now = Date.now(),
  staleMs = FILE_LIST_STALE_MS,
): boolean {
  const state = queries.getQueryState(['files', terminalID, dirPath])
  if (!state?.data || state.isInvalidated) return false
  return now - state.dataUpdatedAt < staleMs
}

export function selectPrefetchDirectories(
  entries: readonly FileEntry[],
  options: {
    hidden: boolean
    limit?: number
    isFresh: (path: string) => boolean
    inFlight?: ReadonlySet<string> | ReadonlyMap<string, unknown>
  },
): string[] {
  const limit = Math.max(0, options.limit ?? PREFETCH_MAX_DIRS)
  if (limit === 0) return []
  const selected: string[] = []
  for (const entry of entries) {
    if (selected.length >= limit) break
    if (!entry.accessible || !entry.path || !entry.directory || entry.symlink) continue
    if (!options.hidden && entry.name.startsWith('.')) continue
    if (HEAVY_DIRECTORY_NAMES.has(entry.name)) continue
    if (options.inFlight?.has(entry.path)) continue
    if (options.isFresh(entry.path)) continue
    selected.push(entry.path)
  }
  return selected
}

interface CacheSnapshot {
  updatedAt: number
  updateCount: number
  hadData: boolean
  wasInvalidated: boolean
  versionToken: string
}

function captureSnapshot(queries: QueryClient, terminalID: string, dirPath: string): CacheSnapshot {
  const state = queries.getQueryState(['files', terminalID, dirPath])
  return {
    updatedAt: state?.dataUpdatedAt ?? 0,
    updateCount: state?.dataUpdateCount ?? 0,
    hadData: Boolean(state?.data),
    wasInvalidated: Boolean(state?.isInvalidated),
    versionToken: getPathInvalidationToken(terminalID, dirPath),
  }
}

function commitPrefetchedListing(
  queries: QueryClient,
  terminalID: string,
  listing: FileListing,
  snapshot: CacheSnapshot | undefined,
): boolean {
  if (!listing.path) return false
  if (snapshot && getPathInvalidationToken(terminalID, listing.path) !== snapshot.versionToken) {
    return false
  }
  const current = queries.getQueryState(['files', terminalID, listing.path])
  if (current) {
    if (current.fetchStatus === 'fetching') return false
    if (current.isInvalidated && !snapshot?.wasInvalidated) return false
    if (
      snapshot &&
      (current.dataUpdatedAt > snapshot.updatedAt ||
        current.dataUpdateCount > snapshot.updateCount)
    ) {
      return false
    }
  } else if (snapshot?.hadData) {
    // Cache entry was explicitly removed (e.g. deleted subtree) while prefetch was in flight.
    return false
  }
  queries.setQueryData(['files', terminalID, listing.path], listing)
  markPrefetchedPath(terminalID, listing.path)
  return true
}

/**
 * Single-directory hover/focus intent prefetch backed by React Query's
 * deduplicated `prefetchQuery` so hover + focus + explicit expand share a
 * single in-flight request while still guarding against mid-flight invalidation,
 * subtree deletion, or terminal teardown.
 */
export async function prefetchSingleDirectory({
  queries,
  terminalID,
  dirPath,
  fetchOne = (tid, path, sig) => api.files(tid, path, sig, { canonical: true }),
}: {
  queries: QueryClient
  terminalID: string
  dirPath: string
  fetchOne?: (
    terminalID: string,
    dirPath: string,
    signal?: AbortSignal,
  ) => Promise<FileListing>
}): Promise<boolean> {
  if (!terminalID || !dirPath) return false
  if (isDirectoryCacheFresh(queries, terminalID, dirPath)) return false

  const queryKey = ['files', terminalID, dirPath] as const
  const existing = queries.getQueryState(queryKey)
  if (existing?.fetchStatus === 'fetching') return false

  let wrote = false
  let refetchedAfterInvalidation = false
  await queries.prefetchQuery({
    queryKey,
    staleTime: FILE_LIST_STALE_MS,
    queryFn: async ({ signal }) => {
      const releaseTracking = retainPathTracking(terminalID, dirPath)
      const startToken = getPathInvalidationToken(terminalID, dirPath)
      const refetchForActiveObserver = async (): Promise<FileListing> => {
        const currentQuery = queries.getQueryCache().find({ queryKey, exact: true })
        if (currentQuery && currentQuery.getObserversCount() > 0) {
          const freshToken = getPathInvalidationToken(terminalID, dirPath)
          const freshListing = await fetchOne(terminalID, dirPath, signal)
          if (signal.aborted) {
            throw new DOMException('Prefetch aborted', 'AbortError')
          }
          refetchedAfterInvalidation =
            getPathInvalidationToken(terminalID, dirPath) === freshToken
          wrote = true
          return freshListing
        }
        throw new DOMException('Prefetch invalidated', 'AbortError')
      }
      try {
        let listing: FileListing
        try {
          listing = await fetchOne(terminalID, dirPath, signal)
        } catch (error) {
          if (signal.aborted) throw error
          if (getPathInvalidationToken(terminalID, dirPath) !== startToken) {
            return await refetchForActiveObserver()
          }
          throw error
        }
        if (signal.aborted) {
          throw new DOMException('Prefetch aborted', 'AbortError')
        }
        if (getPathInvalidationToken(terminalID, dirPath) !== startToken) {
          return await refetchForActiveObserver()
        }
        wrote = true
        return listing
      } finally {
        releaseTracking()
      }
    },
  })

  if (!wrote) return false
  const query = queries.getQueryCache().find({ queryKey, exact: true })
  if (!query || query.state.isInvalidated) return false
  if (query.getObserversCount() === 0) {
    markPrefetchedPath(terminalID, dirPath)
  } else if (!refetchedAfterInvalidation) {
    // An expanded branch reused this in-flight hover/focus prefetch: keep the
    // immediate paint and run one bounded background revalidation so changes
    // between prefetch start and expand are never masked by an initial mtime baseline.
    void queries.invalidateQueries({ queryKey, exact: true })
  }
  return true
}

export async function prefetchSubdirectories({
  queries,
  terminalID,
  paths,
  signal,
  fetchBatch = api.batchListFiles,
}: {
  queries: QueryClient
  terminalID: string
  paths: string[]
  signal?: AbortSignal
  fetchBatch?: (
    terminalID: string,
    paths: string[],
    signal?: AbortSignal,
  ) => Promise<BatchListResponse>
}): Promise<number> {
  if (paths.length === 0 || signal?.aborted) return 0

  const releases = paths.map((dirPath) => retainPathTracking(terminalID, dirPath))
  const before = new Map<string, CacheSnapshot>()
  for (const dirPath of paths) {
    before.set(dirPath, captureSnapshot(queries, terminalID, dirPath))
  }

  try {
    const result = await fetchBatch(terminalID, paths, signal)
    if (signal?.aborted) return 0
    let written = 0
    for (const listing of result.listings) {
      if (commitPrefetchedListing(queries, terminalID, listing, before.get(listing.path))) {
        written++
      }
    }
    return written
  } catch {
    // Prefetch is strictly opportunistic; errors are surfaced only if the user explicitly expands the folder.
    return 0
  } finally {
    for (const release of releases) release()
  }
}

function scheduleIdle(task: () => void): () => void {
  if (typeof window !== 'undefined' && typeof window.requestIdleCallback === 'function') {
    const handle = window.requestIdleCallback(task, { timeout: 120 })
    return () => window.cancelIdleCallback(handle)
  }
  const timer = globalThis.setTimeout(task, 35)
  return () => globalThis.clearTimeout(timer)
}

/**
 * Opportunistically preloads the next level of subdirectories in a single
 * batched request over the shared multiplexed SFTP control channel so clicking
 * a visible folder expands immediately from React Query cache.
 */
export function usePrefetchSubdirectories(
  terminalID: string,
  entries: readonly FileEntry[],
  hidden: boolean,
  enabled: boolean,
) {
  const queries = useQueryClient()
  const inFlightRef = useRef<Map<string, number>>(new Map())
  const batchSeqRef = useRef(0)

  const allExpandablePaths = useMemo(() => {
    if (!enabled || !terminalID || entries.length === 0) return [] as string[]
    return selectPrefetchDirectories(entries, {
      hidden,
      limit: entries.length,
      isFresh: () => false,
    })
  }, [enabled, terminalID, entries, hidden])
  const candidateKey = allExpandablePaths.join('\0')
  const candidatePathsRef = useRef(allExpandablePaths)
  candidatePathsRef.current = allExpandablePaths

  useEffect(() => {
    if (!enabled || !terminalID || !candidateKey) return
    const candidates = candidatePathsRef.current
      .filter(
        (dirPath) =>
          !inFlightRef.current.has(dirPath) && !isDirectoryCacheFresh(queries, terminalID, dirPath),
      )
      .slice(0, PREFETCH_MAX_DIRS)
    if (candidates.length === 0) return

    const controller = new AbortController()
    const batchId = ++batchSeqRef.current
    let claimedPaths: string[] = []

    const releaseClaimed = () => {
      for (const dirPath of claimedPaths) {
        if (inFlightRef.current.get(dirPath) === batchId) {
          inFlightRef.current.delete(dirPath)
        }
      }
    }

    const cancelSchedule = scheduleIdle(() => {
      if (controller.signal.aborted) return
      const pending = candidatePathsRef.current
        .filter(
          (dirPath) =>
            !inFlightRef.current.has(dirPath) &&
            !isDirectoryCacheFresh(queries, terminalID, dirPath),
        )
        .slice(0, PREFETCH_MAX_DIRS)
      if (pending.length === 0) return
      claimedPaths = pending
      for (const dirPath of pending) inFlightRef.current.set(dirPath, batchId)
      void prefetchSubdirectories({
        queries,
        terminalID,
        paths: pending,
        signal: controller.signal,
      }).finally(releaseClaimed)
    })

    return () => {
      cancelSchedule()
      releaseClaimed()
      controller.abort()
    }
  }, [queries, terminalID, candidateKey, enabled])
}
