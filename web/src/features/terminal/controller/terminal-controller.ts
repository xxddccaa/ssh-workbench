import { Terminal } from '@xterm/xterm'
import { FitAddon } from '@xterm/addon-fit'
import { SearchAddon } from '@xterm/addon-search'
import { Unicode11Addon } from '@xterm/addon-unicode11'
import { WebLinksAddon } from '@xterm/addon-web-links'
import { WebglAddon } from '@xterm/addon-webgl'
import { getWebglPool, type WebglPool, type WebglPoolClient } from './webgl-pool'
import {
  binaryInput,
  inputFrames,
  isComposing,
  parseOsc52,
  reportedDirectory,
  serverFrame,
} from '../../../shared/protocol/terminal'
import {
  detectBufferLinks,
  parseFileOsc8,
  type PathTarget,
} from '../../../shared/lib/terminal-paths'

export type TerminalStatus = 'connecting' | 'connected' | 'reconnecting' | 'exited' | 'disconnected'

export interface TerminalOptions {
  fontSize: number
  scrollback: number
  cursorStyle: 'bar' | 'block' | 'underline'
  macOptionIsMeta?: boolean
  metaCSendsInterrupt?: boolean
}

export interface ExitState {
  code?: number
  signal?: string
}

const MAX_WRITE_BATCH = 128 * 1024
const ACK_COALESCE_THRESHOLD = 32 * 1024
const REJECTED_CLOSE_CODES = new Set([1002, 1008, 4001])
const REJECTED_CLOSE_REASON =
  /\b(?:session|terminal)\s+(?:not\s+found|missing|unknown|gone)\b|\bprotocol\s+(?:error|rejected|mismatch|violation)\b/i

function isRejectedClose(event: Pick<CloseEvent, 'code' | 'reason'>): boolean {
  if (REJECTED_CLOSE_CODES.has(event.code)) return true
  return typeof event.reason === 'string' && REJECTED_CLOSE_REASON.test(event.reason)
}

const darkTheme = {
  background: '#101419',
  foreground: '#d5dce5',
  cursor: '#83d8b7',
  selectionBackground: '#264f49',
  black: '#28303b',
  red: '#ef8888',
  green: '#9bd6ad',
  yellow: '#e4c88c',
  blue: '#8bb8ef',
  magenta: '#b6a0d9',
  cyan: '#82c9d0',
  white: '#d5dce5',
  brightBlack: '#748297',
  brightRed: '#ffb3b3',
  brightGreen: '#b4f0bd',
  brightYellow: '#f7dfae',
  brightBlue: '#b2d3ff',
  brightMagenta: '#d4baff',
  brightCyan: '#a4e5e9',
  brightWhite: '#f5f7fb',
}
const lightTheme = {
  ...darkTheme,
  background: '#fafbfc',
  foreground: '#263341',
  cursor: '#19775b',
  selectionBackground: '#cbeadf',
  black: '#35404c',
  white: '#536174',
  brightWhite: '#293443',
}

function openLink(value: string) {
  try {
    const target = new URL(value)
    if (target.protocol === 'https:' || target.protocol === 'http:')
      window.open(target.href, '_blank', 'noopener,noreferrer')
  } catch {
    return
  }
}

export class TerminalController {
  readonly terminal: Terminal
  private readonly fit = new FitAddon()
  private readonly search = new SearchAddon()
  private readonly surface = document.createElement('div')
  private readonly listeners = new Set<() => void>()
  private readonly encoder = new TextEncoder()
  private socket: WebSocket | null = null
  private readonly webglPool: WebglPool
  private readonly webglClient: WebglPoolClient
  private mounted = false
  private renderingSuspended = false
  private pendingForceRefresh = false
  private lastDpr = typeof window !== 'undefined' ? window.devicePixelRatio || 1 : 1
  private dprMediaQuery?: MediaQueryList
  private fontsListenerAttached = false
  private resizeObserver?: ResizeObserver
  private resizeTimer = 0
  private resizeFrame = 0
  private repaintFrame = 0
  private lastSentRows = 0
  private lastSentCols = 0
  private retryTimer = 0
  private retryCount = 0
  private generation = 0
  private appliedOffset = 0n
  private writtenOffset = 0n
  private queuedOffset = 0n
  private ackedOffset = 0n
  private pendingWrites = 0
  private writeInFlight = false
  private outputQueue: Uint8Array[] = []
  private flushTimer = 0
  private flushFrame = 0
  private snapshotTimer = 0
  private restoring = false
  private resumeOnConnect: boolean
  private awaitingSnapshot = false
  private helloReceived = false
  private everConnected = false
  private helloRows = 0
  private helloCols = 0
  private suppressResizeSend = false
  private opened = false
  private disposed = false
  private hoverTooltip?: HTMLDivElement
  private status: TerminalStatus = 'connecting'
  private exit: ExitState = {}
  private lastInputNotice = 0
  private lastDisconnectAt = 0
  private remoteEnded = false
  private autoReattachBlocked = false
  private protocolRejected = false
  private metaCSendsInterrupt: boolean

