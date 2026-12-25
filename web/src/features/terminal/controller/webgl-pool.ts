export const DEFAULT_MAX_ACTIVE_WEBGL = 4
export const DEFAULT_HIDE_RELEASE_DELAY_MS = 5_000
export const DEFAULT_ATLAS_HIGH_WATER_PAGES = 8
export const DEFAULT_ATLAS_CLEAR_COOLDOWN_MS = 5_000
export const DEFAULT_MAX_RECOVERY_ATTEMPTS = 3
export const DEFAULT_RECOVERY_BASE_DELAY_MS = 300
export const WEBGL_POOL_CHANNEL_NAME = 'sshw:webgl-pool'

export interface Disposable {
  dispose: () => void
}

export interface WebglContextLike {
  getExtension?: (name: string) => { loseContext?: () => void } | null
  isContextLost?: () => boolean
}

export interface CanvasLike {
  getContext?: (contextId: string) => unknown
}

export interface WebglAddonLike {
  onContextLoss: (listener: () => void) => Disposable
  onAddTextureAtlasCanvas?: (listener: (canvas: unknown) => void) => Disposable
  onRemoveTextureAtlasCanvas?: (listener: (canvas: unknown) => void) => Disposable
  clearTextureAtlas: () => void
  dispose: () => void
}

export type WebglDetachReason = 'release' | 'evict' | 'hidden' | 'peer' | 'context-loss'

export interface WebglPoolClient {
  readonly id: string
  attachAddon: () => WebglAddonLike
  getCanvases: () => Iterable<CanvasLike>
  isEligible: () => boolean
  onAttached?: (addon: WebglAddonLike) => void
  onDetached?: (reason: WebglDetachReason) => void
}

export interface WebglPoolStats {
  readonly maxActive: number
  readonly activeCount: number
  readonly registeredCount: number
  readonly evictionCount: number
  readonly contextLossCount: number
  readonly explicitLoseContextCount: number
  readonly atlasPageCount: number
  readonly atlasClearCount: number
  readonly permanentlyUnsupported: boolean
  readonly suspendedForHidden: boolean
  readonly yieldedToPeer: boolean
}

export interface BroadcastChannelLike {
  postMessage: (message: unknown) => void
  close: () => void
  addEventListener: (type: 'message', listener: (event: { data: unknown }) => void) => void
  removeEventListener: (type: 'message', listener: (event: { data: unknown }) => void) => void
}

export interface WebglPoolEnvironment {
  getVisibilityState?: () => DocumentVisibilityState
  hasDocumentFocus?: () => boolean
  isWebgl2Supported?: () => boolean
  onVisibilityChange?: (listener: () => void) => () => void
  onWindowFocus?: (listener: () => void) => () => void
  createBroadcastChannel?: (name: string) => BroadcastChannelLike | null
  setTimeout?: (fn: () => void, ms: number) => ReturnType<typeof setTimeout>
  clearTimeout?: (timer: ReturnType<typeof setTimeout>) => void
  scheduleAtlasClear?: (fn: () => void) => () => void
  now?: () => number
}

export interface WebglPoolOptions {
  maxActive?: number
  hideReleaseDelayMs?: number
  atlasHighWaterPages?: number
  atlasClearCooldownMs?: number
  maxRecoveryAttempts?: number
  recoveryBaseDelayMs?: number
  tabId?: string
  env?: WebglPoolEnvironment
}

interface ActiveEntry {
  client: WebglPoolClient
  addon: WebglAddonLike
  disposables: Disposable[]
}

interface PeerMessage {
  type: 'claim'
  tabId: string
  at: number
}

declare global {
  interface Window {
    readonly __sshwWebglStats?: WebglPoolStats
  }
}

function defaultIsWebgl2Supported(): boolean {
  return typeof WebGL2RenderingContext !== 'undefined'
}

function defaultBroadcastChannel(name: string): BroadcastChannelLike | null {
  if (typeof BroadcastChannel === 'undefined') return null
  try {
    return new BroadcastChannel(name)
  } catch {
    return null
  }
}

