import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { WebglPool } from './webgl-pool'

const terminalState = {
  keyHandler: null as ((event: KeyboardEvent) => boolean) | null,
  selection: '',
}

vi.mock('@xterm/xterm', () => {
  class MockTerminal {
    rows = 24
    cols = 80
    options: Record<string, unknown> = {}
    unicode = { activeVersion: '6' }
    modes = { bracketedPasteMode: false }
    textarea = {
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }
    buffer = {
      active: {
        length: 0,
        getLine: () => undefined,
      },
    }
    parser = {
      registerOscHandler: vi.fn(),
    }
    loadAddon = vi.fn()
    registerLinkProvider = vi.fn()
    onData = vi.fn()
    onBinary = vi.fn()
    onResize = vi.fn()
    attachCustomKeyEventHandler = vi.fn((handler: (event: KeyboardEvent) => boolean) => {
      terminalState.keyHandler = handler
    })
    open = vi.fn()
    focus = vi.fn()
    resize = vi.fn((cols: number, rows: number) => {
      this.cols = cols
      this.rows = rows
    })
    write = vi.fn((_data: unknown, callback?: () => void) => {
      callback?.()
    })
    clearTextureAtlas = vi.fn()
    refresh = vi.fn()
    hasSelection = vi.fn(() => terminalState.selection.length > 0)
    getSelection = vi.fn(() => terminalState.selection)
    paste = vi.fn()
    dispose = vi.fn()
  }
  return { Terminal: MockTerminal }
})

vi.mock('@xterm/addon-fit', () => ({
  FitAddon: class {
    fit = vi.fn()
  },
}))

vi.mock('@xterm/addon-search', () => ({
  SearchAddon: class {
    clearDecorations = vi.fn()
    findPrevious = vi.fn()
    findNext = vi.fn()
  },
}))

vi.mock('@xterm/addon-unicode11', () => ({
  Unicode11Addon: class {},
}))

vi.mock('@xterm/addon-web-links', () => ({
  WebLinksAddon: class {},
}))

vi.mock('@xterm/addon-webgl', () => ({
  WebglAddon: class {},
}))

import { TerminalController } from './terminal-controller'

const BACKOFF_DELAYS = [500, 1000, 2000, 4000, 5000, 5000, 5000]

class MockWebSocket {
  static readonly CONNECTING = 0
  static readonly OPEN = 1
  static readonly CLOSING = 2
  static readonly CLOSED = 3
  static instances: MockWebSocket[] = []

  readonly url: URL
  readyState = MockWebSocket.CONNECTING
  binaryType = 'blob'
  bufferedAmount = 0
  onopen: ((event: Event) => void) | null = null
  onmessage: ((event: MessageEvent<string | ArrayBuffer>) => void) | null = null
  onclose: ((event: CloseEvent) => void) | null = null
  onerror: ((event: Event) => void) | null = null
  send = vi.fn()
  close = vi.fn((_code?: number, _reason?: string) => {
    this.readyState = MockWebSocket.CLOSED
  })

  constructor(url: string | URL) {
    this.url = url instanceof URL ? new URL(url.href) : new URL(url)
    MockWebSocket.instances.push(this)
  }

  emitOpen() {
    this.readyState = MockWebSocket.OPEN
    this.onopen?.({} as Event)
  }

  emitJson(payload: object) {
    this.onmessage?.({ data: JSON.stringify(payload) } as MessageEvent<string>)
  }

  emitHello(version = 1) {
    this.emitJson({ type: 'hello', version, offset: '0' })
  }

  emitClose(code: number, reason = '') {
    this.readyState = MockWebSocket.CLOSED
    this.onclose?.({ code, reason } as CloseEvent)
  }
}

function createEventHub() {
  const listeners = new Map<string, Set<() => void>>()
  return {
    addEventListener(type: string, listener: () => void) {
      let bucket = listeners.get(type)
      if (!bucket) {
        bucket = new Set()
        listeners.set(type, bucket)
      }
      bucket.add(listener)
    },
    removeEventListener(type: string, listener: () => void) {
      listeners.get(type)?.delete(listener)
    },
    emit(type: string) {
      for (const listener of listeners.get(type) ?? []) listener()
    },
  }
}