  constructor(
    readonly id: string,
    readonly hostname: string,
    private callbacks: {
      directory: (path: string) => void
      notice: (message: string) => void
      shortcut: (event: KeyboardEvent) => boolean
      focused?: () => void
      openPath?: (target: PathTarget) => void
      commandSubmitted?: () => void
    },
    theme: 'dark' | 'light',
    options: TerminalOptions,
    resume = false,
    webglPool: WebglPool = getWebglPool(),
  ) {
    this.resumeOnConnect = resume
    this.metaCSendsInterrupt = options.metaCSendsInterrupt ?? false
    this.webglPool = webglPool
    this.webglClient = {
      id: this.id,
      isEligible: () => !this.disposed && this.opened && this.mounted && !this.renderingSuspended,
      attachAddon: () => {
        const addon = new WebglAddon()
        this.terminal.loadAddon(addon)
        return addon
      },
      getCanvases: () => this.surface.querySelectorAll('canvas'),
      onAttached: () => {
        this.alignCanvasPixels()
        if (this.terminal.rows > 0) {
          this.terminal.refresh(0, this.terminal.rows - 1)
        }
        this.scheduleVisibleRepaint()
      },
      onDetached: () => {
        if (!this.disposed && this.opened && this.mounted && !this.renderingSuspended) {
          if (this.terminal.rows > 0) {
            this.terminal.refresh(0, this.terminal.rows - 1)
          }
          this.scheduleVisibleRepaint()
        }
      },
    }
    this.surface.className = 'terminal-surface'
    this.terminal = new Terminal({
      allowProposedApi: true,
      fontFamily:
        '"JetBrainsMono Nerd Font", "MesloLGS NF", "Hack Nerd Font", "FiraCode Nerd Font", Menlo, Monaco, "SF Mono", Consolas, "DejaVu Sans Mono", "Liberation Mono", "PingFang SC", "Noto Sans Mono CJK SC", monospace',
      fontSize: options.fontSize,
      lineHeight: 1.0,
      customGlyphs: true,
      // Disable horizontal squashing of wide CJK / Nerd Font glyphs so WebGL
      // renders them at native crispness instead of subpixel-blurred scaling.
      rescaleOverlappingGlyphs: false,
      macOptionIsMeta: options.macOptionIsMeta ?? true,
      macOptionClickForcesSelection: true,
      cursorBlink: !window.matchMedia('(prefers-reduced-motion: reduce)').matches,
      cursorStyle: options.cursorStyle,
      scrollback: options.scrollback,
      theme: theme === 'dark' ? darkTheme : lightTheme,
      rightClickSelectsWord: true,
      linkHandler: {
        activate: (event, value) => {
          const fileTarget = parseFileOsc8(value)
          if (fileTarget && this.callbacks.openPath) {
            if (event.metaKey || event.ctrlKey) this.callbacks.openPath(fileTarget)
            return
          }
          openLink(value)
        },
        allowNonHttpProtocols: true,
      },
    })
    this.terminal.loadAddon(this.fit)
    this.terminal.loadAddon(this.search)
    this.terminal.loadAddon(new Unicode11Addon())
    this.terminal.unicode.activeVersion = '11'
    this.terminal.loadAddon(new WebLinksAddon((_event, value) => openLink(value)))
    this.terminal.registerLinkProvider({
      provideLinks: (bufferLineNumber, callback) => {
        if (!this.callbacks.openPath) {
          callback(undefined)
          return
        }
        const buffer = this.terminal.buffer.active
        const found = detectBufferLinks(
          (index) => buffer.getLine(index),
          buffer.length,
          bufferLineNumber,
        )
        if (found.length === 0) {
          callback(undefined)
          return
        }
        const isApple = /Mac|iPhone|iPad/.test(navigator.platform)
        const hint = isApple ? '⌘+点击 预览' : 'Ctrl+点击 预览'
        callback(
          found.map((link) => ({
            range: link.range,
            text: link.alt ?? link.path,
            decorations: { pointerCursor: true, underline: true },
            activate: (event) => {
              if (!event.metaKey && !event.ctrlKey) return
              this.hideHoverTooltip()
              this.callbacks.openPath?.({
                path: link.path,
                alt: link.alt,
                line: link.line,
                col: link.col,
              })
            },
            hover: (event) => {
              this.showHoverTooltip(event, `${hint}：${link.alt ?? link.path}`)
            },
            leave: () => {
              this.hideHoverTooltip()
            },
          })),
        )
      },
    })
    this.terminal.parser.registerOscHandler(7, (data) => {
      const directory = reportedDirectory(data, this.hostname)
      if (directory) this.callbacks.directory(directory)
      return true
    })
    this.terminal.parser.registerOscHandler(52, (data) => {
      if (this.restoring) return true
      const text = parseOsc52(data)
      if (text !== null) void this.writeClipboard(text)
      return true
    })
    this.terminal.onData((data) => {
      this.send(this.encoder.encode(data))
    })
    this.terminal.onBinary((data) => this.send(binaryInput(data)))
    this.terminal.onResize(({ rows, cols }) => this.sendResize(rows, cols))
    this.terminal.attachCustomKeyEventHandler((event) => {
      if (isComposing(event) || event.type !== 'keydown') return true
      // Application shortcuts are handled by the workbench; keep them out of
      // the shell so one key press does not also type into the terminal.
      if (this.callbacks.shortcut(event)) return false
      const key = event.key.toLowerCase()
      const isApple = /Mac|iPhone|iPad/.test(navigator.platform)
      if (
        !isApple &&
        event.ctrlKey &&
        !event.metaKey &&
        !event.shiftKey &&
        !event.altKey &&
        key === 'c' &&
        this.terminal.hasSelection()
      ) {
        event.preventDefault()
        void this.copySelection()
        return false
      }
      if ((event.metaKey || (event.ctrlKey && event.shiftKey)) && key === 'c') {
        if (this.terminal.hasSelection()) {
          event.preventDefault()
          void this.copySelection()
        } else if (
          this.metaCSendsInterrupt &&
          event.metaKey &&
          !event.ctrlKey &&
          !event.shiftKey &&
          !event.altKey
        ) {
          event.preventDefault()
          this.send(new Uint8Array([3]))
        }
        return false
      }
      return true
    })
    this.surface.addEventListener(
      'copy',
      (event) => {
        if (!this.terminal.hasSelection()) return
        event.preventDefault()
        event.clipboardData?.setData('text/plain', this.terminal.getSelection())
      },
      true,
    )
    this.surface.addEventListener(
      'paste',
      (event) => {
        const text = event.clipboardData?.getData('text/plain')
        if (text !== undefined) {
          event.preventDefault()
          event.stopImmediatePropagation()
          this.paste(text)
        }
      },
      true,
    )
    document.addEventListener('visibilitychange', this.onVisibilityChange)
    window.addEventListener('focus', this.onWindowFocus)
    window.addEventListener('pageshow', this.onPageShow)
    window.addEventListener('online', this.onOnline)
  }

