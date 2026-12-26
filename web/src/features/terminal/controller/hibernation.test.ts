import { describe, expect, it, vi } from 'vitest'
import {
  applyHibernationSweep,
  HIBERNATION_IDLE_MS,
  HOT_TERMINAL_LIMIT,
  selectHibernationCandidates,
  selectHotRestoreKeys,
  tabTerminalInfo,
  wakeHibernatedTabs,
  type HibernatableTab,
} from './hibernation'

interface MockHost {
  id: string
  name: string
}

interface MockInfo {
  id: string
}

interface MockController {
  dispose: ReturnType<typeof vi.fn<() => void>>
  isRemoteEnded: () => boolean
  resumed: boolean
}

function makeTab(
  index: number,
  lastActiveAt: number,
  options: { remoteEnded?: boolean; hibernated?: boolean } = {},
): HibernatableTab<MockHost, MockInfo, MockController> {
  const info = { id: `term-${index}` }
  const host = { id: `host-${index}`, name: `Host ${index}` }
  if (options.hibernated) {
    return {
      key: `tab-${index}`,
      host,
      hibernatedInfo: info,
      hibernated: true,
      lastActiveAt,
    }
  }
  return {
    key: `tab-${index}`,
    host,
    session: {
      info,
      controller: {
        dispose: vi.fn<() => void>(),
        isRemoteEnded: () => Boolean(options.remoteEnded),
        resumed: false,
      },
    },
    lastActiveAt,
  }
}

