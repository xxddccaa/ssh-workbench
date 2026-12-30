import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  DEFAULT_HIDE_RELEASE_DELAY_MS,
  DEFAULT_MAX_ACTIVE_WEBGL,
  WebglPool,
  type BroadcastChannelLike,
  type CanvasLike,
  type WebglAddonLike,
  type WebglPoolClient,
} from './webgl-pool'

interface FakeAddonController {
  addon: WebglAddonLike
  loseContext: ReturnType<typeof vi.fn>
  dispose: ReturnType<typeof vi.fn>
  clearTextureAtlas: ReturnType<typeof vi.fn>
  emitContextLoss: () => void
  emitAddAtlasCanvas: (canvas: unknown) => void
  emitRemoveAtlasCanvas: (canvas: unknown) => void
  canvases: CanvasLike[]
}

function createFakeAddon(): FakeAddonController {
  let lossListener: (() => void) | null = null
  let addAtlasListener: ((canvas: unknown) => void) | null = null
  let removeAtlasListener: ((canvas: unknown) => void) | null = null
  let contextLost = false

  const loseContext = vi.fn(() => {
    contextLost = true
  })
  const gl = {
    isContextLost: () => contextLost,
    getExtension: vi.fn((name: string) => (name === 'WEBGL_lose_context' ? { loseContext } : null)),
  }
  const webglCanvas: CanvasLike = {
    getContext: (kind: string) => (kind === 'webgl2' ? gl : null),
  }
  // Include a 2D canvas alongside the WebGL2 canvas to verify non-WebGL layers are ignored.
  const layer2dCanvas: CanvasLike = {
    getContext: () => null,
  }

  const dispose = vi.fn()
  const clearTextureAtlas = vi.fn()

  const addon: WebglAddonLike = {
    onContextLoss: (listener) => {
      lossListener = listener
      return {
        dispose: () => {
          if (lossListener === listener) lossListener = null
        },
      }
    },
    onAddTextureAtlasCanvas: (listener) => {
      addAtlasListener = listener
      return {
        dispose: () => {
          if (addAtlasListener === listener) addAtlasListener = null
        },
      }
    },
    onRemoveTextureAtlasCanvas: (listener) => {
      removeAtlasListener = listener
      return {
        dispose: () => {
          if (removeAtlasListener === listener) removeAtlasListener = null
        },
      }
    },
    clearTextureAtlas,
    dispose,
  }

  return {
    addon,
    loseContext,
    dispose,
    clearTextureAtlas,
    emitContextLoss: () => lossListener?.(),
    emitAddAtlasCanvas: (canvas: unknown) => addAtlasListener?.(canvas),
    emitRemoveAtlasCanvas: (canvas: unknown) => removeAtlasListener?.(canvas),
    canvases: [layer2dCanvas, webglCanvas],
  }
}

function createClient(
  id: string,
  options: { eligible?: () => boolean; attachImpl?: () => WebglAddonLike } = {},
) {
  const addons: FakeAddonController[] = []
  const detachReasons: string[] = []
  const client: WebglPoolClient = {
    id,
    isEligible: options.eligible ?? (() => true),
    attachAddon: () => {
      if (options.attachImpl) return options.attachImpl()
      const created = createFakeAddon()
      addons.push(created)
      return created.addon
    },
    getCanvases: () => {
      const latest = addons[addons.length - 1]
      return latest ? latest.canvases : []
    },
    onDetached: (reason) => {
      detachReasons.push(reason)
    },
  }
  return { client, addons, detachReasons }
}

function createChannelBus() {
  const listeners = new Set<(event: { data: unknown }) => void>()
  const createChannel = (): BroadcastChannelLike => {
    const local = new Set<(event: { data: unknown }) => void>()
    return {
      postMessage: (data) => {
        for (const listener of listeners) {
          if (!local.has(listener)) listener({ data })
        }
      },
      addEventListener: (_type, listener) => {
        local.add(listener)
        listeners.add(listener)
      },
      removeEventListener: (_type, listener) => {
        local.delete(listener)
        listeners.delete(listener)
      },
      close: () => {
        for (const listener of local) listeners.delete(listener)
        local.clear()
      },
    }
  }
  return { createChannel }
}

