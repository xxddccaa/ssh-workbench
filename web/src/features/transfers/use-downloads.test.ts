import { describe, expect, it, vi } from 'vitest'
import {
  clearFinishedDownloads,
  computeDownloadPercent,
  createDownloadManager,
  executeDownload,
  fallbackDownloadName,
  parseContentDispositionFilename,
  parseContentLength,
  type DownloadTask,
} from './use-downloads'

function streamFromChunks(chunks: Uint8Array[]): ReadableStream<Uint8Array> {
  return new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) {
        controller.enqueue(chunk)
      }
      controller.close()
    },
  })
}

function deferred<T>() {
  let resolve!: (value: T | PromiseLike<T>) => void
  let reject!: (reason?: unknown) => void
  const promise = new Promise<T>((res, rej) => {
    resolve = res
    reject = rej
  })
  return { promise, resolve, reject }
}

async function waitUntil(condition: () => boolean, timeoutMs = 1000) {
  const deadline = Date.now() + timeoutMs
  while (!condition()) {
    if (Date.now() > deadline) {
      throw new Error('Timed out waiting for condition')
    }
    await new Promise((resolve) => setTimeout(resolve, 5))
  }
}

describe('use-downloads helpers', () => {
  it('parses Content-Disposition filenames including filename* and escaping', () => {
    expect(parseContentDispositionFilename('attachment; filename="report.pdf"')).toBe('report.pdf')
    expect(parseContentDispositionFilename('attachment; filename=notes.txt')).toBe('notes.txt')
    expect(parseContentDispositionFilename('attachment; filename="a\\"b.txt"')).toBe('a"b.txt')
    expect(
      parseContentDispositionFilename(
        `attachment; filename="fallback.zip"; filename*=UTF-8''%E4%B8%AD%E6%96%87.zip`,
      ),
    ).toBe('中文.zip')
    expect(
      parseContentDispositionFilename(
        `attachment; filename="safe.zip"; filename*=UTF-8''%ZZbad`,
      ),
    ).toBe('safe.zip')
    expect(parseContentDispositionFilename('attachment; filename="../../etc/passwd"')).toBe('passwd')
    expect(parseContentDispositionFilename(null)).toBeNull()
  })

  it('parses Content-Length strictly as positive safe integers', () => {
    expect(parseContentLength('1024')).toBe(1024)
    expect(parseContentLength(' 42 ')).toBe(42)
    expect(parseContentLength('0')).toBeNull()
    expect(parseContentLength('-10')).toBeNull()
    expect(parseContentLength('12abc')).toBeNull()
    expect(parseContentLength(null)).toBeNull()
  })

  it('computes percentages and fallback names cleanly', () => {
    expect(computeDownloadPercent(25, 100)).toBe(25)
    expect(computeDownloadPercent(150, 100)).toBe(100)
    expect(computeDownloadPercent(10, null)).toBeNull()
    expect(fallbackDownloadName('/srv/logs/app.log', 'file')).toBe('app.log')
    expect(fallbackDownloadName('/srv/logs/', 'archive')).toBe('logs.zip')
    expect(fallbackDownloadName('/srv/bundle.zip', 'archive')).toBe('bundle.zip')
    expect(fallbackDownloadName('/', 'archive')).toBe('archive.zip')
  })
})