function defaultScheduleAtlasClear(
  fn: () => void,
  setTimer: (callback: () => void, ms: number) => ReturnType<typeof setTimeout>,
  clearTimer: (timer: ReturnType<typeof setTimeout>) => void,
): () => void {
  // Defer atlas clearing out of the active glyph rasterization call stack so
  // xterm finishes the current frame before rebuilding the texture atlas.
  if (typeof requestIdleCallback === 'function' && typeof cancelIdleCallback === 'function') {
    const handle = requestIdleCallback(() => fn(), { timeout: 250 })
    return () => cancelIdleCallback(handle)
  }
  const timer = setTimer(fn, 0)
  return () => clearTimer(timer)
}

function collectWebgl2Contexts(canvases: Iterable<CanvasLike>): WebglContextLike[] {
  const contexts: WebglContextLike[] = []
  for (const canvas of canvases) {
    try {
      const ctx = canvas.getContext?.('webgl2') as WebglContextLike | null | undefined
      if (ctx && typeof ctx.getExtension === 'function') contexts.push(ctx)
    } catch {
      // Ignore canvases already bound to 2D contexts or detached elements.
    }
  }
  return contexts
}

function looksPermanentlyUnsupported(error: unknown): boolean {
  if (!(error instanceof Error)) return false
  return /webgl2.*not supported|safari 16|unsupported/i.test(error.message)
}

function createTabId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID()
  }
  return `tab-${Math.random().toString(36).slice(2)}-${Date.now()}`
}

/**
 * Global LRU pool capping concurrent WebGL2 contexts across terminals so
 * multi-pane sessions stay within browser GPU context limits and explicitly
 * return lost slots instead of waiting for garbage collection.
 */
export class WebglPool {
  private readonly maxActive: number
  private readonly hideReleaseDelayMs: number
  private readonly atlasHighWaterPages: number
  private readonly atlasClearCooldownMs: number
  private readonly maxRecoveryAttempts: number
  private readonly recoveryBaseDelayMs: number
  private readonly tabId: string

  private readonly getVisibilityState: () => DocumentVisibilityState
  private readonly hasDocumentFocus: () => boolean
  private readonly isWebgl2Supported: () => boolean
  private readonly setTimer: (fn: () => void, ms: number) => ReturnType<typeof setTimeout>
  private readonly clearTimer: (timer: ReturnType<typeof setTimeout>) => void
  private readonly scheduleAtlasClear: (fn: () => void) => () => void
  private readonly now: () => number

  /** Registered clients in LRU -> MRU order (most recently touched last). */
  private readonly clients = new Map<string, WebglPoolClient>()
  /** Currently attached WebGL addons in LRU -> MRU order. */
  private readonly active = new Map<string, ActiveEntry>()
  private readonly recoveryAttempts = new Map<string, number>()
  private readonly recoveryTimers = new Map<string, ReturnType<typeof setTimeout>>()
  private readonly atlasCanvases = new Set<unknown>()

  private channel: BroadcastChannelLike | null = null
  private cleanupVisibility?: () => void
  private cleanupFocus?: () => void
  private hideTimer: ReturnType<typeof setTimeout> | null = null
  private cancelAtlasClear: (() => void) | null = null
  private lastAtlasClearAt = -Infinity

  private permanentlyUnsupported = false
  private suspendedForHidden = false
  private yieldedToPeer = false
  private totalAttached = 0
  private evictionCount = 0
  private contextLossCount = 0
  private explicitLoseContextCount = 0
  private atlasClearCount = 0
  private destroyed = false