function createMockWebglPool(): WebglPool {
  return {
    acquire: vi.fn(() => false),
    touch: vi.fn(() => false),
    release: vi.fn(),
    unregister: vi.fn(),
    resetRecovery: vi.fn(),
    isActive: vi.fn(() => false),
    clearTextureAtlas: vi.fn(),
  } as unknown as WebglPool
}

describe('TerminalController reconnect & auto-reattach state machine', () => {
  let windowEvents: ReturnType<typeof createEventHub>
  let documentEvents: ReturnType<typeof createEventHub>
  let visibilityState: DocumentVisibilityState
  let controllers: TerminalController[]

  beforeEach(() => {
    vi.useFakeTimers()
    vi.setSystemTime(1_000_000)
    MockWebSocket.instances = []
    windowEvents = createEventHub()
    documentEvents = createEventHub()
    visibilityState = 'visible'
    controllers = []
    terminalState.keyHandler = null
    terminalState.selection = ''

    const createElement = () => ({
      className: '',
      style: {},
      clientWidth: 800,
      clientHeight: 600,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      append: vi.fn(),
      remove: vi.fn(),
      querySelectorAll: vi.fn(() => []),
      getBoundingClientRect: vi.fn(() => ({ left: 0, top: 0, width: 800, height: 600 })),
    })

    vi.stubGlobal('WebSocket', MockWebSocket)
    vi.stubGlobal('location', new URL('http://127.0.0.1:8080/'))
    vi.stubGlobal('navigator', { platform: 'MacIntel' })
    vi.stubGlobal('cancelAnimationFrame', vi.fn())
    vi.stubGlobal('requestAnimationFrame', vi.fn(() => 1))
    vi.stubGlobal('ResizeObserver', class {
      observe = vi.fn()
      disconnect = vi.fn()
    })
    vi.stubGlobal('document', {
      get visibilityState() {
        return visibilityState
      },
      createElement,
      addEventListener: (type: string, listener: () => void) =>
        documentEvents.addEventListener(type, listener),
      removeEventListener: (type: string, listener: () => void) =>
        documentEvents.removeEventListener(type, listener),
    })
    vi.stubGlobal('window', {
      devicePixelRatio: 1,
      matchMedia: () => ({
        matches: false,
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
      }),
      setTimeout: globalThis.setTimeout.bind(globalThis),
      clearTimeout: globalThis.clearTimeout.bind(globalThis),
      addEventListener: (type: string, listener: () => void) =>
        windowEvents.addEventListener(type, listener),
      removeEventListener: (type: string, listener: () => void) =>
        windowEvents.removeEventListener(type, listener),
      open: vi.fn(),
      confirm: vi.fn(() => true),
    })
  })

  afterEach(() => {
    for (const controller of controllers) controller.dispose()
    controllers = []
    terminalState.keyHandler = null
    terminalState.selection = ''
    vi.clearAllTimers()
    vi.useRealTimers()
    vi.unstubAllGlobals()
  })

  function createController() {
    const controller = new TerminalController(
      'term-1',
      'example.internal',
      {
        directory: vi.fn(),
        notice: vi.fn(),
        shortcut: vi.fn(() => false),
      },
      'dark',
      { fontSize: 14, scrollback: 2000, cursorStyle: 'block' },
      false,
      createMockWebglPool(),
    )
    controllers.push(controller)
    controller.ensureConnected()
    return controller
  }

  function exhaustRetriesAfterDrop(initialSocket: MockWebSocket, controller: TerminalController) {
    initialSocket.emitClose(1006)
    expect(controller.snapshot()).toBe('reconnecting')

    for (let i = 0; i < BACKOFF_DELAYS.length; i++) {
      vi.advanceTimersByTime(BACKOFF_DELAYS[i])
      const retrySocket = MockWebSocket.instances[MockWebSocket.instances.length - 1]
      retrySocket.emitClose(1006)
      if (i < BACKOFF_DELAYS.length - 1) {
        expect(controller.snapshot()).toBe('reconnecting')
      }
    }

    expect(controller.snapshot()).toBe('disconnected')
  }

  function emitVisibility(state: DocumentVisibilityState) {
    visibilityState = state
    documentEvents.emit('visibilitychange')
  }

  it('auto-reattaches with resume=1 on online after a previously connected session exhausts 7 retries', () => {
    const controller = createController()
    expect(MockWebSocket.instances).toHaveLength(1)

    const initial = MockWebSocket.instances[0]
    expect(initial.url.searchParams.get('offset')).toBe('0')
    expect(initial.url.searchParams.get('resume')).toBeNull()

    initial.emitOpen()
    initial.emitHello(1)
    expect(controller.snapshot()).toBe('connected')

    // First transient close keeps lossless offset resume.
    initial.emitClose(1006)
    expect(controller.snapshot()).toBe('reconnecting')
    vi.advanceTimersByTime(BACKOFF_DELAYS[0])
    const firstRetry = MockWebSocket.instances[1]
    expect(firstRetry.url.searchParams.get('offset')).toBe('0')
    expect(firstRetry.url.searchParams.get('resume')).toBeNull()

    // Remaining retries fail without receiving hello (simulating >22.5s outage/sleep).
    firstRetry.emitClose(1006)
    for (let i = 1; i < BACKOFF_DELAYS.length; i++) {
      vi.advanceTimersByTime(BACKOFF_DELAYS[i])
      const retrySocket = MockWebSocket.instances[MockWebSocket.instances.length - 1]
      expect(retrySocket.url.searchParams.get('resume')).toBe('1')
      retrySocket.emitClose(1006)
    }

    expect(controller.snapshot()).toBe('disconnected')
    expect(MockWebSocket.instances).toHaveLength(8)
    // No further automatic timers are scheduled while offline.
    vi.advanceTimersByTime(60_000)
    expect(MockWebSocket.instances).toHaveLength(8)

    // Network recovery resets backoff and initiates a single resume=1 reattach.
    windowEvents.emit('online')
    expect(controller.snapshot()).toBe('reconnecting')
    expect(MockWebSocket.instances).toHaveLength(9)
    const recovered = MockWebSocket.instances[8]
    expect(recovered.url.searchParams.get('resume')).toBe('1')

    // Confirm backoff count was reset to 0 (first retry fires at 500ms, not immediately disconnected).
    recovered.emitClose(1006)
    expect(controller.snapshot()).toBe('reconnecting')
    vi.advanceTimersByTime(499)
    expect(MockWebSocket.instances).toHaveLength(9)
    vi.advanceTimersByTime(1)
    expect(MockWebSocket.instances).toHaveLength(10)
  })

  it('auto-reattaches on visibilitychange back to visible only after the 3000ms cooldown', () => {
    const controller = createController()
    const initial = MockWebSocket.instances[0]
    initial.emitOpen()
    initial.emitHello(1)

    exhaustRetriesAfterDrop(initial, controller)
    const countAfterExhaustion = MockWebSocket.instances.length

    // Hidden event and visible events within the 3000ms cooldown must not trigger.
    emitVisibility('hidden')
    vi.advanceTimersByTime(2999)
    emitVisibility('visible')
    expect(controller.snapshot()).toBe('disconnected')
    expect(MockWebSocket.instances).toHaveLength(countAfterExhaustion)

    // At exactly 3000ms elapsed since lastDisconnectAt, visibilitychange reattaches with resume=1.
    vi.advanceTimersByTime(1)
    emitVisibility('visible')
    expect(controller.snapshot()).toBe('reconnecting')
    expect(MockWebSocket.instances).toHaveLength(countAfterExhaustion + 1)
    expect(MockWebSocket.instances[countAfterExhaustion].url.searchParams.get('resume')).toBe('1')
  })

  it('blocks auto-reattach on unrecoverable close codes 1008 and 4001 for both connected and never-connected sessions', () => {
    for (const everConnected of [true, false]) {
      for (const code of [1008, 4001, 1002]) {
        MockWebSocket.instances = []
        const controller = createController()
        const socket = MockWebSocket.instances[0]
        socket.emitOpen()
        if (everConnected) socket.emitHello(1)

        socket.emitClose(code, 'rejected')
        expect(controller.snapshot()).toBe('disconnected')

        vi.advanceTimersByTime(10_000)
        windowEvents.emit('online')
        emitVisibility('visible')
        expect(controller.snapshot()).toBe('disconnected')
        expect(MockWebSocket.instances).toHaveLength(1)

        controller.dispose()
      }
    }
  })

  it('blocks auto-reattach when close reason explicitly indicates session missing or protocol rejection', () => {
    for (const reason of ['session not found', 'protocol rejected']) {
      MockWebSocket.instances = []
      const controller = createController()
      const socket = MockWebSocket.instances[0]
      socket.emitOpen()
      socket.emitHello(1)

      socket.emitClose(1006, reason)
      expect(controller.snapshot()).toBe('disconnected')

      vi.advanceTimersByTime(10_000)
      windowEvents.emit('online')
      emitVisibility('visible')
      expect(MockWebSocket.instances).toHaveLength(1)

      controller.dispose()
    }
  })

  it('keeps sessions that never received a valid hello blocked after exhausting 7 retries', () => {
    const controller = createController()
    const initial = MockWebSocket.instances[0]
    initial.emitOpen()
    // Never emit hello before dropping.
    exhaustRetriesAfterDrop(initial, controller)
    const countAfterExhaustion = MockWebSocket.instances.length

    vi.advanceTimersByTime(10_000)
    windowEvents.emit('online')
    emitVisibility('visible')
    expect(controller.snapshot()).toBe('disconnected')
    expect(MockWebSocket.instances).toHaveLength(countAfterExhaustion)
  })

  it('does not auto-reattach after an incompatible hello version closes with 1002', () => {
    const controller = createController()
    const initial = MockWebSocket.instances[0]
    initial.emitOpen()
    initial.emitHello(2)

    expect(initial.close).toHaveBeenCalledWith(1002, 'protocol error')
    initial.emitClose(1002, 'protocol error')
    expect(controller.snapshot()).toBe('disconnected')

    vi.advanceTimersByTime(10_000)
    windowEvents.emit('online')
    emitVisibility('visible')
    expect(MockWebSocket.instances).toHaveLength(1)
  })

  it('never reconnects remote-ended sessions (state exited or state disconnected)', () => {
    // 1. state: exited
    const c1 = createController()
    const s1 = MockWebSocket.instances[0]
    s1.emitOpen()
    s1.emitHello(1)
    s1.emitJson({ type: 'state', status: 'exited', exitCode: 0 })
    s1.emitClose(1000, 'terminal ended')
    expect(c1.isRemoteEnded()).toBe(true)
    expect(c1.snapshot()).toBe('exited')
    vi.advanceTimersByTime(10_000)
    windowEvents.emit('online')
    emitVisibility('visible')
    c1.reattach(false)
    c1.reattach(true)
    expect(MockWebSocket.instances).toHaveLength(1)

    // 2. state: disconnected (still remoteEnded)
    MockWebSocket.instances = []
    const c2 = createController()
    const s2 = MockWebSocket.instances[0]
    s2.emitOpen()
    s2.emitHello(1)
    s2.emitJson({ type: 'state', status: 'disconnected' })
    s2.emitClose(1006)
    expect(c2.isRemoteEnded()).toBe(true)
    expect(c2.snapshot()).toBe('disconnected')
    vi.advanceTimersByTime(10_000)
    windowEvents.emit('online')
    emitVisibility('visible')
    c2.reattach(false)
    c2.reattach(true)
    expect(MockWebSocket.instances).toHaveLength(1)

  })

  it('treats a bare close 1000 without a state frame as disconnected and keeps manual reattach available', () => {
    MockWebSocket.instances = []
    const c3 = createController()
    const s3 = MockWebSocket.instances[0]
    s3.emitOpen()
    s3.emitHello(1)
    s3.emitClose(1000, 'terminal ended')
    expect(c3.isRemoteEnded()).toBe(false)
    expect(c3.snapshot()).toBe('disconnected')

    // No infinite automatic reconnect loop.
    vi.advanceTimersByTime(10_000)
    windowEvents.emit('online')
    emitVisibility('visible')
    expect(MockWebSocket.instances).toHaveLength(1)

    // The "resume original session" button still reattaches manually.
    c3.reattach(true)
    expect(MockWebSocket.instances).toHaveLength(2)
    expect(c3.snapshot()).toBe('reconnecting')
  })

  it('prevents duplicate WebSockets during reconnecting storms and allows manual reattach(true) to clear blocks', () => {
    const c1 = createController()
    const s1 = MockWebSocket.instances[0]
    // Anti-storm while connecting.
    expect(c1.snapshot()).toBe('connecting')
    windowEvents.emit('online')
    emitVisibility('visible')
    expect(MockWebSocket.instances).toHaveLength(1)

    // Anti-storm while connected.
    s1.emitOpen()
    s1.emitHello(1)
    expect(c1.snapshot()).toBe('connected')
    windowEvents.emit('online')
    emitVisibility('visible')
    expect(MockWebSocket.instances).toHaveLength(1)

    // Anti-storm while reconnecting.
    s1.emitClose(1006)
    expect(c1.snapshot()).toBe('reconnecting')

    windowEvents.emit('online')
    windowEvents.emit('online')
    emitVisibility('visible')
    emitVisibility('visible')
    expect(MockWebSocket.instances).toHaveLength(1)
    c1.dispose()

    // Manual reattach(true) unblocks a protocol-rejected non-ended session.
    MockWebSocket.instances = []
    const c2 = createController()
    const s2 = MockWebSocket.instances[0]
    s2.emitOpen()
    s2.emitHello(1)
    s2.emitClose(1008, 'terminal input ended')
    expect(c2.snapshot()).toBe('disconnected')

    vi.advanceTimersByTime(10_000)
    windowEvents.emit('online')
    emitVisibility('visible')
    c2.reattach(false)
    expect(MockWebSocket.instances).toHaveLength(1)

    c2.reattach(true)
    expect(c2.snapshot()).toBe('reconnecting')
    expect(MockWebSocket.instances).toHaveLength(2)
    expect(MockWebSocket.instances[1].url.searchParams.get('resume')).toBe('1')

    // Manual reattach(true) also unblocks a never-connected session after 7 retries.
    MockWebSocket.instances = []
    const c3 = createController()
    const s3 = MockWebSocket.instances[0]
    s3.emitOpen()
    exhaustRetriesAfterDrop(s3, c3)
    const countAfterExhaustion = MockWebSocket.instances.length

    vi.advanceTimersByTime(10_000)
    windowEvents.emit('online')
    emitVisibility('visible')
    expect(MockWebSocket.instances).toHaveLength(countAfterExhaustion)

    c3.reattach(true)
    expect(c3.snapshot()).toBe('reconnecting')
    expect(MockWebSocket.instances).toHaveLength(countAfterExhaustion + 1)
    expect(MockWebSocket.instances[countAfterExhaustion].url.searchParams.get('resume')).toBe('1')
  })

  it('copies selection on Ctrl+C on non-Apple platforms and keeps SIGINT when unselected or on macOS', () => {
    const writeText = vi.fn(async () => {})
    vi.stubGlobal('navigator', { platform: 'Win32', clipboard: { writeText } })
    createController()
    const keyEvent = (overrides: Partial<KeyboardEvent> = {}) =>
      ({
        type: 'keydown',
        key: 'c',
        ctrlKey: true,
        metaKey: false,
        shiftKey: false,
        altKey: false,
        isComposing: false,
        keyCode: 67,
        preventDefault: vi.fn(),
        ...overrides,
      }) as KeyboardEvent

    // Win32 + selection + Ctrl+C => copies instead of sending SIGINT.
    terminalState.selection = 'hello'
    const winCopy = keyEvent()
    expect(terminalState.keyHandler?.(winCopy)).toBe(false)
    expect(winCopy.preventDefault).toHaveBeenCalled()
    expect(writeText).toHaveBeenCalledWith('hello')

    // Win32 + no selection + Ctrl+C => passes through as SIGINT.
    writeText.mockClear()
    terminalState.selection = ''
    const winInterrupt = keyEvent()
    expect(terminalState.keyHandler?.(winInterrupt)).toBe(true)
    expect(winInterrupt.preventDefault).not.toHaveBeenCalled()
    expect(writeText).not.toHaveBeenCalled()

    // Win32 + selection + Ctrl+Shift+C => still copies.
    terminalState.selection = 'world'
    const winShiftCopy = keyEvent({ shiftKey: true, key: 'C' })
    expect(terminalState.keyHandler?.(winShiftCopy)).toBe(false)
    expect(winShiftCopy.preventDefault).toHaveBeenCalled()
    expect(writeText).toHaveBeenCalledWith('world')

    // macOS + selection + Ctrl+C => passes through as SIGINT; Cmd+C copies.
    writeText.mockClear()
    vi.stubGlobal('navigator', { platform: 'MacIntel', clipboard: { writeText } })
    const macCtrlC = keyEvent()
    expect(terminalState.keyHandler?.(macCtrlC)).toBe(true)
    expect(writeText).not.toHaveBeenCalled()

    const macCmdC = keyEvent({ ctrlKey: false, metaKey: true })
    expect(terminalState.keyHandler?.(macCmdC)).toBe(false)
    expect(macCmdC.preventDefault).toHaveBeenCalled()
    expect(writeText).toHaveBeenCalledWith('world')
  })

  it('repaints visible rows on WebGL attach/detach, visibility restore, window focus, and pageshow', () => {
    const rafCallbacks: FrameRequestCallback[] = []
    let nextRafId = 1
    vi.stubGlobal(
      'requestAnimationFrame',
      vi.fn((cb: FrameRequestCallback) => {
        rafCallbacks.push(cb)
        return nextRafId++
      }),
    )

    type CapturedWebglClient = {
      onAttached?: () => void
      onDetached?: (reason: string) => void
    }
    const captured: { client: CapturedWebglClient | null } = { client: null }
    const pool = {
      acquire: vi.fn((client: CapturedWebglClient) => {
        captured.client = client
        return true
      }),
      touch: vi.fn(() => true),
      release: vi.fn(),
      unregister: vi.fn(),
      resetRecovery: vi.fn(),
      isActive: vi.fn(() => true),
      clearTextureAtlas: vi.fn(),
    } as unknown as WebglPool

    const controller = new TerminalController(
      'term-repaint',
      'example.internal',
      {
        directory: vi.fn(),
        notice: vi.fn(),
        shortcut: vi.fn(() => false),
      },
      'dark',
      { fontSize: 14, scrollback: 2000, cursorStyle: 'block' },
      false,
      pool,
    )
    controllers.push(controller)

    const container = document.createElement('div')
    controller.mount(container)
    const refreshSpy = vi.mocked(controller.terminal.refresh)
    refreshSpy.mockClear()
    rafCallbacks.length = 0

    // WebGL attach repaints synchronously and schedules a post-frame repaint.
    captured.client?.onAttached?.()
    expect(refreshSpy).toHaveBeenCalledWith(0, 23)
    expect(rafCallbacks).toHaveLength(1)
    rafCallbacks.shift()!(16)
    expect(refreshSpy).toHaveBeenCalledTimes(2)

    // WebGL detach repaints DOM fallback immediately.
    refreshSpy.mockClear()
    captured.client?.onDetached?.('hidden')
    expect(refreshSpy).toHaveBeenCalledWith(0, 23)
    rafCallbacks.length = 0

    // Switching back via visibilitychange, window focus, or pageshow schedules a repaint.
    for (const trigger of [
      () => {
        emitVisibility('hidden')
        emitVisibility('visible')
      },
      () => windowEvents.emit('focus'),
      () => windowEvents.emit('pageshow'),
    ]) {
      refreshSpy.mockClear()
      trigger()
      expect(rafCallbacks).toHaveLength(1)
      rafCallbacks.shift()!(32)
      expect(refreshSpy).toHaveBeenCalledWith(0, 23)
    }
  })

  it('notifies commandSubmitted on sendText with newline only when connected and sent', () => {
    const commandSubmitted = vi.fn()
    const controller = new TerminalController(
      'term-cmd',
      'example.internal',
      {
        directory: vi.fn(),
        notice: vi.fn(),
        shortcut: vi.fn(() => false),
        commandSubmitted,
      },
      'dark',
      { fontSize: 14, scrollback: 2000, cursorStyle: 'block' },
      false,
      createMockWebglPool(),
    )
    controllers.push(controller)
    controller.ensureConnected()
    const socket = MockWebSocket.instances[MockWebSocket.instances.length - 1]

    // Not connected yet: sendText returns false and does not notify.
    expect(controller.sendText('ls\r')).toBe(false)
    expect(commandSubmitted).not.toHaveBeenCalled()

    socket.emitOpen()
    socket.emitHello(1)

    // Without newline: sends input without notifying commandSubmitted.
    expect(controller.sendText('echo hi')).toBe(true)
    expect(commandSubmitted).not.toHaveBeenCalled()

    // With CR/LF (snippet execute / broadcast): notifies commandSubmitted.
    expect(controller.sendText('echo hi\r')).toBe(true)
    expect(commandSubmitted).toHaveBeenCalledTimes(1)
  })
})