  /** Called by the workbench when the pane gains focus. */
  private trackFocus = () => {
    this.touchWebgl()
    this.callbacks.focused?.()
  }

  /**
   * When a tab moves to the background while an rAF flush is pending, the
   * browser suspends rAF indefinitely. Switch immediately to setTimeout so
   * output keeps draining and ACKs keep flowing without stalling the PTY.
   * When returning to visibility after laptop sleep/network drop, attempt one
   * seamless VT snapshot re-attach if the session disconnected.
   */
  private onVisibilityChange = () => {
    if (this.disposed) return
    if (document.visibilityState !== 'visible') {
      if (this.flushFrame !== 0) {
        cancelAnimationFrame(this.flushFrame)
        this.flushFrame = 0
        this.scheduleFlush(this.generation)
      }
      return
    }
    if (this.opened && this.mounted && !this.renderingSuspended) {
      this.scheduleVisibleRepaint()
    }
    if (this.canAutoReattach() && Date.now() - this.lastDisconnectAt >= 3000) {
      this.reattach(false)
    }
  }

  private onWindowFocus = () => {
    if (this.disposed || document.visibilityState !== 'visible') return
    if (this.opened && this.mounted && !this.renderingSuspended) {
      this.scheduleVisibleRepaint()
    }
  }

  private onPageShow = () => {
    if (this.disposed || document.visibilityState !== 'visible') return
    if (this.opened && this.mounted && !this.renderingSuspended) {
      this.scheduleVisibleRepaint()
    }
  }

  private scheduleVisibleRepaint() {
    if (this.disposed || !this.opened || !this.mounted || this.renderingSuspended) return
    if (this.repaintFrame !== 0) {
      cancelAnimationFrame(this.repaintFrame)
      this.repaintFrame = 0
    }
    this.repaintFrame = requestAnimationFrame(() => {
      this.repaintFrame = 0
      if (
        this.disposed ||
        !this.opened ||
        !this.mounted ||
        this.renderingSuspended ||
        document.visibilityState !== 'visible'
      ) {
        return
      }
      const currentDpr = typeof window !== 'undefined' ? window.devicePixelRatio || 1 : 1
      if (currentDpr !== this.lastDpr) {
        this.fitNow(true)
        return
      }
      this.alignCanvasPixels()
      if (this.terminal.rows > 0) {
        this.terminal.refresh(0, this.terminal.rows - 1)
      }
    })
  }

  private onOnline = () => {
    if (this.canAutoReattach()) {
      this.reattach(false)
    }
  }

  private canAutoReattach() {
    return (
      !this.disposed &&
      this.status === 'disconnected' &&
      !this.remoteEnded &&
      !this.protocolRejected &&
      !this.autoReattachBlocked
    )
  }

  isRemoteEnded = () => this.remoteEnded

  /**
   * Attempts to re-attach to the still-running backend terminal via VT snapshot
   * without spawning a new remote shell (useful after laptop sleep or network recovery).
   */
  reattach(manual = true) {
    if (
      this.disposed ||
      this.remoteEnded ||
      this.status === 'exited' ||
      this.status === 'connected'
    )
      return
    if (!manual && !this.canAutoReattach()) return
    if (manual) {
      this.autoReattachBlocked = false
      this.protocolRejected = false
    }
    clearTimeout(this.retryTimer)
    this.retryTimer = 0
    this.retryCount = 0
    this.resumeOnConnect = true
    this.setStatus('reconnecting')
    this.connect()
  }

