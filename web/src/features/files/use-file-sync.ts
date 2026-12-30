import { useCallback, useEffect, useRef, useState } from 'react'
import { useQueryClient, type QueryClient } from '@tanstack/react-query'
import { api } from '../../shared/api/client'
import type { DirStat } from '../../shared/api/types'
import { parentPath } from '../../shared/lib/format'
import {
  bumpPathInvalidationVersion,
  consumePrefetchedPath,
} from './file-prefetch'

export const FILE_SYNC_HEARTBEAT_MS = 10_000
export const FILE_SYNC_FOCUS_THROTTLE_MS = 3_000
export const FILE_SYNC_COMMAND_DEBOUNCE_MS = 1_200
export const FILE_SYNC_BASELINE_DELAY_MS = 350
export const FILE_SYNC_PREFETCH_REVALIDATE_AGE_MS = 500
export const FILE_SYNC_MAX_WATCHED_DIRS = 64

function isSameOrChildPath(candidate: string, root: string): boolean {
  if (!candidate || !root) return false
  if (candidate === root) return true
  if (root === '/') return candidate.startsWith('/')
  const prefix = root.endsWith('/') ? root : `${root}/`
  return candidate.startsWith(prefix)
}

/**
 * Collects the current root directory and all expanded subdirectories inside it,
 * bounded to the backend stat-dirs limit.
 */
export function collectWatchedPaths(
  currentDir: string | undefined,
  expanded: ReadonlySet<string>,
  limit = FILE_SYNC_MAX_WATCHED_DIRS,
): string[] {
  if (!currentDir || limit <= 0) return []
  const result: string[] = [currentDir]
  const seen = new Set<string>([currentDir])
  for (const dirPath of expanded) {
    if (result.length >= limit) break
    if (!dirPath || seen.has(dirPath)) continue
    if (!isSameOrChildPath(dirPath, currentDir)) continue
    seen.add(dirPath)
    result.push(dirPath)
  }
  return result
}

/**
 * Compares freshly fetched directory mtimes against the last known snapshot and
 * returns only paths whose mtime changed (or disappeared), mutating
 * `knownModTimes` in place and pruning unwatched keys. Paths without a prior
 * baseline record their first signature without reporting a spurious change
 * unless the directory already ceased to exist on the first probe.
 */
export function diffDirectoryStats(
  watchedPaths: readonly string[],
  stats: Record<string, DirStat>,
  knownModTimes: Map<string, string>,
): { changedPaths: string[]; deletedPaths: string[] } {
  const watchedSet = new Set(watchedPaths)
  for (const existingKey of Array.from(knownModTimes.keys())) {
    if (!watchedSet.has(existingKey)) knownModTimes.delete(existingKey)
  }

  const changed = new Set<string>()
  const deleted: string[] = []

  for (const dirPath of watchedPaths) {
    const stat = stats[dirPath]
    if (!stat) continue
    const nextSignature = stat.exists ? (stat.modifiedAt ?? 'exists') : 'missing'
    const prevSignature = knownModTimes.get(dirPath)
    knownModTimes.set(dirPath, nextSignature)

    if (!stat.exists) {
      if (prevSignature !== 'missing') {
        deleted.push(dirPath)
        changed.add(dirPath)
        const parent = parentPath(dirPath)
        if (parent && parent !== dirPath && watchedSet.has(parent)) {
          changed.add(parent)
        }
      }
      continue
    }

    if (prevSignature === undefined) continue
    if (prevSignature !== nextSignature) {
      changed.add(dirPath)
    }
  }

  return { changedPaths: Array.from(changed), deletedPaths: deleted }
}

/**
 * Finds newly watched directories that have not yet been inspected in the
 * current watch cycle and are displaying a cached listing (either populated by
 * prefetch or cached earlier under its canonical key or a resolved "." alias).
 * Directories whose server omits STAT (e.g. permission denied) are tracked in
 * `inspectedPaths` so they are checked at most once per watch cycle rather than
 * re-fetched on every 10s heartbeat.
 */