  constructor(options: WebglPoolOptions = {}) {
    const requestedMax = options.maxActive ?? DEFAULT_MAX_ACTIVE_WEBGL
    this.maxActive = Math.max(1, Math.min(DEFAULT_MAX_ACTIVE_WEBGL, Math.floor(requestedMax)))
    this.hideReleaseDelayMs = options.hideReleaseDelayMs ?? DEFAULT_HIDE_RELEASE_DELAY_MS
    this.atlasHighWaterPages = Math.max(1, options.atlasHighWaterPages ?? DEFAULT_ATLAS_HIGH_WATER_PAGES)
    this.atlasClearCooldownMs = Math.max(0, options.atlasClearCooldownMs ?? DEFAULT_ATLAS_CLEAR_COOLDOWN_MS)
    this.maxRecoveryAttempts = Math.max(0, options.maxRecoveryAttempts ?? DEFAULT_MAX_RECOVERY_ATTEMPTS)
    this.recoveryBaseDelayMs = Math.max(0, options.recoveryBaseDelayMs ?? DEFAULT_RECOVERY_BASE_DELAY_MS)
    this.tabId = options.tabId ?? createTabId()

    const env = options.env ?? {}
    this.getVisibilityState =
      env.getVisibilityState ??
      (() => (typeof document !== 'undefined' ? document.visibilityState : 'visible'))
    this.hasDocumentFocus =
      env.hasDocumentFocus ??
      (() => (typeof document !== 'undefined' && typeof document.hasFocus === 'function' ? document.hasFocus() : true))
    this.isWebgl2Supported = env.isWebgl2Supported ?? defaultIsWebgl2Supported
    this.setTimer = env.setTimeout ?? ((fn, ms) => globalThis.setTimeout(fn, ms))
    this.clearTimer = env.clearTimeout ?? ((timer) => globalThis.clearTimeout(timer))
    this.scheduleAtlasClear =
      env.scheduleAtlasClear ?? ((fn) => defaultScheduleAtlasClear(fn, this.setTimer, this.clearTimer))
    this.now = env.now ?? (() => Date.now())

    if (!this.isWebgl2Supported()) {
      this.permanentlyUnsupported = true
    }

    const onVisibility = () => this.handleVisibilityChange()
    if (env.onVisibilityChange) {
      this.cleanupVisibility = env.onVisibilityChange(onVisibility)
    } else if (typeof document !== 'undefined') {
      document.addEventListener('visibilitychange', onVisibility)
      this.cleanupVisibility = () => document.removeEventListener('visibilitychange', onVisibility)
    }

    const onFocus = () => this.handleWindowFocus()
    if (env.onWindowFocus) {
      this.cleanupFocus = env.onWindowFocus(onFocus)
    } else if (typeof window !== 'undefined') {
      window.addEventListener('focus', onFocus)
      this.cleanupFocus = () => window.removeEventListener('focus', onFocus)
    }

    this.channel = env.createBroadcastChannel
      ? env.createBroadcastChannel(WEBGL_POOL_CHANNEL_NAME)
      : defaultBroadcastChannel(WEBGL_POOL_CHANNEL_NAME)
    this.channel?.addEventListener('message', this.handleChannelMessage)
  }

  getStats(): WebglPoolStats {
    return Object.freeze({
      maxActive: this.maxActive,
      activeCount: this.active.size,
      registeredCount: this.clients.size,
      evictionCount: this.evictionCount,
      contextLossCount: this.contextLossCount,
      explicitLoseContextCount: this.explicitLoseContextCount,
      atlasPageCount: this.atlasCanvases.size,
      atlasClearCount: this.atlasClearCount,
      permanentlyUnsupported: this.permanentlyUnsupported,
      suspendedForHidden: this.suspendedForHidden,
      yieldedToPeer: this.yieldedToPeer,
    })
  }

  isActive(id: string): boolean {
    return this.active.has(id)
  }

  isPermanentlyUnsupported(): boolean {
    return this.permanentlyUnsupported
  }

  getRecoveryAttempts(id: string): number {
    return this.recoveryAttempts.get(id) ?? 0
  }