  subscribe = (listener: () => void) => {
    this.listeners.add(listener)
    return () => {
      this.listeners.delete(listener)
    }
  }
  snapshot = () => this.status
  exitState = () => this.exit

  private setStatus(status: TerminalStatus) {
    if (this.status === status) return
    this.status = status
    for (const listener of this.listeners) listener()
  }

  private attachWebgl(resetRecovery = false) {
    if (this.disposed || !this.opened || !this.mounted || this.renderingSuspended) return
    if (resetRecovery) this.webglPool.resetRecovery(this.id)
    this.webglPool.acquire(this.webglClient)
  }

  private detachWebgl() {
    this.webglPool.release(this.id, 'release')
  }

  touchWebgl() {
    if (this.disposed || !this.opened || !this.mounted || this.renderingSuspended) return
    this.webglPool.touch(this.id)
  }

  /** Releases WebGL GPU resources without closing the WebSocket or backend PTY. */
  suspendRendering() {
    if (this.disposed || this.renderingSuspended) return
    this.renderingSuspended = true
    this.detachWebgl()
  }

  /** Restores WebGL rendering and forces a metric/atlas refresh after being hidden. */
  resumeRendering() {
    if (this.disposed || !this.renderingSuspended) return
    this.renderingSuspended = false
    this.pendingForceRefresh = true
    if (this.opened && this.mounted) {
      this.attachWebgl(true)
      this.refreshRenderMetrics(true)
    }
  }

  /**
   * Starts the WebSocket connection without requiring a visible DOM mount so
   * background broadcast targets woken from hibernation become ready to receive input.
   */
  ensureConnected() {
    if (this.disposed || this.generation > 0) return
    this.connect()
  }

  private onDprChange = () => {
    if (this.disposed) return
    this.pendingForceRefresh = true
    this.watchDpr()
    this.refreshRenderMetrics(true)
  }

  private watchDpr() {
    this.unwatchDpr()
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return
    const dpr = window.devicePixelRatio || 1
    this.lastDpr = dpr
    const query = window.matchMedia(`(resolution: ${dpr}dppx)`)
    this.dprMediaQuery = query
    if (typeof query.addEventListener === 'function') {
      query.addEventListener('change', this.onDprChange, { once: true })
    } else if (typeof query.addListener === 'function') {
      query.addListener(this.onDprChange)
    }
  }

  private unwatchDpr() {
    const query = this.dprMediaQuery
    if (!query) return
    this.dprMediaQuery = undefined
    if (typeof query.removeEventListener === 'function') {
      query.removeEventListener('change', this.onDprChange)
    } else if (typeof query.removeListener === 'function') {
      query.removeListener(this.onDprChange)
    }
  }

  private onFontsLoaded = () => {
    if (this.disposed) return
    this.pendingForceRefresh = true
    this.refreshRenderMetrics(true)
  }

  private watchFonts() {
    const fonts = typeof document !== 'undefined' ? document.fonts : undefined
    if (!fonts) return
    void fonts.ready.then(() => {
      if (this.disposed) return
      this.pendingForceRefresh = true
      this.refreshRenderMetrics(true)
    })
    if (!this.fontsListenerAttached && typeof fonts.addEventListener === 'function') {
      fonts.addEventListener('loadingdone', this.onFontsLoaded)
      this.fontsListenerAttached = true
    }
  }

  mount(container: HTMLElement) {
    if (this.disposed) return
    this.mounted = true
    container.append(this.surface)
    if (!this.opened) {
      this.terminal.open(this.surface)
      this.opened = true
      this.terminal.textarea?.addEventListener('focus', this.trackFocus)
      this.watchDpr()
      this.watchFonts()
      this.ensureConnected()
    } else {
      this.watchDpr()
    }
    if (!this.renderingSuspended) {
      this.attachWebgl(true)
    }
    this.resizeObserver?.disconnect()
    this.resizeObserver = new ResizeObserver(() => this.resize(false))
    this.resizeObserver.observe(container)
    this.resize(true)
  }

  unmount() {
    this.mounted = false
    if (this.repaintFrame !== 0) {
      cancelAnimationFrame(this.repaintFrame)
      this.repaintFrame = 0
    }
    this.hideHoverTooltip()
    this.unwatchDpr()
    this.resizeObserver?.disconnect()
    this.detachWebgl()
    this.surface.remove()
  }

  private showHoverTooltip(event: MouseEvent, text: string) {
    if (!this.hoverTooltip) {
      const tip = document.createElement('div')
      tip.className = 'xterm-hover terminal-path-hover'
      this.hoverTooltip = tip
    }
    const tip = this.hoverTooltip
    tip.textContent = text
    if (!tip.parentElement) this.surface.append(tip)
    const rect = this.surface.getBoundingClientRect()
    const x = Math.min(Math.max(8, event.clientX - rect.left + 10), Math.max(8, rect.width - 280))
    const y = Math.min(Math.max(8, event.clientY - rect.top + 18), Math.max(8, rect.height - 32))
    tip.style.left = `${x}px`
    tip.style.top = `${y}px`
  }

  private hideHoverTooltip() {
    this.hoverTooltip?.remove()
  }