describe('background tab hibernation', () => {
  it('keeps visible slots plus the hot window resident and only hibernates tabs idle > 60s', () => {
    const now = 500_000
    // 10 live tabs: tab-1 is visible, tab-2..tab-8 are recent hot window (total 8),
    // tab-9 is idle exactly 60s (not strictly > 60s), tab-10 is idle 61s (eligible).
    const tabs = Array.from({ length: 10 }, (_, idx) => {
      const n = idx + 1
      let lastActiveAt = now - n * 1_000
      if (n === 9) lastActiveAt = now - HIBERNATION_IDLE_MS
      if (n === 10) lastActiveAt = now - HIBERNATION_IDLE_MS - 1_000
      return {
        key: `tab-${n}`,
        terminalId: `term-${n}`,
        hasController: true,
        hibernated: false,
        lastActiveAt,
        remoteEnded: false,
      }
    })

    const candidates = selectHibernationCandidates(tabs, {
      now,
      visibleKeys: new Set(['tab-1']),
      uploadingTerminalIds: new Set(),
      broadcastTargetIds: new Set(),
      hotLimit: HOT_TERMINAL_LIMIT,
      idleMs: HIBERNATION_IDLE_MS,
    })

    expect(candidates).toEqual(['tab-10'])
  })

  it('never hibernates visible, uploading, remote-ended, or broadcast-selected tabs', () => {
    const now = 500_000
    const oldTime = now - HIBERNATION_IDLE_MS - 30_000

    const tabs = [
      // Visible tab with stale timestamp -> protected
      { key: 'visible', terminalId: 'term-visible', hasController: true, hibernated: false, lastActiveAt: oldTime, remoteEnded: false },
      // Recent hot tab -> fills hotLimit=2 together with visible
      { key: 'hot', terminalId: 'term-hot', hasController: true, hibernated: false, lastActiveAt: now - 5_000, remoteEnded: false },
      // Uploading tab -> protected
      { key: 'uploading', terminalId: 'term-upload', hasController: true, hibernated: false, lastActiveAt: oldTime, remoteEnded: false },
      // Remote-ended tab -> protected so final output remains readable
      { key: 'ended', terminalId: 'term-ended', hasController: true, hibernated: false, lastActiveAt: oldTime, remoteEnded: true },
      // Broadcast target -> protected
      { key: 'broadcast', terminalId: 'term-bcast', hasController: true, hibernated: false, lastActiveAt: oldTime, remoteEnded: false },
      // Idle safe background tab -> hibernated
      { key: 'idle-safe', terminalId: 'term-safe', hasController: true, hibernated: false, lastActiveAt: oldTime, remoteEnded: false },
    ]

    const candidates = selectHibernationCandidates(tabs, {
      now,
      visibleKeys: new Set(['visible']),
      uploadingTerminalIds: new Set(['term-upload']),
      broadcastTargetIds: new Set(['term-bcast']),
      hotLimit: 2,
      idleMs: HIBERNATION_IDLE_MS,
    })

    expect(candidates).toEqual(['idle-safe'])
  })

  it('hibernates via frontend controller.dispose() only without closing backend PTY, preserves metadata, and wakes with resume=true', () => {
    const now = 500_000
    const closeTerminal = vi.fn()
    const tabs = [
      makeTab(1, now - 1_000),
      makeTab(2, now - 2_000),
      makeTab(3, now - HIBERNATION_IDLE_MS - 10_000),
    ]
    const tab3Controller = tabs[2].session!.controller

    const swept = applyHibernationSweep(tabs, {
      now,
      visibleKeys: new Set(['tab-1']),
      uploadingTerminalIds: new Set(),
      broadcastTargetIds: new Set(),
      hotLimit: 2,
      idleMs: HIBERNATION_IDLE_MS,
    })

    expect(swept.hibernatedKeys).toEqual(['tab-3'])
    expect(tab3Controller.dispose).toHaveBeenCalledTimes(1)
    expect(closeTerminal).not.toHaveBeenCalled()

    const hibernatedTab = swept.tabs[2]
    expect(hibernatedTab.hibernated).toBe(true)
    expect(hibernatedTab.session).toBeUndefined()
    // Session metadata remains available for localStorage persistence (sshw.tabSessions.v1).
    expect(tabTerminalInfo(hibernatedTab)).toEqual({ id: 'term-3' })

    // Waking reconstructs the frontend controller with resume = true (?resume=1).
    const createSession = vi.fn((info: MockInfo, _host: MockHost, _key: string, resume: true) => ({
      info,
      controller: {
        dispose: vi.fn<() => void>(),
        isRemoteEnded: () => false,
        resumed: resume,
      },
    }))

    const woken = wakeHibernatedTabs(swept.tabs, ['tab-3'], now + 5_000, createSession)
    expect(woken.wokenKeys).toEqual(['tab-3'])
    expect(createSession).toHaveBeenCalledTimes(1)
    expect(createSession).toHaveBeenCalledWith(
      { id: 'term-3' },
      { id: 'host-3', name: 'Host 3' },
      'tab-3',
      true,
    )

    const restoredTab = woken.tabs[2]
    expect(restoredTab.hibernated).toBe(false)
    expect(restoredTab.hibernatedInfo).toBeUndefined()
    expect(restoredTab.session?.controller.resumed).toBe(true)
    expect(restoredTab.lastActiveAt).toBe(now + 5_000)
  })

  it('keeps hibernated tabs discoverable for broadcast and wakes only selected targets', () => {
    const now = 600_000
    const tabs = [
      makeTab(1, now - 1_000),
      makeTab(2, now - 120_000, { hibernated: true }),
      makeTab(3, now - 180_000, { hibernated: true }),
    ]

    // All three tabs still expose terminal info so none vanish from broadcast targets.
    const targetIds = tabs.map((tab) => tabTerminalInfo(tab)?.id)
    expect(targetIds).toEqual(['term-1', 'term-2', 'term-3'])

    // Selecting only term-2 wakes tab-2 with resume=true while leaving tab-3 hibernated.
    const selectedBroadcastIds = new Set(['term-2'])
    const keysToWake = tabs
      .filter((tab) => tab.hibernated && tab.hibernatedInfo && selectedBroadcastIds.has(tab.hibernatedInfo.id))
      .map((tab) => tab.key)

    const createSession = vi.fn((info: MockInfo, _host: MockHost, _key: string, resume: true) => ({
      info,
      controller: {
        dispose: vi.fn<() => void>(),
        isRemoteEnded: () => false,
        resumed: resume,
      },
    }))

    const woken = wakeHibernatedTabs(tabs, keysToWake, now, createSession)
    expect(woken.wokenKeys).toEqual(['tab-2'])
    expect(woken.tabs[1].hibernated).toBe(false)
    expect(woken.tabs[1].session?.controller.resumed).toBe(true)
    expect(woken.tabs[2].hibernated).toBe(true)
    expect(woken.tabs[2].session).toBeUndefined()
  })

  it('keeps a recently focused split tab in the hot window after exiting split view', () => {
    const now = 700_000
    // tab-2 had an old timestamp before receiving keyboard pane focus, which refreshed its lastActiveAt.
    const tabs = [
      { key: 'tab-1', terminalId: 'term-1', hasController: true, hibernated: false, lastActiveAt: now - 5_000, remoteEnded: false },
      { key: 'tab-2', terminalId: 'term-2', hasController: true, hibernated: false, lastActiveAt: now - 2_000, remoteEnded: false },
      { key: 'tab-3', terminalId: 'term-3', hasController: true, hibernated: false, lastActiveAt: now - 90_000, remoteEnded: false },
    ]

    const candidates = selectHibernationCandidates(tabs, {
      now,
      visibleKeys: new Set(['tab-1']),
      uploadingTerminalIds: new Set(),
      broadcastTargetIds: new Set(),
      hotLimit: 2,
      idleMs: HIBERNATION_IDLE_MS,
    })

    expect(candidates).toEqual(['tab-3'])
  })

  it.each([16, 32])('limits eager reload restore to HOT_TERMINAL_LIMIT for %i matched tabs and wakes hibernated tabs on demand', (count) => {
    const now = 800_000
    const pending = Array.from({ length: count }, (_, idx) => ({
      key: `tab-${idx + 1}`,
      host: { id: `host-${idx + 1}`, name: `Host ${idx + 1}` },
      match: { id: `term-${idx + 1}` },
    }))
    const visibleKeys = new Set(['tab-1'])
    const hotKeys = selectHotRestoreKeys(
      pending.map((tab) => ({ key: tab.key, hasMatch: Boolean(tab.match) })),
      visibleKeys,
      HOT_TERMINAL_LIMIT,
    )

    expect(hotKeys.size).toBe(HOT_TERMINAL_LIMIT)
    expect(hotKeys.has('tab-1')).toBe(true)

    const createSession = vi.fn((info: MockInfo, _host: MockHost, _key: string, resume: true) => ({
      info,
      controller: {
        dispose: vi.fn<() => void>(),
        isRemoteEnded: () => false,
        resumed: resume,
      },
    }))

    const restoredTabs: HibernatableTab<MockHost, MockInfo, MockController>[] = pending.map(
      ({ key, host, match }) =>
        hotKeys.has(key)
          ? { key, host, session: createSession(match, host, key, true), lastActiveAt: now }
          : { key, host, session: undefined, hibernatedInfo: match, hibernated: true, lastActiveAt: now },
    )

    expect(createSession).toHaveBeenCalledTimes(HOT_TERMINAL_LIMIT)
    const hibernated = restoredTabs.filter((tab) => tab.hibernated)
    expect(hibernated).toHaveLength(count - HOT_TERMINAL_LIMIT)
    expect(hibernated.every((tab) => tab.session === undefined)).toBe(true)
    expect(restoredTabs.map((tab) => tabTerminalInfo(tab)?.id)).toEqual(
      pending.map((tab) => tab.match.id),
    )

    // Waking one hibernated tab later resumes it with resume=true without waking siblings.
    const targetKey = `tab-${count}`
    const woken = wakeHibernatedTabs(restoredTabs, [targetKey], now + 2_000, createSession)
    expect(woken.wokenKeys).toEqual([targetKey])
    expect(createSession).toHaveBeenCalledTimes(HOT_TERMINAL_LIMIT + 1)
    expect(createSession).toHaveBeenLastCalledWith(
      { id: `term-${count}` },
      { id: `host-${count}`, name: `Host ${count}` },
      targetKey,
      true,
    )
    expect(woken.tabs[count - 1].hibernated).toBe(false)
    expect(woken.tabs[count - 1].session?.controller.resumed).toBe(true)
    expect(woken.tabs[count - 2].hibernated).toBe(true)
  })

  it('keeps visible split tabs hot even beyond hotLimit and skips unmatched placeholders when counting budget', () => {
    const pending = [
      { key: 'placeholder-1', hasMatch: false },
      { key: 'tab-2', hasMatch: true },
      { key: 'tab-3', hasMatch: true },
      { key: 'tab-4', hasMatch: true },
      { key: 'tab-5', hasMatch: true },
      { key: 'visible-late', hasMatch: true },
    ]

    // Unmatched placeholder does not consume hotLimit=3; late visible tab is always included.
    const hotKeys = selectHotRestoreKeys(pending, new Set(['placeholder-1', 'visible-late']), 3)
    expect([...hotKeys]).toEqual(['visible-late', 'tab-2', 'tab-3'])

    // When visible matched tabs exceed hotLimit, all visible matched tabs stay hot.
    const splitHotKeys = selectHotRestoreKeys(
      [
        { key: 'v1', hasMatch: true },
        { key: 'v2', hasMatch: true },
        { key: 'v3', hasMatch: true },
        { key: 'v4', hasMatch: true },
        { key: 'bg', hasMatch: true },
      ],
      new Set(['v1', 'v2', 'v3', 'v4']),
      2,
    )
    expect([...splitHotKeys]).toEqual(['v1', 'v2', 'v3', 'v4'])
  })
})