  acquire(client: WebglPoolClient): boolean {
    if (this.destroyed) return false
    this.recordClientMru(client)
    if (!client.isEligible()) return false
    if (this.permanentlyUnsupported) return false

    if (this.suspendedForHidden || this.yieldedToPeer) {
      if (this.getVisibilityState() === 'visible' && this.hasDocumentFocus()) {
        this.suspendedForHidden = false
        this.yieldedToPeer = false
        this.clearHideTimer()
      } else {
        return false
      }
    }

    const existing = this.active.get(client.id)
    if (existing) {
      this.active.delete(client.id)
      this.active.set(client.id, existing)
      this.cancelRecoveryTimer(client.id)
      return true
    }

    if ((this.recoveryAttempts.get(client.id) ?? 0) > this.maxRecoveryAttempts) {
      return false
    }

    if (this.active.size >= this.maxActive) {
      const oldestId = this.active.keys().next().value
      if (oldestId !== undefined) {
        this.evictionCount++
        this.detachActive(oldestId, 'evict')
      }
    }

    let addon: WebglAddonLike
    try {
      addon = client.attachAddon()
    } catch (error) {
      if (this.totalAttached === 0 && (looksPermanentlyUnsupported(error) || !this.isWebgl2Supported())) {
        this.permanentlyUnsupported = true
      } else if (this.totalAttached === 0) {
        // First-ever WebGL creation failed even with an empty pool; treat as unsupported
        // hardware/browser environment rather than retrying indefinitely.
        this.permanentlyUnsupported = true
      } else {
        this.handleTransientFailure(client)
      }
      return false
    }

    const entry: ActiveEntry = { client, addon, disposables: [] }
    entry.disposables.push(
      addon.onContextLoss(() => {
        this.handleContextLoss(client.id, entry)
      }),
    )
    if (typeof addon.onAddTextureAtlasCanvas === 'function') {
      entry.disposables.push(
        addon.onAddTextureAtlasCanvas((canvas) => {
          if (this.active.get(client.id) !== entry) return
          this.atlasCanvases.add(canvas)
          if (this.atlasCanvases.size >= this.atlasHighWaterPages) {
            this.requestAtlasClear()
          }
        }),
      )
    }
    if (typeof addon.onRemoveTextureAtlasCanvas === 'function') {
      entry.disposables.push(
        addon.onRemoveTextureAtlasCanvas((canvas) => {
          this.atlasCanvases.delete(canvas)
        }),
      )
    }

    this.active.set(client.id, entry)
    this.totalAttached++
    this.cancelRecoveryTimer(client.id)
    this.broadcastClaim()
    client.onAttached?.(addon)
    return true
  }

  /** Refreshes LRU recency, resets context-loss recovery budget, and re-acquires if eligible. */
  touch(id: string): boolean {
    if (this.destroyed) return false
    const client = this.clients.get(id)
    if (!client) return false
    this.recordClientMru(client)
    this.resetRecovery(id)

    if (this.yieldedToPeer && this.getVisibilityState() === 'visible') {
      this.yieldedToPeer = false
      this.restoreEligible()
    }

    if (this.active.has(id)) {
      const entry = this.active.get(id)!
      this.active.delete(id)
      this.active.set(id, entry)
      return true
    }
    return this.acquire(client)
  }

  resetRecovery(id: string): void {
    this.recoveryAttempts.delete(id)
    this.cancelRecoveryTimer(id)
  }

  release(id: string, reason: WebglDetachReason = 'release'): void {
    this.cancelRecoveryTimer(id)
    this.detachActive(id, reason)
  }

  unregister(id: string): void {
    this.cancelRecoveryTimer(id)
    this.recoveryAttempts.delete(id)
    this.detachActive(id, 'release')
    this.clients.delete(id)
  }

  clearTextureAtlas(id?: string): void {
    if (id !== undefined) {
      const entry = this.active.get(id)
      if (!entry) return
      try {
        entry.addon.clearTextureAtlas()
      } catch {
        // Ignore errors if renderer is already tearing down.
      }
      if (this.active.size <= 1) this.atlasCanvases.clear()
      return
    }
    this.flushAtlasAll()
  }