  resize(immediate = true) {
    clearTimeout(this.resizeTimer)
    cancelAnimationFrame(this.resizeFrame)
    const run = () => {
      this.resizeFrame = requestAnimationFrame(() => this.fitNow(false))
    }
    if (immediate) run()
    else this.resizeTimer = window.setTimeout(run, 100)
  }

  private refreshRenderMetrics(forceClearAtlas = false) {
    if (forceClearAtlas) this.pendingForceRefresh = true
    if (this.disposed || !this.opened || !this.mounted || this.renderingSuspended) return
    clearTimeout(this.resizeTimer)
    cancelAnimationFrame(this.resizeFrame)
    this.resizeFrame = requestAnimationFrame(() => this.fitNow(false))
  }

  private alignCanvasPixels() {
    const dpr = typeof window !== 'undefined' ? window.devicePixelRatio || 1 : 1
    if (!Number.isFinite(dpr) || dpr <= 0) return
    for (const canvas of this.surface.querySelectorAll('canvas')) {
      if (canvas.width <= 0 || canvas.height <= 0) continue
      const expectedWidth = canvas.width / dpr
      const expectedHeight = canvas.height / dpr
      const currentWidth = Number.parseFloat(canvas.style.width)
      const currentHeight = Number.parseFloat(canvas.style.height)
      if (!Number.isFinite(currentWidth) || Math.abs(currentWidth - expectedWidth) > 0.01) {
        canvas.style.width = `${expectedWidth}px`
      }
      if (!Number.isFinite(currentHeight) || Math.abs(currentHeight - expectedHeight) > 0.01) {
        canvas.style.height = `${expectedHeight}px`
      }
    }
  }

  private forceRendererRefresh() {
    // Re-measure font/DPR metrics inside xterm even when rows and cols stay
    // unchanged, preventing a stale DPR canvas or blurry texture atlas.
    const core = (
      this.terminal as unknown as {
        _core?: { _renderService?: { handleDevicePixelRatioChange?: () => void } }
      }
    )._core
    try {
      core?._renderService?.handleDevicePixelRatioChange?.()
    } catch {
      // Fall through to public atlas/refresh APIs.
    }
    if (this.webglPool.isActive(this.id)) {
      this.webglPool.clearTextureAtlas(this.id)
    } else {
      this.terminal.clearTextureAtlas()
    }
    if (this.terminal.rows > 0) {
      this.terminal.refresh(0, this.terminal.rows - 1)
    }
  }

  private fitNow(forceRefresh = false) {
    if (forceRefresh) this.pendingForceRefresh = true
    if (
      this.disposed ||
      this.restoring ||
      this.awaitingSnapshot ||
      this.renderingSuspended ||
      this.surface.clientWidth < 40 ||
      this.surface.clientHeight < 30
    )
      return
    const currentDpr = typeof window !== 'undefined' ? window.devicePixelRatio || 1 : 1
    if (currentDpr !== this.lastDpr) {
      this.lastDpr = currentDpr
      this.watchDpr()
      this.pendingForceRefresh = true
    }
    const prevCols = this.terminal.cols
    const prevRows = this.terminal.rows
    const shouldForceRefresh = this.pendingForceRefresh
    if (shouldForceRefresh) {
      // Clear only after passing all early-return guards so concurrent resize(),
      // snapshot restoration, or suspension cannot drop a pending refresh.
      this.pendingForceRefresh = false
      this.forceRendererRefresh()
    }
    this.fit.fit()
    if (
      shouldForceRefresh &&
      this.terminal.cols === prevCols &&
      this.terminal.rows === prevRows &&
      this.terminal.rows > 0
    ) {
      this.terminal.refresh(0, this.terminal.rows - 1)
    }
    this.alignCanvasPixels()
  }

  private sendResize(rows: number, cols: number) {
    if (this.suppressResizeSend) return
    if (this.socket?.readyState !== WebSocket.OPEN) return
    if (rows === this.lastSentRows && cols === this.lastSentCols) return
    this.lastSentRows = rows
    this.lastSentCols = cols
    this.control({ type: 'resize', rows, cols })
  }

  focus() {
    if (this.disposed) return
    this.touchWebgl()
    this.terminal.focus()
  }
  setTheme(theme: 'dark' | 'light') {
    this.terminal.options.theme = theme === 'dark' ? darkTheme : lightTheme
  }
  setOptions(options: TerminalOptions) {
    const current = this.terminal.options
    if (current.fontSize !== options.fontSize) current.fontSize = options.fontSize
    if (current.scrollback !== options.scrollback) current.scrollback = options.scrollback
    if (current.cursorStyle !== options.cursorStyle) current.cursorStyle = options.cursorStyle
    const macMeta = options.macOptionIsMeta ?? true
    if (current.macOptionIsMeta !== macMeta) current.macOptionIsMeta = macMeta
    this.metaCSendsInterrupt = options.metaCSendsInterrupt ?? false
    this.resize()
  }

  /** True when input typed now would reach the remote shell. */
  ready() {
    return (
      !this.disposed && this.socket?.readyState === WebSocket.OPEN && this.status === 'connected'
    )
  }

