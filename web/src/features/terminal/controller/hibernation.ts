export const HOT_TERMINAL_LIMIT = 8
export const HIBERNATION_IDLE_MS = 60_000
export const HIBERNATION_CHECK_INTERVAL_MS = 15_000

export interface HibernationTabSnapshot {
  readonly key: string
  readonly terminalId?: string
  readonly hasController: boolean
  readonly hibernated: boolean
  readonly lastActiveAt: number
  readonly remoteEnded: boolean
}

export interface HibernationSelectionContext {
  readonly now: number
  readonly visibleKeys: ReadonlySet<string>
  readonly uploadingTerminalIds: ReadonlySet<string>
  readonly broadcastTargetIds: ReadonlySet<string>
  readonly hotLimit?: number
  readonly idleMs?: number
}

/**
 * Selects tab keys that should eagerly create live frontend controllers during
 * page reload: every visible slot with a backend match stays hot, then the
 * remaining budget up to `hotLimit` is filled in tab order from matched tabs.
 */
export function selectHotRestoreKeys(
  orderedTabs: readonly { readonly key: string; readonly hasMatch: boolean }[],
  visibleKeys: ReadonlySet<string>,
  hotLimit = HOT_TERMINAL_LIMIT,
): Set<string> {
  const limit = Math.max(0, hotLimit)
  const hotKeys = new Set<string>()
  for (const tab of orderedTabs) {
    if (tab.hasMatch && visibleKeys.has(tab.key)) {
      hotKeys.add(tab.key)
    }
  }
  for (const tab of orderedTabs) {
    if (hotKeys.size >= limit) break
    if (tab.hasMatch) {
      hotKeys.add(tab.key)
    }
  }
  return hotKeys
}

/**
 * Selects background tabs eligible for frontend-only hibernation: keeps every
 * visible pane plus the most recently active hot window resident, and requires
 * idle duration past the threshold with no active upload, broadcast target
 * selection, or remote-ended shell output to preserve.
 */
export function selectHibernationCandidates(
  tabs: readonly HibernationTabSnapshot[],
  context: HibernationSelectionContext,
): string[] {
  const hotLimit = Math.max(0, context.hotLimit ?? HOT_TERMINAL_LIMIT)
  const idleMs = Math.max(0, context.idleMs ?? HIBERNATION_IDLE_MS)

  const liveTabs = tabs.filter(
    (tab) => tab.hasController && !tab.hibernated && Boolean(tab.terminalId),
  )

  const protectedKeys = new Set<string>()
  for (const tab of liveTabs) {
    if (context.visibleKeys.has(tab.key)) {
      protectedKeys.add(tab.key)
    }
  }

  const rankedByRecency = [...liveTabs].sort((a, b) => b.lastActiveAt - a.lastActiveAt)
  for (const tab of rankedByRecency) {
    if (protectedKeys.size >= hotLimit) break
    protectedKeys.add(tab.key)
  }

  const candidates: string[] = []
  for (const tab of liveTabs) {
    if (protectedKeys.has(tab.key)) continue
    if (context.visibleKeys.has(tab.key)) continue
    if (tab.remoteEnded) continue
    const terminalId = tab.terminalId
    if (!terminalId) continue
    if (context.uploadingTerminalIds.has(terminalId)) continue
    if (context.broadcastTargetIds.has(terminalId)) continue
    if (context.now - tab.lastActiveAt <= idleMs) continue
    candidates.push(tab.key)
  }
  return candidates
}

export interface HibernatableSession<TInfo extends { id: string }, TController> {
  info: TInfo
  controller: TController
}

export interface HibernatableTab<
  THost,
  TInfo extends { id: string },
  TController extends { dispose: () => void; isRemoteEnded: () => boolean },
> {
  key: string
  host: THost
  session?: HibernatableSession<TInfo, TController>
  hibernatedInfo?: TInfo
  hibernated?: boolean
  lastActiveAt: number
}

export function tabTerminalInfo<
  THost,
  TInfo extends { id: string },
  TController extends { dispose: () => void; isRemoteEnded: () => boolean },
>(tab: HibernatableTab<THost, TInfo, TController>): TInfo | undefined {
  return tab.session?.info ?? tab.hibernatedInfo
}

/**
 * Disposes only the frontend controller for eligible background tabs without
 * touching the remote PTY, keeping backend terminal metadata so persistence
 * and later VT-snapshot wakeup (`resume = true`) stay seamless.
 */
export function applyHibernationSweep<
  THost,
  TInfo extends { id: string },
  TController extends { dispose: () => void; isRemoteEnded: () => boolean },
>(
  tabs: readonly HibernatableTab<THost, TInfo, TController>[],
  context: HibernationSelectionContext,
): { tabs: HibernatableTab<THost, TInfo, TController>[]; hibernatedKeys: string[] } {
  const snapshots: HibernationTabSnapshot[] = tabs.map((tab) => ({
    key: tab.key,
    terminalId: tab.session?.info.id ?? tab.hibernatedInfo?.id,
    hasController: Boolean(tab.session),
    hibernated: Boolean(tab.hibernated),
    lastActiveAt: tab.lastActiveAt,
    remoteEnded: tab.session ? tab.session.controller.isRemoteEnded() : false,
  }))

  const candidates = selectHibernationCandidates(snapshots, context)
  if (candidates.length === 0) {
    return { tabs: [...tabs], hibernatedKeys: [] }
  }
  const candidateSet = new Set(candidates)
  const nextTabs = tabs.map((tab) => {
    if (!candidateSet.has(tab.key) || !tab.session) return tab
    const info = tab.session.info
    tab.session.controller.dispose()
    return {
      ...tab,
      session: undefined,
      hibernatedInfo: info,
      hibernated: true,
    }
  })
  return { tabs: nextTabs, hibernatedKeys: candidates }
}

/**
 * Wakes hibernated tabs by recreating frontend controllers with `resume = true`
 * so the backend replays its `0x03` VT snapshot.
 */
export function wakeHibernatedTabs<
  THost,
  TInfo extends { id: string },
  TController extends { dispose: () => void; isRemoteEnded: () => boolean },
>(
  tabs: readonly HibernatableTab<THost, TInfo, TController>[],
  keysToWake: Iterable<string>,
  now: number,
  createSession: (
    info: TInfo,
    host: THost,
    key: string,
    resume: true,
  ) => HibernatableSession<TInfo, TController>,
): { tabs: HibernatableTab<THost, TInfo, TController>[]; wokenKeys: string[] } {
  const wakeSet = new Set(keysToWake)
  const wokenKeys: string[] = []
  let changed = false

  const nextTabs = tabs.map((tab) => {
    if (!wakeSet.has(tab.key)) return tab
    if (!tab.hibernated || !tab.hibernatedInfo || tab.session) return tab
    const session = createSession(tab.hibernatedInfo, tab.host, tab.key, true)
    wokenKeys.push(tab.key)
    changed = true
    return {
      ...tab,
      session,
      hibernatedInfo: undefined,
      hibernated: false,
      lastActiveAt: now,
    }
  })

  return { tabs: changed ? nextTabs : [...tabs], wokenKeys }
}