  destroy(): void {
    if (this.destroyed) return
    this.destroyed = true
    this.clearHideTimer()
    this.cancelPendingAtlasClear()
    for (const timer of this.recoveryTimers.values()) this.clearTimer(timer)
    this.recoveryTimers.clear()
    for (const id of [...this.active.keys()]) {
      this.detachActive(id, 'release')
    }
    this.clients.clear()
    this.recoveryAttempts.clear()
    this.atlasCanvases.clear()
    this.cleanupVisibility?.()
    this.cleanupVisibility = undefined
    this.cleanupFocus?.()
    this.cleanupFocus = undefined
    if (this.channel) {
      this.channel.removeEventListener('message', this.handleChannelMessage)
      try {
        this.channel.close()
      } catch {
        // Ignore channel close failures.
      }
      this.channel = null
    }
  }

  private recordClientMru(client: WebglPoolClient) {
    this.clients.delete(client.id)
    this.clients.set(client.id, client)
  }

  private detachActive(id: string, reason: WebglDetachReason) {
    const entry = this.active.get(id)
    if (!entry) return
    this.active.delete(id)

    for (const disposable of entry.disposables) {
      try {
        disposable.dispose()
      } catch {
        // Continue cleanup even if a listener disposal fails.
      }
    }

    // Grab WebGL2 contexts before addon.dispose() removes canvases from the DOM,
    // then force-release the browser GPU slot immediately after xterm cleans up.
    const contexts = collectWebgl2Contexts(entry.client.getCanvases())
    try {
      entry.addon.dispose()
    } finally {
      for (const gl of contexts) {
        try {
          if (!gl.isContextLost?.()) {
            const ext = gl.getExtension?.('WEBGL_lose_context')
            if (ext && typeof ext.loseContext === 'function') {
              ext.loseContext()
              this.explicitLoseContextCount++
            }
          }
        } catch {
          // Ignore browser teardown races.
        }
      }
    }

    if (this.active.size === 0) {
      this.atlasCanvases.clear()
      this.cancelPendingAtlasClear()
    }
    entry.client.onDetached?.(reason)
  }

  private handleContextLoss(id: string, entry: ActiveEntry) {
    if (this.destroyed || this.active.get(id) !== entry) return
    this.contextLossCount++
    this.detachActive(id, 'context-loss')
    this.handleTransientFailure(entry.client)
  }

  private handleTransientFailure(client: WebglPoolClient) {
    const nextAttempt = (this.recoveryAttempts.get(client.id) ?? 0) + 1
    this.recoveryAttempts.set(client.id, nextAttempt)
    if (nextAttempt > this.maxRecoveryAttempts) return
    if (!this.clients.has(client.id) || !client.isEligible()) return
    if (this.suspendedForHidden || this.yieldedToPeer) return

    this.cancelRecoveryTimer(client.id)
    const delay = this.recoveryBaseDelayMs * 2 ** (nextAttempt - 1)
    const timer = this.setTimer(() => {
      this.recoveryTimers.delete(client.id)
      if (this.destroyed || this.suspendedForHidden || this.yieldedToPeer) return
      const registered = this.clients.get(client.id)
      if (!registered || !registered.isEligible() || this.active.has(client.id)) return
      this.acquire(registered)
    }, delay)
    this.recoveryTimers.set(client.id, timer)
  }

  private cancelRecoveryTimer(id: string) {
    const timer = this.recoveryTimers.get(id)
    if (timer === undefined) return
    this.clearTimer(timer)
    this.recoveryTimers.delete(id)
  }