  /**
   * Sends text as if pasted, without the multi-line confirmation, for
   * explicit snippet and broadcast actions the user already confirmed.
   * Returns false when nothing was sent; it never queues or retries.
   */
  sendText(text: string): boolean {
    if (!this.ready()) return false
    const bytes = this.encoder.encode(text)
    if (bytes.length + (this.socket?.bufferedAmount ?? 0) > 1024 * 1024) return false
    for (const frame of inputFrames(bytes)) this.socket?.send(frame)
    this.notifyIfCommandSubmitted(bytes)
    return true
  }
  searchText(text: string, backwards = false) {
    if (!text) {
      this.search.clearDecorations()
      return
    }
    if (backwards) this.search.findPrevious(text)
    else this.search.findNext(text)
  }

  async copySelection() {
    await this.writeClipboard(this.terminal.getSelection())
  }

  private async writeClipboard(text: string) {
    if (navigator.clipboard?.writeText) {
      try {
        await navigator.clipboard.writeText(text)
        return
      } catch {
        // Fall through to execCommand fallback (e.g. non-secure HTTP or denied async write).
      }
    }
    try {
      const active = document.activeElement instanceof HTMLElement ? document.activeElement : null
      const helper = document.createElement('textarea')
      helper.value = text
      helper.setAttribute('readonly', '')
      helper.style.position = 'fixed'
      helper.style.left = '-9999px'
      helper.style.top = '0'
      document.body.append(helper)
      helper.select()
      const copied = document.execCommand('copy')
      helper.remove()
      active?.focus({ preventScroll: true })
      if (copied) return
    } catch {
      // Surface notice below.
    }
    this.callbacks.notice('浏览器未授予剪贴板权限，请使用系统复制快捷键。')
  }

  paste(text: string) {
    if (
      !this.terminal.modes.bracketedPasteMode &&
      (text.includes('\n') || text.includes('\r')) &&
      !window.confirm('粘贴包含多行内容，可能立即执行多条命令。确认粘贴到当前主机？')
    )
      return
    this.terminal.paste(text)
    this.focus()
  }

  private notifyIfCommandSubmitted(bytes: Uint8Array) {
    if (bytes.includes(13) || bytes.includes(10)) {
      this.callbacks.commandSubmitted?.()
    }
  }

  private send(bytes: Uint8Array): boolean {
    if (this.socket?.readyState !== WebSocket.OPEN || this.status !== 'connected') {
      if (Date.now() - this.lastInputNotice > 3000) {
        this.lastInputNotice = Date.now()
        this.callbacks.notice('连接尚未就绪，本次输入未发送，也不会自动重放。')
      }
      return false
    }
    if (bytes.length + this.socket.bufferedAmount > 1024 * 1024) {
      this.callbacks.notice('输入缓冲已满或粘贴超过 1 MiB，请稍后分批输入。')
      return false
    }
    for (const frame of inputFrames(bytes)) this.socket.send(frame)
    this.notifyIfCommandSubmitted(bytes)
    return true
  }

  private control(message: object) {
    if (this.socket?.readyState === WebSocket.OPEN) this.socket.send(JSON.stringify(message))
  }

  private clearOutputQueue() {
    clearTimeout(this.flushTimer)
    this.flushTimer = 0
    cancelAnimationFrame(this.flushFrame)
    this.flushFrame = 0
    this.outputQueue = []
  }

  private scheduleFlush(generation: number) {
    if (
      this.disposed ||
      generation !== this.generation ||
      this.writeInFlight ||
      this.restoring ||
      this.outputQueue.length === 0 ||
      this.flushFrame !== 0 ||
      this.flushTimer !== 0
    ) {
      return
    }
    const run = () => {
      this.flushFrame = 0
      this.flushTimer = 0
      this.flushOutput(generation)
    }
    if (document.visibilityState === 'visible') {
      this.flushFrame = requestAnimationFrame(run)
    } else {
      this.flushTimer = window.setTimeout(run, 16)
    }
  }

  private takeBatch(maxBytes: number): Uint8Array {
    if (this.outputQueue.length === 0) return new Uint8Array(0)
    const first = this.outputQueue[0]
    if (first.length > maxBytes) {
      const head = first.subarray(0, maxBytes)
      this.outputQueue[0] = first.subarray(maxBytes)
      return head
    }
    if (this.outputQueue.length === 1 || first.length === maxBytes) {
      this.outputQueue.shift()
      return first
    }
    let total = 0
    let count = 0
    while (count < this.outputQueue.length && total + this.outputQueue[count].length <= maxBytes) {
      total += this.outputQueue[count].length
      count++
    }
    if (count === 1) {
      return this.outputQueue.shift()!
    }
    const merged = new Uint8Array(total)
    let cursor = 0
    for (let i = 0; i < count; i++) {
      const chunk = this.outputQueue[i]
      merged.set(chunk, cursor)
      cursor += chunk.length
    }
    this.outputQueue.splice(0, count)
    return merged
  }