export function findUnbaselinedCachedPaths(
  queries: QueryClient,
  terminalID: string,
  watchedPaths: readonly string[],
  knownModTimes: ReadonlyMap<string, string>,
  now = Date.now(),
  minAgeMs = FILE_SYNC_PREFETCH_REVALIDATE_AGE_MS,
  inspectedPaths?: ReadonlySet<string>,
): string[] {
  const unbaselined = new Set<string>()
  for (const dirPath of watchedPaths) {
    if (dirPath && !knownModTimes.has(dirPath) && !inspectedPaths?.has(dirPath)) {
      unbaselined.add(dirPath)
    }
  }
  if (unbaselined.size === 0) return []

  const toRevalidate = new Set<string>()
  const allFileQueries = queries.getQueryCache().findAll({
    predicate: (query) =>
      query.queryKey[0] === 'files' &&
      query.queryKey[1] === terminalID &&
      typeof query.queryKey[2] === 'string' &&
      query.queryKey[2] !== 'git-status',
  })

  for (const dirPath of unbaselined) {
    const matched = allFileQueries.find((query) => {
      const keyPath = query.queryKey[2] as string
      if (keyPath === dirPath) return true
      const data = query.state.data as { path?: unknown } | undefined
      return typeof data?.path === 'string' && data.path === dirPath
    })
    if (!matched?.state.data || matched.state.fetchStatus === 'fetching') continue
    const fromPrefetch = consumePrefetchedPath(terminalID, dirPath)
    if (fromPrefetch || now - matched.state.dataUpdatedAt >= minAgeMs) {
      toRevalidate.add(dirPath)
    }
  }
  return Array.from(toRevalidate)
}

/**
 * Invalidates only the specific directory listing queries that changed (plus
 * git-status), cancelling any in-flight prefetches for the affected targets and
 * deleted subtrees while preserving unrelated expanded branches.
 */
export function invalidateDirectoryPaths(
  queries: QueryClient,
  terminalID: string,
  dirPaths: Iterable<string>,
  options?: { removeSubtrees?: Iterable<string>; includeGitStatus?: boolean },
): void {
  const targetSet = new Set<string>()
  for (const dirPath of dirPaths) {
    if (dirPath) targetSet.add(dirPath)
  }
  const removePrefixes = options?.removeSubtrees
    ? Array.from(options.removeSubtrees).filter(Boolean)
    : []

  if (targetSet.size > 0 || removePrefixes.length > 0) {
    bumpPathInvalidationVersion(
      terminalID,
      targetSet.size > 0 ? targetSet : undefined,
      removePrefixes.length > 0 ? removePrefixes : undefined,
    )
  }

  const matchesTarget = (query: { queryKey: readonly unknown[]; state: { data: unknown } }) => {
    if (query.queryKey[0] !== 'files' || query.queryKey[1] !== terminalID) return false
    const keyPath = query.queryKey[2]
    if (typeof keyPath !== 'string' || keyPath === 'git-status') return false
    if (targetSet.has(keyPath)) return true
    const data = query.state.data as { path?: unknown } | undefined
    return typeof data?.path === 'string' && targetSet.has(data.path)
  }

  const matchesSubtree = (query: { queryKey: readonly unknown[]; state: { data: unknown } }) => {
    if (query.queryKey[0] !== 'files' || query.queryKey[1] !== terminalID) return false
    const cachedPath = query.queryKey[2]
    if (typeof cachedPath !== 'string' || cachedPath === 'git-status') return false
    const data = query.state.data as { path?: unknown } | undefined
    const resolved = typeof data?.path === 'string' ? data.path : cachedPath
    return removePrefixes.some(
      (prefix) => isSameOrChildPath(cachedPath, prefix) || isSameOrChildPath(resolved, prefix),
    )
  }

  if (targetSet.size > 0) {
    // Cancel in-flight inactive prefetches for these directories so stale
    // pre-mutation responses cannot resolve over freshly invalidated targets.
    void queries.cancelQueries({
      predicate: (query) => matchesTarget(query) && query.getObserversCount() === 0,
    })
    void queries.invalidateQueries({ predicate: matchesTarget })
  }

  if (removePrefixes.length > 0) {
    void queries.cancelQueries({ predicate: matchesSubtree })
    queries.removeQueries({ predicate: matchesSubtree })
  }

  if (options?.includeGitStatus !== false) {
    void queries.invalidateQueries({ queryKey: ['files', terminalID, 'git-status'] })
  }
}