  private handleVisibilityChange() {
    if (this.destroyed) return
    const state = this.getVisibilityState()
    if (state === 'hidden') {
      this.clearHideTimer()
      this.hideTimer = this.setTimer(() => {
        this.hideTimer = null
        if (this.destroyed || this.getVisibilityState() !== 'hidden') return
        this.suspendedForHidden = true
        this.releaseAllActive('hidden')
      }, this.hideReleaseDelayMs)
      return
    }

    this.clearHideTimer()
    if (this.suspendedForHidden || this.yieldedToPeer) {
      this.suspendedForHidden = false
      this.yieldedToPeer = false
      this.broadcastClaim()
      this.restoreEligible()
    }
  }

  private handleWindowFocus() {
    if (this.destroyed) return
    if (this.yieldedToPeer && this.getVisibilityState() === 'visible') {
      this.yieldedToPeer = false
      this.broadcastClaim()
      this.restoreEligible()
    }
  }

  private handleChannelMessage = (event: { data: unknown }) => {
    if (this.destroyed) return
    const data = event.data as Partial<PeerMessage> | null | undefined
    if (!data || data.type !== 'claim' || typeof data.tabId !== 'string') return
    if (data.tabId === this.tabId) return
    if (this.getVisibilityState() !== 'visible' || !this.hasDocumentFocus()) {
      this.clearHideTimer()
      this.yieldedToPeer = true
      this.releaseAllActive('peer')
    }
  }

  private broadcastClaim() {
    if (!this.channel || this.getVisibilityState() !== 'visible') return
    try {
      const message: PeerMessage = { type: 'claim', tabId: this.tabId, at: this.now() }
      this.channel.postMessage(message)
    } catch {
      // Ignore closed channel or serialization errors.
    }
  }

  private releaseAllActive(reason: WebglDetachReason) {
    for (const timer of this.recoveryTimers.values()) this.clearTimer(timer)
    this.recoveryTimers.clear()
    for (const id of [...this.active.keys()]) {
      this.detachActive(id, reason)
    }
  }

  private restoreEligible() {
    if (this.destroyed || this.permanentlyUnsupported) return
    const eligible = [...this.clients.values()].filter((client) => client.isEligible())
    // Re-attach the most recently used eligible terminals up to maxActive so
    // LRU order stays intact after returning from a hidden page.
    const toRestore = eligible.slice(-this.maxActive)
    for (const client of toRestore) {
      this.acquire(client)
    }
  }

  private requestAtlasClear() {
    if (this.destroyed || this.cancelAtlasClear) return
    const elapsed = this.now() - this.lastAtlasClearAt
    if (elapsed < this.atlasClearCooldownMs) return
    this.cancelAtlasClear = this.scheduleAtlasClear(() => {
      this.cancelAtlasClear = null
      if (this.destroyed || this.active.size === 0) return
      if (this.atlasCanvases.size < this.atlasHighWaterPages) return
      this.flushAtlasAll()
    })
  }

  private flushAtlasAll() {
    this.cancelPendingAtlasClear()
    if (this.active.size === 0) {
      this.atlasCanvases.clear()
      return
    }
    for (const entry of this.active.values()) {
      try {
        entry.addon.clearTextureAtlas()
      } catch {
        // Ignore teardown races on individual addons.
      }
    }
    this.atlasCanvases.clear()
    this.lastAtlasClearAt = this.now()
    this.atlasClearCount++
  }

  private cancelPendingAtlasClear() {
    if (!this.cancelAtlasClear) return
    this.cancelAtlasClear()
    this.cancelAtlasClear = null
  }

  private clearHideTimer() {
    if (this.hideTimer === null) return
    this.clearTimer(this.hideTimer)
    this.hideTimer = null
  }
}

let defaultPool: WebglPool | null = null

export function getWebglPool(): WebglPool {
  if (!defaultPool) {
    defaultPool = new WebglPool()
    if (typeof window !== 'undefined') {
      try {
        Object.defineProperty(window, '__sshwWebglStats', {
          get: () => defaultPool?.getStats(),
          configurable: true,
        })
      } catch {
        // Ignore non-configurable global environments.
      }
    }
  }
  return defaultPool
}

export function getWebglPoolStats(): WebglPoolStats {
  return getWebglPool().getStats()
}
