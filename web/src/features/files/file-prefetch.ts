import { useEffect, useRef } from 'react'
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
    inFlight?: ReadonlySet<string>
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
  try {
    const result = await fetchBatch(terminalID, paths, signal)
    if (signal?.aborted) return 0
    for (const listing of result.listings) {
      if (listing.path) {
        queries.setQueryData(['files', terminalID, listing.path], listing)
      }
    }
    return result.listings.length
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
  const inFlightRef = useRef<Set<string>>(new Set())

  useEffect(() => {
    if (!enabled || !terminalID || entries.length === 0) return
    const candidates = selectPrefetchDirectories(entries, {
      hidden,
      limit: PREFETCH_MAX_DIRS,
      inFlight: inFlightRef.current,
      isFresh: (dirPath) => isDirectoryCacheFresh(queries, terminalID, dirPath),
    })
    if (candidates.length === 0) return

    const controller = new AbortController()
    const cancelSchedule = scheduleIdle(() => {
      if (controller.signal.aborted) return
      const pending = candidates.filter(
        (dirPath) =>
          !inFlightRef.current.has(dirPath) && !isDirectoryCacheFresh(queries, terminalID, dirPath),
      )
      if (pending.length === 0) return
      for (const dirPath of pending) inFlightRef.current.add(dirPath)
      void prefetchSubdirectories({
        queries,
        terminalID,
        paths: pending,
        signal: controller.signal,
      }).finally(() => {
        for (const dirPath of pending) inFlightRef.current.delete(dirPath)
      })
    })

    return () => {
      cancelSchedule()
      controller.abort()
    }
  }, [queries, terminalID, entries, hidden, enabled])
}
