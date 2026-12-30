import { useCallback, useEffect, useRef } from 'react'
import { useQueryClient, type QueryClient } from '@tanstack/react-query'
import { api } from '../../shared/api/client'
import type { DirStat } from '../../shared/api/types'
import { parentPath } from '../../shared/lib/format'

export const FILE_SYNC_HEARTBEAT_MS = 10_000
export const FILE_SYNC_FOCUS_THROTTLE_MS = 3_000
export const FILE_SYNC_COMMAND_DEBOUNCE_MS = 1_200
export const FILE_SYNC_BASELINE_DELAY_MS = 350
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
 * `knownModTimes` in place and pruning unwatched keys.
 */
export function diffDirectoryStats(
  watchedPaths: readonly string[],
  stats: Record<string, DirStat>,
  knownModTimes: Map<string, string>,
  options?: { baselineOnly?: boolean },
): { changedPaths: string[]; deletedPaths: string[] } {
  const watchedSet = new Set(watchedPaths)
  for (const existingKey of Array.from(knownModTimes.keys())) {
    if (!watchedSet.has(existingKey)) knownModTimes.delete(existingKey)
  }

  const changed = new Set<string>()
  const deleted: string[] = []
  const baselineOnly = Boolean(options?.baselineOnly)

  for (const dirPath of watchedPaths) {
    const stat = stats[dirPath]
    if (!stat) continue
    const nextSignature = stat.exists ? (stat.modifiedAt ?? 'exists') : 'missing'
    const prevSignature = knownModTimes.get(dirPath)
    knownModTimes.set(dirPath, nextSignature)

    if (baselineOnly || prevSignature === undefined) continue
    if (prevSignature !== nextSignature) {
      changed.add(dirPath)
      if (!stat.exists) {
        deleted.push(dirPath)
        const parent = parentPath(dirPath)
        if (parent && parent !== dirPath && watchedSet.has(parent)) {
          changed.add(parent)
        }
      }
    }
  }

  return { changedPaths: Array.from(changed), deletedPaths: deleted }
}

