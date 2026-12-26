import { createElement, type ReactElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import type { AuthState } from '../shared/api/types'

vi.stubGlobal('location', { hash: '', pathname: '/', search: '' })

const {
  AUTH_POLL_INTERVAL_MS,
  ErrorBoundary,
  ErrorFallback,
  isChunkLoadError,
  startAuthPolling,
} = await import('./application')

interface FakeDocument {
  visibilityState: DocumentVisibilityState
  addEventListener: ReturnType<typeof vi.fn<(type: string, listener: () => void) => void>>
  removeEventListener: ReturnType<typeof vi.fn<(type: string, listener: () => void) => void>>
  emitVisibilityChange: (state: DocumentVisibilityState) => void
  listenerCount: () => number
}

function createFakeDocument(initial: DocumentVisibilityState = 'visible'): FakeDocument {
  const listeners = new Set<() => void>()
  const doc: FakeDocument = {
    visibilityState: initial,
    addEventListener: vi.fn((type: string, listener: () => void) => {
      if (type === 'visibilitychange') listeners.add(listener)
    }),
    removeEventListener: vi.fn((type: string, listener: () => void) => {
      if (type === 'visibilitychange') listeners.delete(listener)
    }),
    emitVisibilityChange(state: DocumentVisibilityState) {
      doc.visibilityState = state
      for (const listener of [...listeners]) listener()
    },
    listenerCount: () => listeners.size,
  }
  return doc
}

async function flushMicrotasks() {
  await Promise.resolve()
  await Promise.resolve()
}

function authState(overrides: Partial<AuthState> = {}): AuthState {
  return {
    authenticated: true,
    authRequired: true,
    remote: false,
    version: '0.5.0',
    ...overrides,
  }
}

describe('startAuthPolling', () => {
  beforeEach(() => {
    vi.useFakeTimers()
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it.each([false, undefined])(
    'does not register timer or visibility listener when authRequired is %s',
    async (authRequired) => {
      const doc = createFakeDocument('visible')
      const setIntervalSpy = vi.fn(setInterval)
      const clearIntervalSpy = vi.fn(clearInterval)
      const fetchAuth = vi.fn(async () => authState({ authRequired }))
      const onExpired = vi.fn()

      const stop = startAuthPolling({
        authRequired,
        authenticated: true,
        fetchAuth,
        onExpired,
        env: { doc, setInterval: setIntervalSpy, clearInterval: clearIntervalSpy },
      })

      expect(setIntervalSpy).not.toHaveBeenCalled()
      expect(doc.addEventListener).not.toHaveBeenCalled()

      await vi.advanceTimersByTimeAsync(AUTH_POLL_INTERVAL_MS * 3)
      doc.emitVisibilityChange('hidden')
      doc.emitVisibilityChange('visible')
      await flushMicrotasks()

      expect(fetchAuth).not.toHaveBeenCalled()
      expect(onExpired).not.toHaveBeenCalled()

      stop()
      expect(clearIntervalSpy).not.toHaveBeenCalled()
      expect(doc.removeEventListener).not.toHaveBeenCalled()
    },
  )

  it.each([false, undefined])(
    'does not register timer or visibility listener when authRequired is true and authenticated is %s',
    async (authenticated) => {
      const doc = createFakeDocument('visible')
      const setIntervalSpy = vi.fn(setInterval)
      const clearIntervalSpy = vi.fn(clearInterval)
      const fetchAuth = vi.fn(async () => authState({ authRequired: true, authenticated: false }))
      const onExpired = vi.fn()

      const stop = startAuthPolling({
        authRequired: true,
        authenticated,
        fetchAuth,
        onExpired,
        env: { doc, setInterval: setIntervalSpy, clearInterval: clearIntervalSpy },
      })

      expect(setIntervalSpy).not.toHaveBeenCalled()
      expect(doc.addEventListener).not.toHaveBeenCalled()
      expect(doc.listenerCount()).toBe(0)

      await vi.advanceTimersByTimeAsync(AUTH_POLL_INTERVAL_MS * 3)
      doc.emitVisibilityChange('hidden')
      doc.emitVisibilityChange('visible')
      await flushMicrotasks()

      expect(fetchAuth).not.toHaveBeenCalled()
      expect(onExpired).not.toHaveBeenCalled()

      stop()
      expect(clearIntervalSpy).not.toHaveBeenCalled()
      expect(doc.removeEventListener).not.toHaveBeenCalled()
    },
  )

  it('starts polling after login and stops without restarting after logout', async () => {
    const doc = createFakeDocument('visible')
    const setIntervalSpy = vi.fn(setInterval)
    const clearIntervalSpy = vi.fn(clearInterval)
    const fetchAuth = vi.fn(async () => authState({ authenticated: true, authRequired: true }))
    const onExpired = vi.fn()
    const env = { doc, setInterval: setIntervalSpy, clearInterval: clearIntervalSpy }

    const stopBeforeLogin = startAuthPolling({
      authRequired: true,
      authenticated: false,
      fetchAuth,
      onExpired,
      env,
    })
    expect(setIntervalSpy).not.toHaveBeenCalled()
    expect(doc.listenerCount()).toBe(0)
    await vi.advanceTimersByTimeAsync(AUTH_POLL_INTERVAL_MS)
    await flushMicrotasks()
    expect(fetchAuth).not.toHaveBeenCalled()
    stopBeforeLogin()

    const stopWhileAuthenticated = startAuthPolling({
      authRequired: true,
      authenticated: true,
      fetchAuth,
      onExpired,
      env,
    })
    expect(setIntervalSpy).toHaveBeenCalledTimes(1)
    expect(doc.listenerCount()).toBe(1)
    await vi.advanceTimersByTimeAsync(AUTH_POLL_INTERVAL_MS)
    await flushMicrotasks()
    expect(fetchAuth).toHaveBeenCalledTimes(1)

    stopWhileAuthenticated()
    expect(clearIntervalSpy).toHaveBeenCalledTimes(1)
    expect(doc.listenerCount()).toBe(0)

    const stopAfterLogout = startAuthPolling({
      authRequired: true,
      authenticated: false,
      fetchAuth,
      onExpired,
      env,
    })
    expect(setIntervalSpy).toHaveBeenCalledTimes(1)
    expect(doc.listenerCount()).toBe(0)

    await vi.advanceTimersByTimeAsync(AUTH_POLL_INTERVAL_MS * 2)
    doc.emitVisibilityChange('hidden')
    doc.emitVisibilityChange('visible')
    await flushMicrotasks()
    expect(fetchAuth).toHaveBeenCalledTimes(1)
    expect(onExpired).not.toHaveBeenCalled()

    stopAfterLogout()
    expect(clearIntervalSpy).toHaveBeenCalledTimes(1)
  })

  it('polls every 30s while visible and expires when unauthenticated', async () => {
    const doc = createFakeDocument('visible')
    const fetchAuth = vi
      .fn<() => Promise<AuthState>>()
      .mockResolvedValueOnce(authState({ authenticated: true, authRequired: true }))
      .mockResolvedValueOnce(authState({ authenticated: false, authRequired: false }))
      .mockResolvedValueOnce(authState({ authenticated: false, authRequired: true }))
    const onExpired = vi.fn()

    const stop = startAuthPolling({
      authRequired: true,
      authenticated: true,
      fetchAuth,
      onExpired,
      env: { doc, setInterval, clearInterval },
    })

    await vi.advanceTimersByTimeAsync(AUTH_POLL_INTERVAL_MS)
    await flushMicrotasks()
    expect(fetchAuth).toHaveBeenCalledTimes(1)
    expect(onExpired).not.toHaveBeenCalled()

    await vi.advanceTimersByTimeAsync(AUTH_POLL_INTERVAL_MS)
    await flushMicrotasks()
    expect(fetchAuth).toHaveBeenCalledTimes(2)
    expect(onExpired).not.toHaveBeenCalled()

    await vi.advanceTimersByTimeAsync(AUTH_POLL_INTERVAL_MS)
    await flushMicrotasks()
    expect(fetchAuth).toHaveBeenCalledTimes(3)
    expect(onExpired).toHaveBeenCalledTimes(1)

    stop()
  })

  it('skips interval polling while hidden and rechecks immediately when returning to visible', async () => {
    const doc = createFakeDocument('hidden')
    const fetchAuth = vi.fn(async () => authState({ authenticated: true, authRequired: true }))
    const onExpired = vi.fn()

    const stop = startAuthPolling({
      authRequired: true,
      authenticated: true,
      fetchAuth,
      onExpired,
      env: { doc, setInterval, clearInterval },
    })

    await vi.advanceTimersByTimeAsync(AUTH_POLL_INTERVAL_MS * 2)
    await flushMicrotasks()
    expect(fetchAuth).not.toHaveBeenCalled()

    doc.emitVisibilityChange('hidden')
    await flushMicrotasks()
    expect(fetchAuth).not.toHaveBeenCalled()

    doc.emitVisibilityChange('visible')
    await flushMicrotasks()
    expect(fetchAuth).toHaveBeenCalledTimes(1)

    doc.emitVisibilityChange('hidden')
    await vi.advanceTimersByTimeAsync(AUTH_POLL_INTERVAL_MS)
    await flushMicrotasks()
    expect(fetchAuth).toHaveBeenCalledTimes(1)

    stop()
  })

  it('cleans up timer, visibility listener, and ignores in-flight results after stop', async () => {
    const doc = createFakeDocument('visible')
    const clearIntervalSpy = vi.fn(clearInterval)
    let resolveAuth!: (state: AuthState) => void
    const fetchAuth = vi.fn(
      () =>
        new Promise<AuthState>((resolve) => {
          resolveAuth = resolve
        }),
    )
    const onExpired = vi.fn()

    const stop = startAuthPolling({
      authRequired: true,
      authenticated: true,
      fetchAuth,
      onExpired,
      env: { doc, setInterval, clearInterval: clearIntervalSpy },
    })

    expect(doc.listenerCount()).toBe(1)

    await vi.advanceTimersByTimeAsync(AUTH_POLL_INTERVAL_MS)
    expect(fetchAuth).toHaveBeenCalledTimes(1)

    stop()
    expect(clearIntervalSpy).toHaveBeenCalledTimes(1)
    expect(doc.removeEventListener).toHaveBeenCalledTimes(1)
    expect(doc.listenerCount()).toBe(0)

    resolveAuth(authState({ authenticated: false, authRequired: true }))
    await flushMicrotasks()
    expect(onExpired).not.toHaveBeenCalled()

    await vi.advanceTimersByTimeAsync(AUTH_POLL_INTERVAL_MS * 2)
    doc.emitVisibilityChange('hidden')
    doc.emitVisibilityChange('visible')
    await flushMicrotasks()
    expect(fetchAuth).toHaveBeenCalledTimes(1)
  })
})

describe('ErrorBoundary', () => {
  it('classifies stale lazy chunk failures and ordinary render errors', () => {
    expect(isChunkLoadError({ name: 'ChunkLoadError', message: 'Loading chunk 42 failed.' })).toBe(true)
    expect(
      isChunkLoadError(
        new TypeError(
          'Failed to fetch dynamically imported module: http://127.0.0.1/assets/workbench-abc.js',
        ),
      ),
    ).toBe(true)
    expect(isChunkLoadError('Importing a module script failed.')).toBe(true)
    expect(isChunkLoadError(new Error('render exploded'))).toBe(false)
    expect(isChunkLoadError(null)).toBe(false)
  })

  it('renders children normally and shows a friendly fallback with a reload button after an error', () => {
    const onReload = vi.fn()
    const boundary = new ErrorBoundary({
      children: createElement('div', null, 'workspace'),
      onReload,
    })
    expect(renderToStaticMarkup(boundary.render() as ReactElement)).toContain('workspace')

    boundary.state = ErrorBoundary.getDerivedStateFromError(
      new Error('Failed to fetch dynamically imported module: /assets/workbench.js'),
    )
    expect(boundary.state).toEqual({ hasError: true, chunkError: true })
    const chunkElement = boundary.render() as ReactElement<{
      chunkError: boolean
      onReload: () => void
    }>
    const chunkHtml = renderToStaticMarkup(chunkElement)
    expect(chunkHtml).toContain('role="alert"')
    expect(chunkHtml).toContain('旧资源已失效')
    expect(chunkHtml).toContain('刷新页面')
    chunkElement.props.onReload()

    boundary.state = ErrorBoundary.getDerivedStateFromError(new Error('render exploded'))
    expect(boundary.state).toEqual({ hasError: true, chunkError: false })
    const renderHtml = renderToStaticMarkup(
      createElement(ErrorFallback, { chunkError: false, onReload }),
    )
    expect(renderHtml).toContain('界面渲染时出现异常')
    expect(renderHtml).toContain('刷新页面')
    expect(onReload).toHaveBeenCalledTimes(1)
  })

  it('logs caught render errors without throwing', () => {
    const consoleError = vi.spyOn(console, 'error').mockImplementation(() => undefined)
    const boundary = new ErrorBoundary({ children: null })
    expect(() =>
      boundary.componentDidCatch(new Error('boom'), { componentStack: '\n at Workbench' }),
    ).not.toThrow()
    expect(consoleError).toHaveBeenCalled()
    consoleError.mockRestore()
  })
})