describe('executeDownload & createDownloadManager', () => {
  it('streams 2xx download with Content-Length, reports increasing percentages, saves, and revokes the same ObjectURL', async () => {
    const encoder = new TextEncoder()
    const chunkA = encoder.encode('1234') // 4 bytes
    const chunkB = encoder.encode('567890') // 6 bytes
    let tick = 1000
    const createdURLs: string[] = []
    const revokedURLs: string[] = []
    const saved: Array<{ url: string; filename: string }> = []
    const capturedBlobs: Blob[] = []
    const progressUpdates: Array<{ percent: number | null; loadedBytes: number; name?: string }> = []

    const fetchImpl: typeof fetch = vi.fn(async (input, init) => {
      expect(input).toBe('/api/v1/terminals/t1/download?path=%2Ftmp%2Fdata.txt')
      expect(init?.credentials).toBe('same-origin')
      return new Response(streamFromChunks([chunkA, chunkB]), {
        status: 200,
        headers: {
          'Content-Type': 'application/octet-stream',
          'Content-Disposition': 'attachment; filename="server-data.txt"',
          'Content-Length': '10',
        },
      })
    })

    const result = await executeDownload(
      {
        url: '/api/v1/terminals/t1/download?path=%2Ftmp%2Fdata.txt',
        fallbackName: 'data.txt',
        signal: new AbortController().signal,
        onProgress: (update) => {
          progressUpdates.push(update)
        },
      },
      {
        fetchImpl,
        now: () => {
          tick += 200
          return tick
        },
        createObjectURL: (blob) => {
          capturedBlobs.push(blob)
          const url = 'blob:download-1'
          createdURLs.push(url)
          return url
        },
        revokeObjectURL: (url) => {
          revokedURLs.push(url)
        },
        saveObjectURL: (url, filename) => {
          saved.push({ url, filename })
        },
      },
    )

    expect(result).toEqual({
      status: 'done',
      name: 'server-data.txt',
      loadedBytes: 10,
      totalBytes: 10,
      percent: 100,
    })
    const percents = progressUpdates
      .map((item) => item.percent)
      .filter((value): value is number => value !== null)
    expect(percents).toEqual([0, 40, 100, 100])
    expect(await capturedBlobs[0].text()).toBe('1234567890')
    expect(createdURLs).toEqual(['blob:download-1'])
    expect(saved).toEqual([{ url: 'blob:download-1', filename: 'server-data.txt' }])
    expect(revokedURLs).toEqual(['blob:download-1'])
  })

  it('streams 2xx ZIP archive without Content-Length by loaded bytes, parses Content-Disposition, and revokes ObjectURL', async () => {
    const chunk1 = new Uint8Array(1024)
    const chunk2 = new Uint8Array(512)
    let tick = 0
    const loadedSequence: number[] = []
    const percentSequence: Array<number | null> = []
    const saved: Array<{ url: string; filename: string }> = []
    const revoked: string[] = []

    const fetchImpl: typeof fetch = vi.fn(async () => {
      return new Response(streamFromChunks([chunk1, chunk2]), {
        status: 200,
        headers: {
          'Content-Type': 'application/zip',
          'Content-Disposition': `attachment; filename*=UTF-8''%E9%A1%B9%E7%9B%AE.zip`,
        },
      })
    })

    const result = await executeDownload(
      {
        url: '/api/v1/terminals/t1/archive?path=%2Fopt%2Fproject',
        fallbackName: 'project.zip',
        contentType: 'application/zip',
        signal: new AbortController().signal,
        onProgress: (update) => {
          loadedSequence.push(update.loadedBytes)
          percentSequence.push(update.percent)
        },
      },
      {
        fetchImpl,
        throttleMs: 0,
        now: () => {
          tick += 10
          return tick
        },
        createObjectURL: () => 'blob:archive-1',
        revokeObjectURL: (url) => {
          revoked.push(url)
        },
        saveObjectURL: (url, filename) => {
          saved.push({ url, filename })
        },
      },
    )

    expect(result).toEqual({
      status: 'done',
      name: '项目.zip',
      loadedBytes: 1536,
      totalBytes: null,
      percent: null,
    })
    expect(loadedSequence).toEqual([0, 1024, 1536, 1536])
    expect(percentSequence.every((value) => value === null)).toBe(true)
    expect(saved).toEqual([{ url: 'blob:archive-1', filename: '项目.zip' }])
    expect(revoked).toEqual(['blob:archive-1'])
  })

  it('intercepts non-2xx JSON and non-JSON errors without calling createObjectURL or save trigger', async () => {
    const createObjectURL = vi.fn(() => 'blob:should-not-happen')
    const revokeObjectURL = vi.fn()
    const saveObjectURL = vi.fn()
    const onUnauthenticated = vi.fn()
    const errors: Array<{ id: string; message: string }> = []

    const fetchImpl: typeof fetch = vi.fn(async (input) => {
      const url = String(input)
      if (url.includes('too-large')) {
        return new Response(
          JSON.stringify({
            error: { code: 'archive_too_large', message: '目录超过打包大小限制。' },
          }),
          { status: 413, headers: { 'Content-Type': 'application/json' } },
        )
      }
      if (url.includes('auth-expired')) {
        return new Response(
          JSON.stringify({
            error: { code: 'unauthenticated', message: '登录已过期或尚未授权。' },
          }),
          { status: 401, headers: { 'Content-Type': 'application/json' } },
        )
      }
      if (url.includes('missing')) {
        return new Response(
          JSON.stringify({
            error: { code: 'not_found', message: '文件不存在。' },
          }),
          { status: 404, headers: { 'Content-Type': 'application/json' } },
        )
      }
      return new Response('<html>500 Internal Server Error</html>', {
        status: 500,
        headers: { 'Content-Type': 'text/html' },
      })
    })

    let seq = 0
    const manager = createDownloadManager({
      fetchImpl,
      createObjectURL,
      revokeObjectURL,
      saveObjectURL,
      onUnauthenticated,
      createID: () => `err-${++seq}`,
      onError: (task, message) => {
        errors.push({ id: task.id, message })
      },
    })

    manager.start({ terminalID: 't1', host: 'web-1', path: '/too-large', kind: 'archive' })
    manager.start({ terminalID: 't1', host: 'web-1', path: '/auth-expired', kind: 'file' })
    manager.start({ terminalID: 't1', host: 'web-1', path: '/missing', kind: 'file' })
    manager.start({ terminalID: 't1', host: 'web-1', path: '/boom', kind: 'file' })

    await waitUntil(() => manager.getTasks().every((task) => task.status === 'error'))

    const byID = new Map(manager.getTasks().map((task) => [task.id, task]))
    expect(byID.get('err-1')?.error).toBe('目录超过打包大小限制。')
    expect(byID.get('err-2')?.error).toBe('登录已过期或尚未授权。')
    expect(byID.get('err-3')?.error).toBe('文件不存在。')
    expect(byID.get('err-4')?.error).toBe('下载失败（HTTP 500）')
    expect(onUnauthenticated).toHaveBeenCalledTimes(1)
    expect(createObjectURL).not.toHaveBeenCalled()
    expect(revokeObjectURL).not.toHaveBeenCalled()
    expect(saveObjectURL).not.toHaveBeenCalled()
    expect(errors).toHaveLength(4)
  })

  it('cancels an in-flight download via AbortController without saving or reporting error', async () => {
    const createObjectURL = vi.fn(() => 'blob:never')
    const saveObjectURL = vi.fn()
    const onError = vi.fn()
    const aborted = deferred<boolean>()
    let receivedSignal: AbortSignal | undefined

    const fetchImpl: typeof fetch = vi.fn(async (_input, init) => {
      receivedSignal = init?.signal ?? undefined
      return new Promise<Response>((_resolve, reject) => {
        init?.signal?.addEventListener(
          'abort',
          () => {
            aborted.resolve(true)
            reject(new DOMException('The operation was aborted.', 'AbortError'))
          },
          { once: true },
        )
      })
    })

    const manager = createDownloadManager({
      fetchImpl,
      createObjectURL,
      saveObjectURL,
      onError,
      createID: () => 'dl-cancel',
    })

    const id = manager.start({
      terminalID: 't1',
      host: 'prod',
      path: '/var/log/huge.tar.gz',
      kind: 'file',
    })
    expect(manager.pending('t1')).toBe(true)
    expect(manager.pendingCount()).toBe(1)

    manager.cancel(id)

    expect(receivedSignal?.aborted).toBe(true)
    await aborted.promise
    await waitUntil(() => manager.pendingCount() === 0)

    const [task] = manager.getTasks()
    expect(task.status).toBe('cancelled')
    expect(task.error).toBeUndefined()
    expect(createObjectURL).not.toHaveBeenCalled()
    expect(saveObjectURL).not.toHaveBeenCalled()
    expect(onError).not.toHaveBeenCalled()
  })

  it('clearFinished removes done/error/cancelled tasks and keeps active downloads', async () => {
    const pendingGate = deferred<Response>()
    const fetchImpl: typeof fetch = vi.fn(async (input) => {
      const url = String(input)
      if (url.includes('active')) {
        return pendingGate.promise
      }
      if (url.includes('done')) {
        return new Response(streamFromChunks([new TextEncoder().encode('ok')]), {
          status: 200,
          headers: { 'Content-Length': '2' },
        })
      }
      if (url.includes('error')) {
        return new Response(JSON.stringify({ error: { code: 'not_found', message: '未找到' } }), {
          status: 404,
        })
      }
      return new Promise<Response>(() => {
        // Stays pending until cancelled.
      })
    })

    let seq = 0
    const manager = createDownloadManager({
      fetchImpl,
      createObjectURL: () => 'blob:done',
      revokeObjectURL: () => undefined,
      saveObjectURL: () => undefined,
      createID: () => `task-${++seq}`,
    })

    manager.start({ terminalID: 't1', host: 'h1', path: '/active.bin', kind: 'file' })
    manager.start({ terminalID: 't1', host: 'h1', path: '/done.bin', kind: 'file' })
    manager.start({ terminalID: 't1', host: 'h1', path: '/error.bin', kind: 'file' })
    const cancelID = manager.start({
      terminalID: 't1',
      host: 'h1',
      path: '/cancelled.bin',
      kind: 'file',
    })
    manager.cancel(cancelID)

    await waitUntil(() => {
      const statuses = new Map(manager.getTasks().map((task) => [task.id, task.status]))
      return (
        statuses.get('task-2') === 'done' &&
        statuses.get('task-3') === 'error' &&
        statuses.get('task-4') === 'cancelled'
      )
    })

    manager.clearFinished()
    expect(manager.getTasks().map((task) => [task.id, task.status])).toEqual([
      ['task-1', 'downloading'],
    ])

    // Pure helper matches the same semantics.
    const sample: DownloadTask[] = [
      { id: '1', terminalID: 't', host: 'h', path: '/a', name: 'a', kind: 'file', loadedBytes: 0, totalBytes: null, percent: null, status: 'downloading' },
      { id: '2', terminalID: 't', host: 'h', path: '/b', name: 'b', kind: 'file', loadedBytes: 1, totalBytes: 1, percent: 100, status: 'done' },
      { id: '3', terminalID: 't', host: 'h', path: '/c', name: 'c', kind: 'file', loadedBytes: 0, totalBytes: null, percent: null, status: 'error', error: 'fail' },
      { id: '4', terminalID: 't', host: 'h', path: '/d', name: 'd', kind: 'archive', loadedBytes: 5, totalBytes: null, percent: null, status: 'cancelled' },
    ]
    expect(clearFinishedDownloads(sample).map((task) => task.id)).toEqual(['1'])

    pendingGate.resolve(new Response(streamFromChunks([]), { status: 200 }))
    await waitUntil(() => manager.pendingCount() === 0)
  })
})