  private flushOutput(generation: number) {
    if (
      this.disposed ||
      generation !== this.generation ||
      this.writeInFlight ||
      this.restoring ||
      this.outputQueue.length === 0
    ) {
      return
    }
    const batch = this.takeBatch(MAX_WRITE_BATCH)
    if (batch.length === 0) return
    const end = this.writtenOffset + BigInt(batch.length)
    this.writtenOffset = end
    this.writeInFlight = true
    this.pendingWrites++
    this.terminal.write(batch, () => {
      this.pendingWrites--
      this.writeInFlight = false
      if (end > this.appliedOffset) this.appliedOffset = end
      if (!this.disposed && generation === this.generation) {
        const shouldAck =
          this.outputQueue.length === 0 ||
          this.appliedOffset - this.ackedOffset >= BigInt(ACK_COALESCE_THRESHOLD)
        if (shouldAck && this.appliedOffset > this.ackedOffset) {
          this.ackedOffset = this.appliedOffset
          this.control({ type: 'ack', offset: this.appliedOffset.toString() })
        }
        if (this.outputQueue.length > 0) {
          this.scheduleFlush(generation)
        }
      }
    })
  }

  private writeSnapshotInChunks(
    bytes: Uint8Array,
    snapshotOffset: bigint,
    generation: number,
  ) {
    const finish = () => {
      this.restoring = false
      if (!this.disposed && generation === this.generation) {
        this.ackedOffset = snapshotOffset
        this.control({ type: 'ack', offset: snapshotOffset.toString() })
        this.fitNow()
        this.sendResize(this.terminal.rows, this.terminal.cols)
        if (this.outputQueue.length > 0) this.scheduleFlush(generation)
      }
    }
    if (bytes.length === 0) {
      this.pendingWrites++
      this.terminal.write(bytes, () => {
        this.pendingWrites--
        finish()
      })
      return
    }
    let pos = 0
    const writeNext = () => {
      if (this.disposed || generation !== this.generation) {
        this.restoring = false
        return
      }
      const nextPos = Math.min(pos + MAX_WRITE_BATCH, bytes.length)
      const slice = bytes.subarray(pos, nextPos)
      pos = nextPos
      this.pendingWrites++
      this.terminal.write(slice, () => {
        this.pendingWrites--
        if (this.disposed || generation !== this.generation) {
          this.restoring = false
          return
        }
        if (pos < bytes.length) {
          // Yield back to the event loop between snapshot chunks so input
          // and layout stay responsive on dense snapshots. Use a dedicated
          // timer so clearOutputQueue() can never cancel an active restore.
          this.snapshotTimer = window.setTimeout(() => {
            this.snapshotTimer = 0
            writeNext()
          }, 0)
        } else {
          finish()
        }
      })
    }
    writeNext()
  }

