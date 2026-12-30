import { useEffect, useMemo, useRef } from 'react'
import { useQueryClient, type QueryClient } from '@tanstack/react-query'
import { api } from '../../shared/api/client'
import type { BatchListResponse, FileEntry } from '../../shared/api/types'

export const FILE_LIST_STALE_MS = 15_000
export const PREFETCH_MAX_DIRS = 16
export const HOVER_PREFETCH_DELAY_MS = 100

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

const terminalInvalidationVersions = new Map<string, number>()
const pathInvalidationVersions = new Map<string, number>()
const prefetchedPathsByTerminal = new Map<string, Set<string>>()

function pathVersionKey(terminalID: string, dirPath: string): string {
  return `${terminalID}\0${dirPath}`
}

/**
 * Bumps invalidation versions so an in-flight batch prefetch that started
 * before a mutation/upload/manual refresh cannot write stale data even when the
 * target path was not yet present in React Query cache.
 */
export function bumpPathInvalidationVersion(
  terminalID: string,
  dirPaths?: Iterable<string>,
): void {
  if (!terminalID) return
  if (!dirPaths) {
    terminalInvalidationVersions.set(
      terminalID,
      (terminalInvalidationVersions.get(terminalID) ?? 0) + 1,
    )
    prefetchedPathsByTerminal.delete(terminalID)
    return
  }
  const tagged = prefetchedPathsByTerminal.get(terminalID)
  for (const dirPath of dirPaths) {
    if (!dirPath) continue
    const key = pathVersionKey(terminalID, dirPath)
    pathInvalidationVersions.set(key, (pathInvalidationVersions.get(key) ?? 0) + 1)
    tagged?.delete(dirPath)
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
  set.add(dirPath)
}

export function consumePrefetchedPath(terminalID: string, dirPath: string): boolean {
  const set = prefetchedPathsByTerminal.get(terminalID)
  if (!set || !set.has(dirPath)) return false
  set.delete(dirPath)
  if (set.size === 0) prefetchedPathsByTerminal.delete(terminalID)
  return true
}

export function clearTerminalPrefetchTracking(terminalID: string): void {
  prefetchedPathsByTerminal.delete(terminalID)
  terminalInvalidationVersions.delete(terminalID)
  const prefix = `${terminalID}\0`
  for (const key of Array.from(pathInvalidationVersions.keys())) {
    if (key.startsWith(prefix)) pathInvalidationVersions.delete(key)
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

  // Snapshot each path's cache generation and invalidation version before
  // issuing the batch so a slow batch response never overwrites a newer
  // explicit fetch, upload, mutation, or invalidation (even on first prefetch).
  const before = new Map<
    string,
    { updatedAt: number; updateCount: number; hadData: boolean; versionToken: string }
  >()
  for (const dirPath of paths) {
    const state = queries.getQueryState(['files', terminalID, dirPath])
    before.set(dirPath, {
      updatedAt: state?.dataUpdatedAt ?? 0,
      updateCount: state?.dataUpdateCount ?? 0,
      hadData: Boolean(state?.data),
      versionToken: getPathInvalidationToken(terminalID, dirPath),
    })
  }

  try {
    const result = await fetchBatch(terminalID, paths, signal)
    if (signal?.aborted) return 0
    let written = 0
    for (const listing of result.listings) {
      if (!listing.path) continue
      const snapshot = before.get(listing.path)
      if (snapshot && getPathInvalidationToken(terminalID, listing.path) !== snapshot.versionToken) {
        continue
      }
      const current = queries.getQueryState(['files', terminalID, listing.path])
      if (current) {
        if (current.fetchStatus === 'fetching') continue
        if (current.isInvalidated) continue
        if (
          snapshot &&
          (current.dataUpdatedAt > snapshot.updatedAt ||
            current.dataUpdateCount > snapshot.updateCount)
        ) {
          continue
        }
      } else if (snapshot?.hadData) {
        // Cache entry was explicitly removed (e.g. deleted subtree) while batch was in flight.
        continue
      }
      queries.setQueryData(['files', terminalID, listing.path], listing)
      markPrefetchedPath(terminalID, listing.path)
      written++
    }
    return written
  } catch {
    // Prefetch is strictly opportunistic; errors are surfaced only if the user explicitly expands the folder.
    return 0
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

  // Derive a stable list of all expandable non-heavy directory paths so
  // unrelated re-renders (e.g. gitStatus arriving) do not abort an active
  // prefetch batch, and freshness filtering happens before applying the 16-dir cap.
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