describe('WebglPool', () => {
  afterEach(() => {
    vi.useRealTimers()
  })

  it('caps active WebGL2 contexts at <= 4 and evicts LRU with explicit loseContext()', () => {
    const pool = new WebglPool({
      maxActive: 8, // clamped to hard cap 4
      env: { isWebgl2Supported: () => true, createBroadcastChannel: () => null },
    })

    const clients = ['t1', 't2', 't3', 't4', 't5'].map((id) => createClient(id))
    for (let i = 0; i < 4; i++) {
      expect(pool.acquire(clients[i].client)).toBe(true)
    }
    expect(pool.getStats().maxActive).toBe(DEFAULT_MAX_ACTIVE_WEBGL)
    expect(pool.getStats().activeCount).toBe(4)

    // Touch t1 so t2 becomes the least recently used entry.
    expect(pool.touch('t1')).toBe(true)
    expect(pool.acquire(clients[4].client)).toBe(true)

    expect(pool.getStats().activeCount).toBe(4)
    expect(pool.getStats().evictionCount).toBe(1)
    expect(pool.isActive('t2')).toBe(false)
    expect(pool.isActive('t1')).toBe(true)
    expect(pool.isActive('t5')).toBe(true)

    // Evicted entry must dispose xterm addon and explicitly release browser GPU quota.
    expect(clients[1].addons[0].dispose).toHaveBeenCalledTimes(1)
    expect(clients[1].addons[0].loseContext).toHaveBeenCalledTimes(1)
    expect(clients[1].detachReasons).toEqual(['evict'])
    expect(pool.getStats().explicitLoseContextCount).toBe(1)

    // Touching an evicted pane re-acquires WebGL and evicts the next oldest (t3).
    expect(pool.touch('t2')).toBe(true)
    expect(pool.isActive('t2')).toBe(true)
    expect(pool.isActive('t3')).toBe(false)
    expect(clients[2].addons[0].loseContext).toHaveBeenCalledTimes(1)

    pool.destroy()
  })

  it('recovers from onContextLoss with exponential backoff up to the circuit-breaker limit and resets on touch', () => {
    vi.useFakeTimers()
    const pool = new WebglPool({
      maxRecoveryAttempts: 3,
      recoveryBaseDelayMs: 300,
      env: { isWebgl2Supported: () => true, createBroadcastChannel: () => null },
    })

    const t1 = createClient('t1')
    expect(pool.acquire(t1.client)).toBe(true)
    expect(t1.addons).toHaveLength(1)

    // Loss #1 -> recovers after 300ms
    t1.addons[0].emitContextLoss()
    expect(pool.isActive('t1')).toBe(false)
    expect(pool.getStats().contextLossCount).toBe(1)
    expect(t1.addons[0].loseContext).toHaveBeenCalledTimes(1)
    vi.advanceTimersByTime(299)
    expect(pool.isActive('t1')).toBe(false)
    vi.advanceTimersByTime(1)
    expect(pool.isActive('t1')).toBe(true)
    expect(t1.addons).toHaveLength(2)

    // Loss #2 -> recovers after 600ms
    t1.addons[1].emitContextLoss()
    vi.advanceTimersByTime(599)
    expect(pool.isActive('t1')).toBe(false)
    vi.advanceTimersByTime(1)
    expect(pool.isActive('t1')).toBe(true)
    expect(t1.addons).toHaveLength(3)

    // Loss #3 -> recovers after 1200ms
    t1.addons[2].emitContextLoss()
    vi.advanceTimersByTime(1199)
    expect(pool.isActive('t1')).toBe(false)
    vi.advanceTimersByTime(1)
    expect(pool.isActive('t1')).toBe(true)
    expect(t1.addons).toHaveLength(4)

    // Loss #4 -> trips circuit breaker (no further automatic recovery)
    t1.addons[3].emitContextLoss()
    expect(pool.getStats().contextLossCount).toBe(4)
    vi.advanceTimersByTime(10_000)
    expect(pool.isActive('t1')).toBe(false)
    expect(t1.addons).toHaveLength(4)
    expect(pool.acquire(t1.client)).toBe(false)

    // Focusing / switching back resets recovery attempts and re-attaches WebGL.
    expect(pool.touch('t1')).toBe(true)
    expect(pool.isActive('t1')).toBe(true)
    expect(t1.addons).toHaveLength(5)
    expect(pool.getRecoveryAttempts('t1')).toBe(0)

    pool.destroy()
  })

  it('distinguishes permanently unsupported WebGL2 from transient initial attachment failures', () => {
    vi.useFakeTimers()

    const unsupportedPool = new WebglPool({
      env: { isWebgl2Supported: () => false, createBroadcastChannel: () => null },
    })
    const c1 = createClient('c1')
    expect(unsupportedPool.acquire(c1.client)).toBe(false)
    expect(unsupportedPool.isPermanentlyUnsupported()).toBe(true)
    expect(unsupportedPool.touch('c1')).toBe(false)
    expect(c1.addons).toHaveLength(0)
    unsupportedPool.destroy()

    // When WebGL2 becomes unsupported before the first attach fails, permanently disable retries.
    let supported = true
    const becameUnsupportedPool = new WebglPool({
      maxRecoveryAttempts: 3,
      recoveryBaseDelayMs: 300,
      env: { isWebgl2Supported: () => supported, createBroadcastChannel: () => null },
    })
    const unsupportedOnThrow = createClient('u1', {
      attachImpl: () => {
        supported = false
        throw new Error('WebGL2 not supported')
      },
    })
    expect(becameUnsupportedPool.acquire(unsupportedOnThrow.client)).toBe(false)
    expect(becameUnsupportedPool.isPermanentlyUnsupported()).toBe(true)
    expect(becameUnsupportedPool.getRecoveryAttempts('u1')).toBe(0)
    vi.advanceTimersByTime(10_000)
    expect(becameUnsupportedPool.touch('u1')).toBe(false)
    becameUnsupportedPool.destroy()

    // When WebGL2 is supported, an initial attach failure (e.g., cross-tab GPU exhaustion)
    // retries with exponential backoff and remains recoverable via touch().
    let remainingFailures = 4
    const transientPool = new WebglPool({
      maxRecoveryAttempts: 3,
      recoveryBaseDelayMs: 300,
      env: { isWebgl2Supported: () => true, createBroadcastChannel: () => null },
    })
    const c2 = createClient('c2', {
      attachImpl: () => {
        if (remainingFailures > 0) {
          remainingFailures--
          throw new Error('GPU context limit reached')
        }
        return createFakeAddon().addon
      },
    })
    expect(transientPool.acquire(c2.client)).toBe(false)
    expect(transientPool.isPermanentlyUnsupported()).toBe(false)
    expect(transientPool.getRecoveryAttempts('c2')).toBe(1)

    // Backoff schedule: 300ms -> attempt 2, 600ms -> attempt 3, 1200ms -> attempt 4 (trips breaker).
    vi.advanceTimersByTime(299)
    expect(transientPool.getRecoveryAttempts('c2')).toBe(1)
    vi.advanceTimersByTime(1)
    expect(transientPool.getRecoveryAttempts('c2')).toBe(2)
    vi.advanceTimersByTime(600)
    expect(transientPool.getRecoveryAttempts('c2')).toBe(3)
    vi.advanceTimersByTime(1_200)
    expect(transientPool.getRecoveryAttempts('c2')).toBe(4)
    expect(transientPool.isActive('c2')).toBe(false)
    expect(transientPool.isPermanentlyUnsupported()).toBe(false)

    // Touch resets recovery budget and succeeds once GPU capacity frees up.
    expect(transientPool.touch('c2')).toBe(true)
    expect(transientPool.isActive('c2')).toBe(true)
    expect(transientPool.getRecoveryAttempts('c2')).toBe(0)
    transientPool.destroy()

    // Automatic recovery succeeds when a transient initial failure clears before circuit breaker trips.
    let autoFailures = 1
    const autoRecoverPool = new WebglPool({
      maxRecoveryAttempts: 3,
      recoveryBaseDelayMs: 300,
      env: { isWebgl2Supported: () => true, createBroadcastChannel: () => null },
    })
    const c3 = createClient('c3', {
      attachImpl: () => {
        if (autoFailures > 0) {
          autoFailures--
          throw new Error('Transient WebGL error')
        }
        return createFakeAddon().addon
      },
    })
    expect(autoRecoverPool.acquire(c3.client)).toBe(false)
    expect(autoRecoverPool.isPermanentlyUnsupported()).toBe(false)
    vi.advanceTimersByTime(300)
    expect(autoRecoverPool.isActive('c3')).toBe(true)
    autoRecoverPool.destroy()
  })

  it('releases all contexts after page stays hidden beyond the idle delay and restores them when visible again', () => {
    vi.useFakeTimers()
    let visibility: DocumentVisibilityState = 'visible'
    let focused = true
    const hooks: { onVisChange?: () => void } = {}

    const pool = new WebglPool({
      hideReleaseDelayMs: DEFAULT_HIDE_RELEASE_DELAY_MS,
      env: {
        isWebgl2Supported: () => true,
        createBroadcastChannel: () => null,
        getVisibilityState: () => visibility,
        hasDocumentFocus: () => focused,
        onVisibilityChange: (listener) => {
          hooks.onVisChange = listener
          return () => {
            hooks.onVisChange = undefined
          }
        },
      },
    })

    const t1 = createClient('t1')
    const t2 = createClient('t2')
    pool.acquire(t1.client)
    pool.acquire(t2.client)
    expect(pool.getStats().activeCount).toBe(2)

    // Brief hide (< DEFAULT_HIDE_RELEASE_DELAY_MS) does not drop contexts.
    visibility = 'hidden'
    hooks.onVisChange?.()
    vi.advanceTimersByTime(DEFAULT_HIDE_RELEASE_DELAY_MS - 1)
    expect(pool.getStats().activeCount).toBe(2)
    visibility = 'visible'
    hooks.onVisChange?.()
    vi.advanceTimersByTime(10_000)
    expect(pool.getStats().activeCount).toBe(2)

    // Hide >= DEFAULT_HIDE_RELEASE_DELAY_MS releases all active contexts explicitly.
    visibility = 'hidden'
    focused = false
    hooks.onVisChange?.()
    vi.advanceTimersByTime(DEFAULT_HIDE_RELEASE_DELAY_MS)
    expect(pool.getStats().activeCount).toBe(0)
    expect(pool.getStats().suspendedForHidden).toBe(true)
    expect(t1.addons[0].loseContext).toHaveBeenCalledTimes(1)
    expect(t2.addons[0].loseContext).toHaveBeenCalledTimes(1)

    // Becoming visible immediately restores eligible clients even before document focus arrives.
    visibility = 'visible'
    hooks.onVisChange?.()
    expect(pool.getStats().suspendedForHidden).toBe(false)
    expect(pool.getStats().activeCount).toBe(2)
    expect(t1.addons).toHaveLength(2)
    expect(t2.addons).toHaveLength(2)

    pool.destroy()
  })

  it('allows direct acquire() when suspendedForHidden becomes visible without focus, while keeping yieldedToPeer gated on focus', () => {
    vi.useFakeTimers()
    const bus = createChannelBus()
    let visibility: DocumentVisibilityState = 'visible'
    let focused = true
    const hooks: { onVisChange?: () => void } = {}

    const pool = new WebglPool({
      tabId: 'tab-primary',
      hideReleaseDelayMs: 1_000,
      env: {
        isWebgl2Supported: () => true,
        getVisibilityState: () => visibility,
        hasDocumentFocus: () => focused,
        onVisibilityChange: (listener) => {
          hooks.onVisChange = listener
          return () => {
            hooks.onVisChange = undefined
          }
        },
        createBroadcastChannel: () => bus.createChannel(),
      },
    })

    const peer = new WebglPool({
      tabId: 'tab-peer',
      env: {
        isWebgl2Supported: () => true,
        getVisibilityState: () => 'visible',
        hasDocumentFocus: () => true,
        createBroadcastChannel: () => bus.createChannel(),
      },
    })

    const c1 = createClient('c1')
    expect(pool.acquire(c1.client)).toBe(true)

    // Hide long enough to set suspendedForHidden=true, then flip visibility without firing onVisChange.
    visibility = 'hidden'
    focused = false
    hooks.onVisChange?.()
    vi.advanceTimersByTime(1_000)
    expect(pool.getStats().suspendedForHidden).toBe(true)

    visibility = 'visible'
    // Direct acquire() succeeds while visible even though focused is still false.
    expect(pool.acquire(c1.client)).toBe(true)
    expect(pool.getStats().suspendedForHidden).toBe(false)

    // Now yield to peer while unfocused: direct acquire() must stay blocked until focused.
    const peerClient = createClient('p1')
    expect(peer.acquire(peerClient.client)).toBe(true)
    expect(pool.getStats().yieldedToPeer).toBe(true)
    expect(pool.acquire(c1.client)).toBe(false)

    focused = true
    expect(pool.acquire(c1.client)).toBe(true)
    expect(pool.getStats().yieldedToPeer).toBe(false)

    pool.destroy()
    peer.destroy()
  })

  it('coordinates across browser tabs via BroadcastChannel and restores when refocused', () => {
    const bus = createChannelBus()
    let tab1Visible: DocumentVisibilityState = 'visible'
    let tab1Focused = true
    const tab1Hooks: { onFocus?: () => void } = {}

    const poolA = new WebglPool({
      tabId: 'tab-a',
      env: {
        isWebgl2Supported: () => true,
        getVisibilityState: () => tab1Visible,
        hasDocumentFocus: () => tab1Focused,
        onWindowFocus: (listener) => {
          tab1Hooks.onFocus = listener
          return () => {
            tab1Hooks.onFocus = undefined
          }
        },
        createBroadcastChannel: () => bus.createChannel(),
      },
    })

    const poolB = new WebglPool({
      tabId: 'tab-b',
      env: {
        isWebgl2Supported: () => true,
        getVisibilityState: () => 'visible',
        hasDocumentFocus: () => true,
        createBroadcastChannel: () => bus.createChannel(),
      },
    })

    const a1 = createClient('a1')
    const b1 = createClient('b1')
    poolA.acquire(a1.client)
    expect(poolA.getStats().activeCount).toBe(1)

    // Tab A yields foreground while Tab B acquires a WebGL context.
    tab1Focused = false
    poolB.acquire(b1.client)

    expect(poolA.getStats().yieldedToPeer).toBe(true)
    expect(poolA.getStats().activeCount).toBe(0)
    expect(a1.addons[0].loseContext).toHaveBeenCalledTimes(1)
    expect(poolB.getStats().activeCount).toBe(1)

    // Returning focus to Tab A restores its WebGL context.
    tab1Visible = 'visible'
    tab1Focused = true
    tab1Hooks.onFocus?.()
    expect(poolA.getStats().yieldedToPeer).toBe(false)
    expect(poolA.getStats().activeCount).toBe(1)

    poolA.destroy()
    poolB.destroy()
  })

  it('clears texture atlas when observed atlas pages hit the high-water mark', () => {
    let now = 10_000
    let scheduledFlush: (() => void) | null = null
    const pool = new WebglPool({
      atlasHighWaterPages: 8,
      atlasClearCooldownMs: 5_000,
      env: {
        isWebgl2Supported: () => true,
        createBroadcastChannel: () => null,
        now: () => now,
        scheduleAtlasClear: (fn) => {
          scheduledFlush = fn
          return () => {
            if (scheduledFlush === fn) scheduledFlush = null
          }
        },
      },
    })

    const t1 = createClient('t1')
    pool.acquire(t1.client)
    const addon = t1.addons[0]

    const pages = Array.from({ length: 8 }, (_, index) => ({ page: index }))
    for (let i = 0; i < 7; i++) {
      addon.emitAddAtlasCanvas(pages[i])
    }
    expect(pool.getStats().atlasPageCount).toBe(7)
    expect(scheduledFlush).toBeNull()

    // Removing a merged page drops count back down so premature clears do not fire.
    addon.emitRemoveAtlasCanvas(pages[0])
    expect(pool.getStats().atlasPageCount).toBe(6)
    addon.emitAddAtlasCanvas(pages[7])
    expect(pool.getStats().atlasPageCount).toBe(7)
    expect(scheduledFlush).toBeNull()

    // Adding an 8th distinct page hits the high-water threshold and schedules cleanup.
    addon.emitAddAtlasCanvas({ page: 8 })
    expect(pool.getStats().atlasPageCount).toBe(8)
    expect(scheduledFlush).not.toBeNull()

    // Deferred cleanup flushes the atlas and resets tracked page count.
    const runFlush = scheduledFlush as (() => void) | null
    scheduledFlush = null
    runFlush?.()
    expect(addon.clearTextureAtlas).toHaveBeenCalledTimes(1)
    expect(pool.getStats().atlasPageCount).toBe(0)
    expect(pool.getStats().atlasClearCount).toBe(1)

    // Cooldown prevents immediate thrashing if pages spike again within 5s.
    now += 1_000
    for (let i = 0; i < 8; i++) addon.emitAddAtlasCanvas({ burst: i })
    expect(scheduledFlush).toBeNull()

    // Once cooldown elapses, hitting the watermark schedules cleanup again.
    now += 5_000
    addon.emitAddAtlasCanvas({ afterCooldown: true })
    expect(scheduledFlush).not.toBeNull()
    const runSecondFlush = scheduledFlush as (() => void) | null
    scheduledFlush = null
    runSecondFlush?.()
    expect(addon.clearTextureAtlas).toHaveBeenCalledTimes(2)
    expect(pool.getStats().atlasClearCount).toBe(2)

    pool.destroy()
  })

  it('isolates texture atlas canvases per active pane so detaching or clearing paneB does not leak or clear paneA', () => {
    let scheduledFlush: (() => void) | null = null
    const pool = new WebglPool({
      atlasHighWaterPages: 8,
      atlasClearCooldownMs: 0,
      env: {
        isWebgl2Supported: () => true,
        createBroadcastChannel: () => null,
        scheduleAtlasClear: (fn) => {
          scheduledFlush = fn
          return () => {
            if (scheduledFlush === fn) scheduledFlush = null
          }
        },
      },
    })

    const paneA = createClient('paneA')
    const paneB = createClient('paneB')
    expect(pool.acquire(paneA.client)).toBe(true)
    const addonA = paneA.addons[0]

    // Keep paneA at 2 atlas pages.
    addonA.emitAddAtlasCanvas({ owner: 'A', page: 0 })
    addonA.emitAddAtlasCanvas({ owner: 'A', page: 1 })
    expect(pool.getStats().atlasPageCount).toBe(2)

    // Repeatedly mount, add 3 pages (total 5 < 8), and release paneB across 5 rounds
    // (15 historical canvases total, well above high-water mark 8).
    for (let round = 0; round < 5; round++) {
      expect(pool.acquire(paneB.client)).toBe(true)
      const addonB = paneB.addons[paneB.addons.length - 1]
      addonB.emitAddAtlasCanvas({ owner: 'B', round, page: 0 })
      addonB.emitAddAtlasCanvas({ owner: 'B', round, page: 1 })
      addonB.emitAddAtlasCanvas({ owner: 'B', round, page: 2 })
      expect(pool.getStats().atlasPageCount).toBe(5)
      expect(scheduledFlush).toBeNull()

      pool.release('paneB')
      expect(pool.getStats().atlasPageCount).toBe(2)
      expect(addonA.clearTextureAtlas).not.toHaveBeenCalled()
    }

    // Re-attach paneB and clear only paneB's atlas: paneA count and calls remain intact.
    expect(pool.acquire(paneB.client)).toBe(true)
    const latestB = paneB.addons[paneB.addons.length - 1]
    latestB.emitAddAtlasCanvas({ owner: 'B', page: 0 })
    latestB.emitAddAtlasCanvas({ owner: 'B', page: 1 })
    latestB.emitAddAtlasCanvas({ owner: 'B', page: 2 })
    expect(pool.getStats().atlasPageCount).toBe(5)

    pool.clearTextureAtlas('paneB')
    expect(latestB.clearTextureAtlas).toHaveBeenCalledTimes(1)
    expect(addonA.clearTextureAtlas).not.toHaveBeenCalled()
    expect(pool.getStats().atlasPageCount).toBe(2)

    // If paneB pushes total pages to high-water and is detached before flush runs,
    // the pending clear is cancelled so paneA is not flushed unnecessarily.
    for (let i = 0; i < 6; i++) {
      latestB.emitAddAtlasCanvas({ owner: 'B', spike: i })
    }
    expect(pool.getStats().atlasPageCount).toBe(8)
    expect(scheduledFlush).not.toBeNull()
    pool.release('paneB')
    expect(pool.getStats().atlasPageCount).toBe(2)
    expect(scheduledFlush).toBeNull()
    expect(addonA.clearTextureAtlas).not.toHaveBeenCalled()

    pool.destroy()
  })

  it('skips ineligible (suspended/unmounted) clients on visibility restore and falls back gracefully without BroadcastChannel', () => {
    vi.useFakeTimers()
    let visibility: DocumentVisibilityState = 'visible'
    let suspended = false
    const hooks: { onVisChange?: () => void } = {}

    const pool = new WebglPool({
      env: {
        isWebgl2Supported: () => true,
        createBroadcastChannel: () => null,
        getVisibilityState: () => visibility,
        onVisibilityChange: (listener) => {
          hooks.onVisChange = listener
          return () => {
            hooks.onVisChange = undefined
          }
        },
      },
    })

    const activePane = createClient('active-pane')
    const editorHiddenPane = createClient('editor-hidden', { eligible: () => !suspended })
    pool.acquire(activePane.client)
    pool.acquire(editorHiddenPane.client)
    expect(pool.getStats().activeCount).toBe(2)

    // Suspend the second pane (e.g. editor covers terminal-stage).
    suspended = true
    pool.release('editor-hidden')
    expect(pool.isActive('editor-hidden')).toBe(false)
    expect(editorHiddenPane.addons[0].loseContext).toHaveBeenCalledTimes(1)

    // Hide page > 5s and restore: only eligible pane gets WebGL back.
    visibility = 'hidden'
    hooks.onVisChange?.()
    vi.advanceTimersByTime(DEFAULT_HIDE_RELEASE_DELAY_MS)
    expect(pool.getStats().activeCount).toBe(0)

    visibility = 'visible'
    hooks.onVisChange?.()
    expect(pool.isActive('active-pane')).toBe(true)
    expect(pool.isActive('editor-hidden')).toBe(false)

    // Resuming the suspended pane re-attaches WebGL cleanly.
    suspended = false
    expect(pool.acquire(editorHiddenPane.client)).toBe(true)
    expect(pool.isActive('editor-hidden')).toBe(true)

    pool.destroy()
  })
})