  private connect() {
    if (this.disposed) return
    if (this.outputQueue.length > 0 && !this.writeInFlight && !this.restoring) {
      // Drain any queued frames immediately in case a backgrounded tab paused rAF.
      clearTimeout(this.flushTimer)
      this.flushTimer = 0
      cancelAnimationFrame(this.flushFrame)
      this.flushFrame = 0
      this.flushOutput(this.generation)
    }
    if (this.pendingWrites > 0 || this.outputQueue.length > 0 || this.restoring) {
      this.retryTimer = window.setTimeout(() => this.connect(), 100)
      return
    }
    this.clearOutputQueue()
    this.writtenOffset = this.appliedOffset
    this.queuedOffset = this.appliedOffset
    this.ackedOffset = this.appliedOffset
    const generation = ++this.generation
    const useResume = this.resumeOnConnect
    this.awaitingSnapshot = useResume
    this.helloReceived = false
    this.helloRows = 0
    this.helloCols = 0
    const address = new URL(`/ws/terminals/${encodeURIComponent(this.id)}`, location.href)
    address.protocol = location.protocol === 'https:' ? 'wss:' : 'ws:'
    if (useResume) address.searchParams.set('resume', '1')
    else address.searchParams.set('offset', this.appliedOffset.toString())
    const socket = new WebSocket(address)
    socket.binaryType = 'arraybuffer'
    this.socket = socket
    this.lastSentRows = 0
    this.lastSentCols = 0
    socket.onopen = () => {
      if (generation !== this.generation || this.disposed) {
        socket.close()
        return
      }
      this.retryCount = 0
      this.setStatus('connected')
      if (!this.awaitingSnapshot) {
        this.fitNow()
        this.sendResize(this.terminal.rows, this.terminal.cols)
      }
    }
    socket.onmessage = (event: MessageEvent<string | ArrayBuffer>) => {
      if (this.disposed || generation !== this.generation) return
      try {
        if (typeof event.data === 'string') {
          const message: unknown = JSON.parse(event.data)
          if (typeof message !== 'object' || message === null || !('type' in message))
            throw new Error('控制消息无效。')
          if (message.type === 'hello') {
            if (!('version' in message) || message.version !== 1)
              throw new Error('终端协议版本不兼容。')
            this.helloReceived = true
            this.everConnected = true
            this.autoReattachBlocked = false
            this.protocolRejected = false
            if (!this.awaitingSnapshot) {
              this.resumeOnConnect = false
            }
            if (
              'snapshot' in message &&
              message.snapshot === true &&
              'rows' in message &&
              typeof message.rows === 'number' &&
              'cols' in message &&
              typeof message.cols === 'number'
            ) {
              this.helloRows = message.rows
              this.helloCols = message.cols
            }
            return
          }
          if (message.type === 'state') {
            this.remoteEnded = true
            this.exit = {
              code:
                'exitCode' in message && typeof message.exitCode === 'number'
                  ? message.exitCode
                  : undefined,
              signal:
                'exitSignal' in message && typeof message.exitSignal === 'string'
                  ? message.exitSignal
                  : undefined,
            }
            this.setStatus(
              'status' in message && message.status === 'disconnected' ? 'disconnected' : 'exited',
            )
          }
          return
        }
        const frame = serverFrame(event.data)
        if (frame.kind === 'snapshot') {
          this.awaitingSnapshot = false
          this.resumeOnConnect = false
          this.restoring = true
          this.clearOutputQueue()
          // Match backend snapshot dimensions before writing so full-width
          // lines and cursor coordinates cannot wrap or shift out of place.
          if (
            this.helloRows >= 1 &&
            this.helloCols >= 2 &&
            (this.terminal.rows !== this.helloRows || this.terminal.cols !== this.helloCols)
          ) {
            this.suppressResizeSend = true
            try {
              this.terminal.resize(this.helloCols, this.helloRows)
            } finally {
              this.suppressResizeSend = false
            }
          }
          this.queuedOffset = frame.offset
          this.writtenOffset = frame.offset
          this.appliedOffset = frame.offset
          this.ackedOffset = frame.offset
          this.writeSnapshotInChunks(frame.bytes, frame.offset, generation)
          return
        }
        const end = frame.offset + BigInt(frame.bytes.length)
        if (end <= this.queuedOffset) return
        if (frame.offset > this.queuedOffset) throw new Error('终端输出出现间断，请重新连接。')
        const skip = Number(this.queuedOffset - frame.offset)
        const payload = skip === 0 ? frame.bytes : frame.bytes.subarray(skip)
        this.queuedOffset = end
        this.outputQueue.push(payload)
        this.scheduleFlush(generation)
      } catch (error) {
        this.callbacks.notice(error instanceof Error ? error.message : '终端通道错误。')
        socket.close(1002, 'protocol error')
      }
    }
    socket.onclose = (event) => {
      if (this.disposed || generation !== this.generation) return
      const missedSnapshot = this.awaitingSnapshot
      this.awaitingSnapshot = false
      if (this.remoteEnded) {
        return
      }
      if (this.status === 'exited') {
        return
      }
      if (event.code === 1000) {
        // A bare 1000 close without an application-level `state: exited` frame
        // can come from a proxy, sleep/wake or backend restart. Keep the session
        // recoverable manually instead of falsely marking it ended, while
        // blocking automatic reattach loops.
        this.lastDisconnectAt = Date.now()
        this.autoReattachBlocked = true
        this.setStatus('disconnected')
        return
      }
      if (isRejectedClose(event)) {
        this.lastDisconnectAt = Date.now()
        this.protocolRejected = true
        if (!this.everConnected) this.autoReattachBlocked = true
        this.setStatus('disconnected')
        return
      }
      if (this.retryCount >= 7) {
        this.lastDisconnectAt = Date.now()
        if (!this.everConnected) this.autoReattachBlocked = true
        this.setStatus('disconnected')
        return
      }
      // Prefer lossless offset-based resume when a healthy connection drops
      // transiently; fall back to a backend VT snapshot if the offset handshake
      // itself was rejected or if a requested snapshot never arrived.
      this.resumeOnConnect = !this.helloReceived || missedSnapshot
      this.setStatus('reconnecting')
      this.retryTimer = window.setTimeout(
        () => this.connect(),
        Math.min(500 * 2 ** this.retryCount++, 5000),
      )
    }
    socket.onerror = () => undefined
  }

  dispose() {
    if (this.disposed) return
    this.disposed = true
    this.generation++
    clearTimeout(this.retryTimer)
    clearTimeout(this.resizeTimer)
    clearTimeout(this.snapshotTimer)
    this.snapshotTimer = 0
    this.restoring = false
    cancelAnimationFrame(this.resizeFrame)
    if (this.repaintFrame !== 0) {
      cancelAnimationFrame(this.repaintFrame)
      this.repaintFrame = 0
    }
    this.clearOutputQueue()
    document.removeEventListener('visibilitychange', this.onVisibilityChange)
    window.removeEventListener('focus', this.onWindowFocus)
    window.removeEventListener('pageshow', this.onPageShow)
    window.removeEventListener('online', this.onOnline)
    if (this.fontsListenerAttached && typeof document !== 'undefined' && document.fonts) {
      document.fonts.removeEventListener('loadingdone', this.onFontsLoaded)
      this.fontsListenerAttached = false
    }
    this.unwatchDpr()
    this.mounted = false
    this.pendingForceRefresh = false
    this.resizeObserver?.disconnect()
    this.terminal.textarea?.removeEventListener('focus', this.trackFocus)
    this.socket?.close(1000, 'view closed')
    this.listeners.clear()
    this.hideHoverTooltip()
    this.webglPool.unregister(this.id)
    this.terminal.dispose()
    this.surface.remove()
  }
}