export function useFileSync({
  terminalID,
  currentDir,
  expanded,
  terminalActivity = 0,
  cwd,
  enabled,
  onDeletedPaths,
}: {
  terminalID: string
  currentDir: string | undefined
  expanded: ReadonlySet<string>
  terminalActivity?: number
  cwd?: string
  enabled: boolean
  onDeletedPaths?: (paths: string[]) => void
}) {
  const queries = useQueryClient()
  const [baselineEpoch, setBaselineEpoch] = useState(0)
  const knownModTimesRef = useRef<Map<string, string>>(new Map())
  const inspectedPathsRef = useRef<Set<string>>(new Set())
  const watchGenerationRef = useRef(0)
  const inFlightRef = useRef<AbortController | null>(null)
  const pendingFollowUpRef = useRef(false)
  // Separate "debounce timer still running" from "debounce expired while hidden"
  // so returning focus early never prematurely consumes an in-progress command debounce.
  const pendingCommandDebounceRef = useRef(false)
  const commandRefreshDueWhileHiddenRef = useRef(false)
  const lastProbeAtRef = useRef(0)
  const onDeletedRef = useRef(onDeletedPaths)
  onDeletedRef.current = onDeletedPaths

  const watchedPathsRef = useRef<string[]>([])
  const watchedPaths = collectWatchedPaths(currentDir, expanded)
  watchedPathsRef.current = watchedPaths
  const watchedKey = watchedPaths.join('\0')

  const resetBaseline = useCallback(() => {
    knownModTimesRef.current.clear()
    inspectedPathsRef.current.clear()
    lastProbeAtRef.current = 0
    setBaselineEpoch((epoch) => epoch + 1)
  }, [])

  // Clear tracked state when switching terminal sessions.
  useEffect(() => {
    knownModTimesRef.current.clear()
    inspectedPathsRef.current.clear()
    lastProbeAtRef.current = 0
    pendingFollowUpRef.current = false
    pendingCommandDebounceRef.current = false
    commandRefreshDueWhileHiddenRef.current = false
    return () => {
      inFlightRef.current?.abort()
      inFlightRef.current = null
    }
  }, [terminalID])

  // Immediately prune inspection & baseline tracking for collapsed/unwatched
  // paths and advance watchGeneration so an older in-flight probe from before
  // a collapse/re-expand cannot pollute the new watch cycle.
  useEffect(() => {
    watchGenerationRef.current++
    inFlightRef.current?.abort()
    inFlightRef.current = null
    const watchedSet = new Set(watchedPathsRef.current)
    for (const existing of Array.from(inspectedPathsRef.current)) {
      if (!watchedSet.has(existing)) inspectedPathsRef.current.delete(existing)
    }
    for (const existing of Array.from(knownModTimesRef.current.keys())) {
      if (!watchedSet.has(existing)) knownModTimesRef.current.delete(existing)
    }
  }, [watchedKey])

  const runProbe = useCallback(
    async (options?: { minGapMs?: number; force?: boolean }) => {
      if (!enabled || !terminalID) return
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return
      const paths = watchedPathsRef.current
      if (paths.length === 0) return

      const now = Date.now()
      const minGap = options?.minGapMs ?? 0
      if (inFlightRef.current) {
        if (options?.force) pendingFollowUpRef.current = true
        return
      }
      if (!options?.force && minGap > 0 && now - lastProbeAtRef.current < minGap) return

      const watchedSet = new Set(paths)
      for (const existing of Array.from(inspectedPathsRef.current)) {
        if (!watchedSet.has(existing)) inspectedPathsRef.current.delete(existing)
      }

      const unbaselinedStale = findUnbaselinedCachedPaths(
        queries,
        terminalID,
        paths,
        knownModTimesRef.current,
        now,
        FILE_SYNC_PREFETCH_REVALIDATE_AGE_MS,
        inspectedPathsRef.current,
      )

      const controller = new AbortController()
      const probeGen = watchGenerationRef.current
      inFlightRef.current = controller
      lastProbeAtRef.current = now
      try {
        const response = await api.statDirs(terminalID, paths, controller.signal)
        if (controller.signal.aborted || probeGen !== watchGenerationRef.current) return
        const { changedPaths, deletedPaths } = diffDirectoryStats(
          paths,
          response.stats,
          knownModTimesRef.current,
        )
        const currentWatchedSet = new Set(watchedPathsRef.current)
        for (const dirPath of paths) {
          if (currentWatchedSet.has(dirPath)) {
            inspectedPathsRef.current.add(dirPath)
          }
        }
        if (deletedPaths.length > 0) {
          for (const deletedPath of deletedPaths) {
            inspectedPathsRef.current.delete(deletedPath)
          }
          onDeletedRef.current?.(deletedPaths)
        }
        const toInvalidate = new Set<string>(changedPaths)
        for (const stalePath of unbaselinedStale) {
          if (!deletedPaths.includes(stalePath)) toInvalidate.add(stalePath)
        }
        if (toInvalidate.size > 0) {
          invalidateDirectoryPaths(queries, terminalID, toInvalidate, {
            removeSubtrees: deletedPaths,
            includeGitStatus: changedPaths.length > 0,
          })
        }
      } catch {
        // Silent background probe: errors surface only on explicit user actions.
      } finally {
        if (inFlightRef.current === controller) {
          inFlightRef.current = null
          if (pendingFollowUpRef.current && !controller.signal.aborted) {
            pendingFollowUpRef.current = false
            void runProbe({ force: true })
          }
        }
      }
    },
    [enabled, terminalID, queries],
  )

  // Seed baseline mtimes shortly after root loads, new branches expand, or manual refresh resets baselines.
  // Already-baselined paths still compare normally so existing changes are never swallowed.
  useEffect(() => {
    if (!enabled || !currentDir) return
    const missingInspection = watchedPathsRef.current.some(
      (dirPath) => !knownModTimesRef.current.has(dirPath) && !inspectedPathsRef.current.has(dirPath),
    )
    if (!missingInspection) return
    const timer = window.setTimeout(() => {
      void runProbe({ force: true })
    }, FILE_SYNC_BASELINE_DELAY_MS)
    return () => window.clearTimeout(timer)
  }, [enabled, currentDir, watchedKey, baselineEpoch, runProbe])

  // Trigger 1: Window visibility restore & focus return (throttled).
  // Only consumes a command refresh whose debounce ALREADY expired while hidden,
  // never prematurely consuming an active debounce timer.
  useEffect(() => {
    if (!enabled || !currentDir) return
    const onVisibleOrFocus = () => {
      if (document.visibilityState !== 'visible') return
      void runProbe({ minGapMs: FILE_SYNC_FOCUS_THROTTLE_MS })
      if (commandRefreshDueWhileHiddenRef.current) {
        commandRefreshDueWhileHiddenRef.current = false
        invalidateDirectoryPaths(queries, terminalID, [currentDir], { includeGitStatus: true })
      }
    }
    document.addEventListener('visibilitychange', onVisibleOrFocus)
    window.addEventListener('focus', onVisibleOrFocus)
    return () => {
      document.removeEventListener('visibilitychange', onVisibleOrFocus)
      window.removeEventListener('focus', onVisibleOrFocus)
    }
  }, [enabled, currentDir, terminalID, queries, runProbe])

  // Trigger 2: Terminal command Enter / OSC 7 directory report (debounced).
  // Preserves pending command refresh across intervening OSC 7 cwd changes,
  // follow-mode currentDir switches, and tab backgrounding until the debounce
  // actually completes while visible.
  const lastActivityRef = useRef(terminalActivity)
  const lastCwdRef = useRef(cwd)
  useEffect(() => {
    const activityChanged = terminalActivity !== lastActivityRef.current
    const cwdChanged = cwd !== lastCwdRef.current
    lastActivityRef.current = terminalActivity
    lastCwdRef.current = cwd
    if (activityChanged) {
      pendingCommandDebounceRef.current = true
      commandRefreshDueWhileHiddenRef.current = false
    }
    const hasPendingDebounce = pendingCommandDebounceRef.current
    if (!enabled || !currentDir || (!activityChanged && !cwdChanged && !hasPendingDebounce)) return
    const timer = window.setTimeout(() => {
      void runProbe({ minGapMs: 800 })
      if (pendingCommandDebounceRef.current) {
        pendingCommandDebounceRef.current = false
        if (document.visibilityState === 'visible') {
          invalidateDirectoryPaths(queries, terminalID, [currentDir], { includeGitStatus: true })
        } else {
          commandRefreshDueWhileHiddenRef.current = true
        }
      }
    }, FILE_SYNC_COMMAND_DEBOUNCE_MS)
    return () => window.clearTimeout(timer)
  }, [enabled, currentDir, terminalID, queries, terminalActivity, cwd, runProbe])

  // Trigger 3: Low-frequency foreground mtime heartbeat (pauses in background).
  useEffect(() => {
    if (!enabled || !currentDir) return
    const interval = window.setInterval(() => {
      if (document.visibilityState === 'visible') {
        void runProbe({ minGapMs: FILE_SYNC_FOCUS_THROTTLE_MS })
      }
    }, FILE_SYNC_HEARTBEAT_MS)
    return () => window.clearInterval(interval)
  }, [enabled, currentDir, runProbe])

  return { resetBaseline }
}