/**
 * Invalidates only the specific directory listing queries that changed (plus
 * git-status), preserving unrelated expanded branches and cached prefetches.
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

  if (targetSet.size > 0) {
    void queries.invalidateQueries({
      predicate: (query) => {
        if (query.queryKey[0] !== 'files' || query.queryKey[1] !== terminalID) return false
        const keyPath = query.queryKey[2]
        if (typeof keyPath !== 'string' || keyPath === 'git-status') return false
        if (targetSet.has(keyPath)) return true
        const data = query.state.data as { path?: unknown } | undefined
        return typeof data?.path === 'string' && targetSet.has(data.path)
      },
    })
  }

  if (options?.removeSubtrees) {
    const prefixes = Array.from(options.removeSubtrees).filter(Boolean)
    if (prefixes.length > 0) {
      queries.removeQueries({
        predicate: (query) => {
          if (query.queryKey[0] !== 'files' || query.queryKey[1] !== terminalID) return false
          const cachedPath = query.queryKey[2]
          if (typeof cachedPath !== 'string' || cachedPath === 'git-status') return false
          const data = query.state.data as { path?: unknown } | undefined
          const resolved = typeof data?.path === 'string' ? data.path : cachedPath
          return prefixes.some(
            (prefix) => isSameOrChildPath(cachedPath, prefix) || isSameOrChildPath(resolved, prefix),
          )
        },
      })
    }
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
  const knownModTimesRef = useRef<Map<string, string>>(new Map())
  const inFlightRef = useRef<AbortController | null>(null)
  const lastProbeAtRef = useRef(0)
  const onDeletedRef = useRef(onDeletedPaths)
  onDeletedRef.current = onDeletedPaths

  const watchedPathsRef = useRef<string[]>([])
  const watchedPaths = collectWatchedPaths(currentDir, expanded)
  watchedPathsRef.current = watchedPaths
  const watchedKey = watchedPaths.join('\0')

  const resetBaseline = useCallback(() => {
    knownModTimesRef.current.clear()
    lastProbeAtRef.current = 0
  }, [])

  // Clear tracked mtimes when switching terminal sessions.
  useEffect(() => {
    knownModTimesRef.current.clear()
    lastProbeAtRef.current = 0
    return () => {
      inFlightRef.current?.abort()
      inFlightRef.current = null
    }
  }, [terminalID])

  const runProbe = useCallback(
    async (options?: { baselineOnly?: boolean; minGapMs?: number; force?: boolean }) => {
      if (!enabled || !terminalID) return
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return
      const paths = watchedPathsRef.current
      if (paths.length === 0) return

      const now = Date.now()
      const minGap = options?.minGapMs ?? 0
      if (!options?.force && minGap > 0 && now - lastProbeAtRef.current < minGap) return
      if (inFlightRef.current) return

      const controller = new AbortController()
      inFlightRef.current = controller
      lastProbeAtRef.current = now
      try {
        const response = await api.statDirs(terminalID, paths, controller.signal)
        if (controller.signal.aborted) return
        const { changedPaths, deletedPaths } = diffDirectoryStats(
          paths,
          response.stats,
          knownModTimesRef.current,
          { baselineOnly: options?.baselineOnly },
        )
        if (deletedPaths.length > 0) {
          onDeletedRef.current?.(deletedPaths)
        }
        if (changedPaths.length > 0) {
          invalidateDirectoryPaths(queries, terminalID, changedPaths, {
            removeSubtrees: deletedPaths,
            includeGitStatus: true,
          })
        }
      } catch {
        // Silent background probe: errors surface only on explicit user actions.
      } finally {
        if (inFlightRef.current === controller) {
          inFlightRef.current = null
        }
      }
    },
    [enabled, terminalID, queries],
  )

  // Seed baseline mtimes shortly after root loads or new branches expand.
  useEffect(() => {
    if (!enabled || !currentDir) return
    const missingBaseline = watchedPathsRef.current.some(
      (dirPath) => !knownModTimesRef.current.has(dirPath),
    )
    if (!missingBaseline) return
    const timer = window.setTimeout(() => {
      void runProbe({ baselineOnly: true, force: true })
    }, FILE_SYNC_BASELINE_DELAY_MS)
    return () => window.clearTimeout(timer)
  }, [enabled, currentDir, watchedKey, runProbe])

  // Trigger 1: Window visibility restore & focus return (throttled).
  useEffect(() => {
    if (!enabled || !currentDir) return
    const onVisibleOrFocus = () => {
      if (document.visibilityState === 'visible') {
        void runProbe({ minGapMs: FILE_SYNC_FOCUS_THROTTLE_MS })
      }
    }
    document.addEventListener('visibilitychange', onVisibleOrFocus)
    window.addEventListener('focus', onVisibleOrFocus)
    return () => {
      document.removeEventListener('visibilitychange', onVisibleOrFocus)
      window.removeEventListener('focus', onVisibleOrFocus)
    }
  }, [enabled, currentDir, runProbe])

  // Trigger 2: Terminal command Enter / OSC 7 directory report (debounced).
  const lastActivityRef = useRef(terminalActivity)
  const lastCwdRef = useRef(cwd)
  useEffect(() => {
    const activityChanged = terminalActivity !== lastActivityRef.current
    const cwdChanged = cwd !== lastCwdRef.current
    lastActivityRef.current = terminalActivity
    lastCwdRef.current = cwd
    if (!enabled || !currentDir || (!activityChanged && !cwdChanged)) return
    const timer = window.setTimeout(() => {
      void runProbe({ minGapMs: 800 })
    }, FILE_SYNC_COMMAND_DEBOUNCE_MS)
    return () => window.clearTimeout(timer)
  }, [enabled, currentDir, terminalActivity, cwd, runProbe])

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
