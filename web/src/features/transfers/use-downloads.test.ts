import { describe, expect, it, vi } from 'vitest'
import {
  DEFAULT_REVOKE_DELAY_MS,
  DEFAULT_STREAM_THRESHOLD_BYTES,
  clearFinishedDownloads,
  computeDownloadPercent,
  createDownloadManager,
  executeDownload,
  fallbackDownloadName,
  isTerminalDownloadStatus,
  parseContentDispositionFilename,
  parseContentLength,
  type DownloadTask,
} from './use-downloads'

function createRevokeScheduler() {
  const scheduled: Array<{ fn: () => void; delayMs: number; cancelled: boolean }> = []
  const scheduleRevoke = (fn: () => void, delayMs: number) => {
    const entry = { fn, delayMs, cancelled: false }
    scheduled.push(entry)
    return () => {
      entry.cancelled = true
    }
  }
  const flushAll = () => {
    for (const entry of scheduled) {
      if (!entry.cancelled) entry.fn()
    }
  }
  return { scheduled, scheduleRevoke, flushAll }
}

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

  it('treats handoff as a terminal download status', () => {
    expect(isTerminalDownloadStatus('downloading')).toBe(false)
    expect(isTerminalDownloadStatus('done')).toBe(true)
    expect(isTerminalDownloadStatus('handoff')).toBe(true)
    expect(isTerminalDownloadStatus('error')).toBe(true)
    expect(isTerminalDownloadStatus('cancelled')).toBe(true)
  })
})

describe('executeDownload & createDownloadManager', () => {
  it('streams 2xx download with Content-Length, reports increasing percentages, saves, and delays ObjectURL revoke', async () => {
    const encoder = new TextEncoder()
    const chunkA = encoder.encode('1234') // 4 bytes
    const chunkB = encoder.encode('567890') // 6 bytes
    let tick = 1000
    const createdURLs: string[] = []
    const revokedURLs: string[] = []
    const saved: Array<{ url: string; filename: string }> = []
    const capturedBlobs: Blob[] = []
    const progressUpdates: Array<{ percent: number | null; loadedBytes: number; name?: string }> = []
    const scheduler = createRevokeScheduler()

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
        scheduleRevoke: scheduler.scheduleRevoke,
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
    expect(revokedURLs).toEqual([])
    expect(scheduler.scheduled).toHaveLength(1)
    expect(scheduler.scheduled[0].delayMs).toBe(DEFAULT_REVOKE_DELAY_MS)
    scheduler.flushAll()
    scheduler.flushAll()
    expect(revokedURLs).toEqual(['blob:download-1'])
  })

  it('streams 2xx ZIP archive without Content-Length by loaded bytes, parses Content-Disposition, and delays ObjectURL revoke', async () => {
    const chunk1 = new Uint8Array(1024)
    const chunk2 = new Uint8Array(512)
    let tick = 0
    const loadedSequence: number[] = []
    const percentSequence: Array<number | null> = []
    const saved: Array<{ url: string; filename: string }> = []
    const revoked: string[] = []
    const scheduler = createRevokeScheduler()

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
        scheduleRevoke: scheduler.scheduleRevoke,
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
    expect(revoked).toEqual([])
    expect(scheduler.scheduled).toHaveLength(1)
    expect(scheduler.scheduled[0].delayMs).toBe(DEFAULT_REVOKE_DELAY_MS)
    scheduler.flushAll()
    expect(revoked).toEqual(['blob:archive-1'])
  })

  it('revokes ObjectURL immediately without scheduling a timer when saveObjectURL throws synchronously', async () => {
    const revokedURLs: string[] = []
    const scheduler = createRevokeScheduler()
    const fetchImpl: typeof fetch = vi.fn(
      async () => new Response(streamFromChunks([new TextEncoder().encode('data')]), { status: 200 }),
    )

    const result = await executeDownload(
      {
        url: '/api/v1/terminals/t1/download?path=%2Ftmp%2Ffail.txt',
        fallbackName: 'fail.txt',
        signal: new AbortController().signal,
      },
      {
        fetchImpl,
        createObjectURL: () => 'blob:save-throw',
        revokeObjectURL: (url) => {
          revokedURLs.push(url)
        },
        saveObjectURL: () => {
          throw new Error('click blocked')
        },
        scheduleRevoke: scheduler.scheduleRevoke,
      },
    )

    expect(result.status).toBe('error')
    expect(result.error).toBe('click blocked')
    expect(revokedURLs).toEqual(['blob:save-throw'])
    expect(scheduler.scheduled).toHaveLength(0)
  })

  it('flushes pending delayed ObjectURL revokes on manager.dispose() and manager.revokePending() without breaking StrictMode remounts', async () => {
    const revokedURLs: string[] = []
    const scheduler = createRevokeScheduler()
    let seq = 0
    const fetchImpl: typeof fetch = vi.fn(
      async () => new Response(streamFromChunks([new TextEncoder().encode('ok')]), { status: 200 }),
    )

    const manager = createDownloadManager({
      fetchImpl,
      createObjectURL: () => `blob:managed-${++seq}`,
      revokeObjectURL: (url) => {
        revokedURLs.push(url)
      },
      saveObjectURL: () => undefined,
      scheduleRevoke: scheduler.scheduleRevoke,
      createID: () => `job-${seq}`,
    })

    manager.start({ terminalID: 't1', host: 'h1', path: '/a.txt', kind: 'file' })
    await waitUntil(() => manager.pendingCount() === 0)
    expect(revokedURLs).toEqual([])
    expect(scheduler.scheduled).toHaveLength(1)

    // Simulating React StrictMode cleanup: revokes pending URL without permanently disposing.
    manager.revokePending()
    expect(revokedURLs).toEqual(['blob:managed-1'])
    expect(scheduler.scheduled[0].cancelled).toBe(true)

    // Manager remains usable after remount.
    manager.start({ terminalID: 't1', host: 'h1', path: '/b.txt', kind: 'file' })
    await waitUntil(() => manager.getTasks().length === 2 && manager.pendingCount() === 0)
    expect(revokedURLs).toEqual(['blob:managed-1'])
    expect(scheduler.scheduled).toHaveLength(2)

    manager.dispose()
    expect(revokedURLs).toEqual(['blob:managed-1', 'blob:managed-2'])
    expect(scheduler.scheduled[1].cancelled).toBe(true)

    // Even if a stale timer callback fires later, URLs are not revoked twice.
    for (const entry of scheduler.scheduled) entry.fn()
    expect(revokedURLs).toEqual(['blob:managed-1', 'blob:managed-2'])
  })

  it('falls back to direct browser download when Content-Length exceeds streamThresholdBytes', async () => {
    const largeSize = 300 * 1024 * 1024
    const cancelSpy = vi.fn(async () => undefined)
    const getReaderSpy = vi.fn()
    const body = {
      cancel: cancelSpy,
      getReader: getReaderSpy,
    } as unknown as ReadableStream<Uint8Array>
    const response = {
      ok: true,
      status: 200,
      headers: new Headers({
        'Content-Disposition': 'attachment; filename="backup.tar.gz"',
        'Content-Length': String(largeSize),
      }),
      body,
    } as unknown as Response

    const createObjectURL = vi.fn(() => 'blob:should-not-exist')
    const saveObjectURL = vi.fn()
    const saveDirectURL = vi.fn()

    expect(largeSize).toBeGreaterThan(DEFAULT_STREAM_THRESHOLD_BYTES)
    const result = await executeDownload(
      {
        url: '/api/v1/terminals/t1/download?path=%2Fbackups%2Fbackup.tar.gz',
        fallbackName: 'fallback.tar.gz',
        signal: new AbortController().signal,
      },
      {
        fetchImpl: vi.fn(async () => response),
        createObjectURL,
        saveObjectURL,
        saveDirectURL,
      },
    )

    expect(result).toEqual({
      status: 'handoff',
      name: 'backup.tar.gz',
      loadedBytes: 0,
      totalBytes: largeSize,
      percent: null,
    })
    expect(cancelSpy).toHaveBeenCalledTimes(1)
    expect(getReaderSpy).not.toHaveBeenCalled()
    expect(createObjectURL).not.toHaveBeenCalled()
    expect(saveObjectURL).not.toHaveBeenCalled()
    expect(saveDirectURL).toHaveBeenCalledWith(
      '/api/v1/terminals/t1/download?path=%2Fbackups%2Fbackup.tar.gz',
      'backup.tar.gz',
    )
  })

  it('falls back directly without buffering when request.size exceeds streamThresholdBytes', async () => {
    const largeSize = 300 * 1024 * 1024
    const fetchImpl = vi.fn()
    const createObjectURL = vi.fn(() => 'blob:should-not-exist')
    const saveObjectURL = vi.fn()
    const saveDirectURL = vi.fn()

    const manager = createDownloadManager({
      fetchImpl,
      createObjectURL,
      saveObjectURL,
      saveDirectURL,
      createID: () => 'large-1',
    })

    manager.start({
      terminalID: 't1',
      host: 'prod',
      path: '/var/backups/dump.sql.gz',
      kind: 'file',
      name: 'dump.sql.gz',
      size: largeSize,
    })

    await waitUntil(() => manager.pendingCount() === 0)
    const [task] = manager.getTasks()
    expect(task.status).toBe('handoff')
    expect(task.name).toBe('dump.sql.gz')
    expect(task.totalBytes).toBe(largeSize)
    expect(task.loadedBytes).toBe(0)
    expect(fetchImpl).not.toHaveBeenCalled()
    expect(createObjectURL).not.toHaveBeenCalled()
    expect(saveObjectURL).not.toHaveBeenCalled()
    expect(saveDirectURL).toHaveBeenCalledWith(
      '/api/v1/terminals/t1/download?path=%2Fvar%2Fbackups%2Fdump.sql.gz',
      'dump.sql.gz',
    )
  })

  it('streams large files directly to showSaveFilePicker writable with progress and without createObjectURL', async () => {
    const chunkA = new Uint8Array([1, 2, 3, 4])
    const chunkB = new Uint8Array([5, 6, 7, 8, 9, 10])
    const written: Uint8Array[] = []
    const writable = {
      write: vi.fn(async (chunk: Uint8Array) => {
        written.push(new Uint8Array(chunk))
      }),
      close: vi.fn(async () => undefined),
      abort: vi.fn(async () => undefined),
    }
    const showSaveFilePicker = vi.fn(async () => ({
      createWritable: vi.fn(async () => writable),
    }))
    const createObjectURL = vi.fn(() => 'blob:should-not-exist')
    const saveDirectURL = vi.fn()
    const progressUpdates: Array<{ loadedBytes: number; totalBytes: number | null; percent: number | null }> = []

    const result = await executeDownload(
      {
        url: '/api/v1/terminals/t1/download?path=%2Ftmp%2Fvideo.mp4',
        fallbackName: 'video.mp4',
        signal: new AbortController().signal,
        onProgress: (update) => progressUpdates.push(update),
      },
      {
        fetchImpl: vi.fn(
          async () =>
            new Response(streamFromChunks([chunkA, chunkB]), {
              status: 200,
              headers: {
                'Content-Disposition': 'attachment; filename="movie.mp4"',
                'Content-Length': '10',
              },
            }),
        ),
        streamThresholdBytes: 5,
        throttleMs: 0,
        showSaveFilePicker,
        createObjectURL,
        saveDirectURL,
      },
    )

    expect(result).toEqual({
      status: 'done',
      name: 'movie.mp4',
      loadedBytes: 10,
      totalBytes: 10,
      percent: 100,
    })
    expect(showSaveFilePicker).toHaveBeenCalledWith({ suggestedName: 'movie.mp4' })
    expect(written).toEqual([chunkA, chunkB])
    expect(writable.close).toHaveBeenCalledTimes(1)
    expect(writable.abort).not.toHaveBeenCalled()
    expect(createObjectURL).not.toHaveBeenCalled()
    expect(saveDirectURL).not.toHaveBeenCalled()
    expect(progressUpdates.map((item) => item.loadedBytes)).toEqual([0, 4, 10, 10])
    expect(progressUpdates.map((item) => item.percent)).toEqual([0, 40, 100, 100])
  })

  it('handles showSaveFilePicker cancel, gesture fallback, and mid-stream abort cleanly', async () => {
    const createBody = () => ({
      cancel: vi.fn(async () => undefined),
      getReader: vi.fn(),
    })

    // User cancels the post-response file picker -> 'cancelled' and stream cancelled without fallback.
    const cancelBody = createBody()
    const saveDirectURLOnCancel = vi.fn()
    const cancelledResult = await executeDownload(
      {
        url: '/api/v1/terminals/t1/download?path=%2Ftmp%2Fbig.bin',
        fallbackName: 'big.bin',
        signal: new AbortController().signal,
      },
      {
        streamThresholdBytes: 10,
        fetchImpl: vi.fn(
          async () =>
            ({
              ok: true,
              status: 200,
              headers: new Headers({ 'Content-Length': '1024' }),
              body: cancelBody,
            }) as unknown as Response,
        ),
        showSaveFilePicker: vi.fn(async () => {
          throw new DOMException('User cancelled', 'AbortError')
        }),
        saveDirectURL: saveDirectURLOnCancel,
      },
    )
    expect(cancelledResult.status).toBe('cancelled')
    expect(cancelBody.cancel).toHaveBeenCalledTimes(1)
    expect(saveDirectURLOnCancel).not.toHaveBeenCalled()

    // Non-abort error (e.g. missing user gesture) -> falls back to direct URL download.
    const fallbackBody = createBody()
    const saveDirectURLOnFallback = vi.fn()
    const fallbackResult = await executeDownload(
      {
        url: '/api/v1/terminals/t1/download?path=%2Ftmp%2Fbig.bin',
        fallbackName: 'big.bin',
        signal: new AbortController().signal,
      },
      {
        streamThresholdBytes: 10,
        fetchImpl: vi.fn(
          async () =>
            ({
              ok: true,
              status: 200,
              headers: new Headers({ 'Content-Length': '1024' }),
              body: fallbackBody,
            }) as unknown as Response,
        ),
        showSaveFilePicker: vi.fn(async () => {
          throw new Error('User activation required')
        }),
        saveDirectURL: saveDirectURLOnFallback,
      },
    )
    expect(fallbackResult.status).toBe('handoff')
    expect(fallbackBody.cancel).toHaveBeenCalledTimes(1)
    expect(saveDirectURLOnFallback).toHaveBeenCalledWith(
      '/api/v1/terminals/t1/download?path=%2Ftmp%2Fbig.bin',
      'big.bin',
    )

    // Mid-stream abort closes/aborts writable cleanly.
    const controller = new AbortController()
    const writable = {
      write: vi.fn(async () => {
        controller.abort()
      }),
      close: vi.fn(async () => undefined),
      abort: vi.fn(async () => undefined),
    }
    const abortResult = await executeDownload(
      {
        url: '/api/v1/terminals/t1/download?path=%2Ftmp%2Fbig.bin',
        fallbackName: 'big.bin',
        signal: controller.signal,
      },
      {
        streamThresholdBytes: 5,
        fetchImpl: vi.fn(
          async () =>
            new Response(
              streamFromChunks([new Uint8Array([1, 2, 3, 4]), new Uint8Array([5, 6, 7, 8])]),
              { status: 200, headers: { 'Content-Length': '8' } },
            ),
        ),
        showSaveFilePicker: vi.fn(async () => ({
          createWritable: vi.fn(async () => writable),
        })),
      },
    )
    expect(abortResult.status).toBe('cancelled')
    expect(writable.abort).toHaveBeenCalledTimes(1)
    expect(writable.close).not.toHaveBeenCalled()
  })

  it('opens showSaveFilePicker before fetching archive downloads and streams into the picked file', async () => {
    const events: string[] = []
    const written: Uint8Array[] = []
    const writable = {
      write: vi.fn(async (chunk: Uint8Array<ArrayBuffer>) => {
        written.push(new Uint8Array(chunk))
      }),
      close: vi.fn(async () => undefined),
      abort: vi.fn(async () => undefined),
    }
    const fetchImpl = vi.fn(async () => {
      events.push('fetch')
      return new Response(streamFromChunks([new Uint8Array([1, 2, 3])]), {
        status: 200,
        headers: { 'Content-Type': 'application/zip' },
      })
    })
    const showSaveFilePicker = vi.fn(async () => {
      events.push('picker')
      expect(fetchImpl).not.toHaveBeenCalled()
      return {
        createWritable: vi.fn(async () => {
          events.push('createWritable')
          return writable
        }),
      }
    })
    const saveDirectURL = vi.fn()
    const createObjectURL = vi.fn(() => 'blob:should-not-exist')

    const result = await executeDownload(
      {
        url: '/api/v1/terminals/t1/archive?path=%2Fopt%2Fproject',
        fallbackName: 'project.zip',
        contentType: 'application/zip',
        signal: new AbortController().signal,
      },
      {
        fetchImpl,
        showSaveFilePicker,
        createObjectURL,
        saveDirectURL,
      },
    )

    expect(result).toEqual({
      status: 'done',
      name: 'project.zip',
      loadedBytes: 3,
      totalBytes: null,
      percent: null,
    })
    expect(showSaveFilePicker).toHaveBeenCalledWith({ suggestedName: 'project.zip' })
    expect(events).toEqual(['picker', 'fetch', 'createWritable'])
    expect(written.map((chunk) => Array.from(chunk))).toEqual([[1, 2, 3]])
    expect(writable.close).toHaveBeenCalledTimes(1)
    expect(createObjectURL).not.toHaveBeenCalled()
    expect(saveDirectURL).not.toHaveBeenCalled()
  })

  it('opens showSaveFilePicker before fetching known large files and cancels without requesting when dismissed', async () => {
    const largeSize = 300 * 1024 * 1024
    const fetchImpl = vi.fn()
    const saveDirectURL = vi.fn()
    const showSaveFilePicker = vi.fn(async () => {
      expect(fetchImpl).not.toHaveBeenCalled()
      throw new DOMException('User cancelled', 'AbortError')
    })

    const result = await executeDownload(
      {
        url: '/api/v1/terminals/t1/download?path=%2Ftmp%2Fvideo.mp4',
        fallbackName: 'video.mp4',
        expectedSize: largeSize,
        signal: new AbortController().signal,
      },
      { fetchImpl, showSaveFilePicker, saveDirectURL },
    )

    expect(result).toEqual({
      status: 'cancelled',
      name: 'video.mp4',
      loadedBytes: 0,
      totalBytes: largeSize,
      percent: null,
    })
    expect(showSaveFilePicker).toHaveBeenCalledWith({ suggestedName: 'video.mp4' })
    expect(fetchImpl).not.toHaveBeenCalled()
    expect(saveDirectURL).not.toHaveBeenCalled()
  })

  it('falls back to a handoff without fetching when the pre-fetch picker rejects for large files or archives', async () => {
    const largeSize = 300 * 1024 * 1024
    const fetchImpl = vi.fn()
    const saveDirectURL = vi.fn()
    const showSaveFilePicker = vi.fn(async () => {
      expect(fetchImpl).not.toHaveBeenCalled()
      throw new Error('Must be handling a user gesture to show a file picker.')
    })

    const largeResult = await executeDownload(
      {
        url: '/api/v1/terminals/t1/download?path=%2Ftmp%2Fbackup.tar',
        fallbackName: 'backup.tar',
        expectedSize: largeSize,
        signal: new AbortController().signal,
      },
      { fetchImpl, showSaveFilePicker, saveDirectURL },
    )
    expect(largeResult).toEqual({
      status: 'handoff',
      name: 'backup.tar',
      loadedBytes: 0,
      totalBytes: largeSize,
      percent: null,
    })
    expect(saveDirectURL).toHaveBeenLastCalledWith(
      '/api/v1/terminals/t1/download?path=%2Ftmp%2Fbackup.tar',
      'backup.tar',
    )

    const archiveResult = await executeDownload(
      {
        url: '/api/v1/terminals/t1/archive?path=%2Fopt%2Fbig',
        fallbackName: 'big.zip',
        kind: 'archive',
        signal: new AbortController().signal,
      },
      { fetchImpl, showSaveFilePicker, saveDirectURL },
    )
    expect(archiveResult).toEqual({
      status: 'handoff',
      name: 'big.zip',
      loadedBytes: 0,
      totalBytes: null,
      percent: null,
    })
    expect(saveDirectURL).toHaveBeenLastCalledWith(
      '/api/v1/terminals/t1/archive?path=%2Fopt%2Fbig',
      'big.zip',
    )
    expect(fetchImpl).not.toHaveBeenCalled()
  })

  it('does not create a writable when a preopened picker download fails with an HTTP error', async () => {
    const createWritable = vi.fn()
    const result = await executeDownload(
      {
        url: '/api/v1/terminals/t1/archive?path=%2Fopt%2Ftoo-large',
        fallbackName: 'too-large.zip',
        kind: 'archive',
        signal: new AbortController().signal,
      },
      {
        fetchImpl: vi.fn(
          async () =>
            new Response(
              JSON.stringify({ error: { code: 'archive_too_large', message: '目录超过打包大小限制。' } }),
              { status: 413, headers: { 'Content-Type': 'application/json' } },
            ),
        ),
        showSaveFilePicker: vi.fn(async () => ({ createWritable })),
        saveDirectURL: vi.fn(),
      },
    )

    expect(result.status).toBe('error')
    expect(result.error).toBe('目录超过打包大小限制。')
    expect(createWritable).not.toHaveBeenCalled()
  })

  it('cancels the response reader and aborts writable when writable.write throws a non-abort error', async () => {
    const events: string[] = []
    let readCount = 0
    const readerCancel = vi.fn(async () => {
      events.push('reader.cancel')
    })
    const releaseLock = vi.fn(() => {
      events.push('reader.releaseLock')
    })
    const reader = {
      read: vi.fn(async () => {
        readCount += 1
        if (readCount === 1) {
          return { done: false, value: new Uint8Array([1, 2, 3, 4]) }
        }
        return { done: true, value: undefined }
      }),
      cancel: readerCancel,
      releaseLock,
    }
    const writable = {
      write: vi.fn(async () => {
        events.push('writable.write')
        throw new Error('No space left on device')
      }),
      close: vi.fn(async () => {
        events.push('writable.close')
      }),
      abort: vi.fn(async () => {
        events.push('writable.abort')
      }),
    }
    const createObjectURL = vi.fn(() => 'blob:should-not-exist')
    const saveDirectURL = vi.fn()

    const result = await executeDownload(
      {
        url: '/api/v1/terminals/t1/download?path=%2Ftmp%2Fbig.bin',
        fallbackName: 'big.bin',
        signal: new AbortController().signal,
      },
      {
        streamThresholdBytes: 2,
        fetchImpl: vi.fn(
          async () =>
            ({
              ok: true,
              status: 200,
              headers: new Headers({ 'Content-Length': '8' }),
              body: { getReader: () => reader },
            }) as unknown as Response,
        ),
        showSaveFilePicker: vi.fn(async () => ({
          createWritable: vi.fn(async () => writable),
        })),
        createObjectURL,
        saveDirectURL,
      },
    )

    expect(result.status).toBe('error')
    expect(result.error).toBe('No space left on device')
    expect(readerCancel).toHaveBeenCalledTimes(1)
    expect(writable.abort).toHaveBeenCalledTimes(1)
    expect(writable.close).not.toHaveBeenCalled()
    expect(releaseLock).toHaveBeenCalledTimes(1)
    expect(events).toEqual([
      'writable.write',
      'reader.cancel',
      'writable.abort',
      'reader.releaseLock',
    ])
    expect(createObjectURL).not.toHaveBeenCalled()
    expect(saveDirectURL).not.toHaveBeenCalled()
  })

  it('keeps expectedSize consistent across Blob branch progress and result when Content-Length is omitted', async () => {
    const chunkA = new Uint8Array([1, 2, 3, 4])
    const chunkB = new Uint8Array([5, 6, 7, 8, 9, 10])
    const progressUpdates: Array<{ loadedBytes: number; totalBytes: number | null; percent: number | null }> = []
    const scheduler = createRevokeScheduler()

    const result = await executeDownload(
      {
        url: '/api/v1/terminals/t1/download?path=%2Ftmp%2Fsmall.bin',
        fallbackName: 'small.bin',
        expectedSize: 10,
        signal: new AbortController().signal,
        onProgress: (update) => {
          progressUpdates.push(update)
        },
      },
      {
        streamThresholdBytes: 100,
        throttleMs: 0,
        fetchImpl: vi.fn(
          async () =>
            new Response(streamFromChunks([chunkA, chunkB]), {
              status: 200,
              headers: { 'Content-Type': 'application/octet-stream' },
            }),
        ),
        createObjectURL: () => 'blob:small-1',
        revokeObjectURL: () => undefined,
        saveObjectURL: () => undefined,
        scheduleRevoke: scheduler.scheduleRevoke,
      },
    )

    expect(result).toEqual({
      status: 'done',
      name: 'small.bin',
      loadedBytes: 10,
      totalBytes: 10,
      percent: 100,
    })
    expect(progressUpdates.map((item) => item.totalBytes)).toEqual([10, 10, 10, 10])
    expect(progressUpdates.map((item) => item.loadedBytes)).toEqual([0, 4, 10, 10])
    expect(progressUpdates.map((item) => item.percent)).toEqual([0, 40, 100, 100])
  })

  it('falls back to direct download mid-stream when an unknown-size stream exceeds streamThresholdBytes', async () => {
    const events: string[] = []
    const chunks = [new Uint8Array(6), new Uint8Array(4), new Uint8Array(1), new Uint8Array(4)]
    let readCount = 0
    const readerCancel = vi.fn(async () => {
      events.push('reader.cancel')
    })
    const releaseLock = vi.fn(() => {
      events.push('reader.releaseLock')
    })
    const reader = {
      read: vi.fn(async () => {
        const index = readCount
        readCount += 1
        events.push(`reader.read:${index + 1}`)
        if (index < chunks.length) {
          return { done: false, value: chunks[index] }
        }
        return { done: true, value: undefined }
      }),
      cancel: readerCancel,
      releaseLock,
    }
    const bodyCancel = vi.fn(async () => {
      events.push('body.cancel')
      throw new TypeError('Cannot cancel a locked stream')
    })
    const createObjectURL = vi.fn(() => 'blob:should-not-exist')
    const saveObjectURL = vi.fn()
    const saveDirectURL = vi.fn(() => {
      events.push('saveDirectURL')
    })
    const showSaveFilePicker = vi.fn()

    const result = await executeDownload(
      {
        url: '/api/v1/terminals/t1/download?path=%2Fopt%2Fbig',
        fallbackName: 'fallback.zip',
        signal: new AbortController().signal,
      },
      {
        streamThresholdBytes: 10,
        throttleMs: 0,
        fetchImpl: vi.fn(
          async () =>
            ({
              ok: true,
              status: 200,
              headers: new Headers({
                'Content-Type': 'application/zip',
                'Content-Disposition': 'attachment; filename="folder.zip"',
              }),
              body: {
                getReader: () => reader,
                cancel: bodyCancel,
              },
            }) as unknown as Response,
        ),
        showSaveFilePicker,
        createObjectURL,
        saveObjectURL,
        saveDirectURL,
      },
    )

    expect(result).toEqual({
      status: 'handoff',
      name: 'folder.zip',
      loadedBytes: 0,
      totalBytes: null,
      percent: null,
    })
    expect(readCount).toBe(3)
    expect(readerCancel).toHaveBeenCalledTimes(1)
    expect(bodyCancel).not.toHaveBeenCalled()
    expect(releaseLock).toHaveBeenCalledTimes(1)
    expect(showSaveFilePicker).not.toHaveBeenCalled()
    expect(createObjectURL).not.toHaveBeenCalled()
    expect(saveObjectURL).not.toHaveBeenCalled()
    expect(saveDirectURL).toHaveBeenCalledWith(
      '/api/v1/terminals/t1/download?path=%2Fopt%2Fbig',
      'folder.zip',
    )
    expect(events).toEqual([
      'reader.read:1',
      'reader.read:2',
      'reader.read:3',
      'reader.cancel',
      'saveDirectURL',
      'reader.releaseLock',
    ])
  })

  it('returns cancelled instead of falling back when aborted while crossing streamThresholdBytes', async () => {
    const controller = new AbortController()
    let readCount = 0
    const readerCancel = vi.fn(async () => undefined)
    const releaseLock = vi.fn()
    const reader = {
      read: vi.fn(async () => {
        readCount += 1
        if (readCount === 1) {
          controller.abort()
          return { done: false, value: new Uint8Array(12) }
        }
        return { done: true, value: undefined }
      }),
      cancel: readerCancel,
      releaseLock,
    }
    const createObjectURL = vi.fn(() => 'blob:should-not-exist')
    const saveObjectURL = vi.fn()
    const saveDirectURL = vi.fn()

    const result = await executeDownload(
      {
        url: '/api/v1/terminals/t1/archive?path=%2Fopt%2Fbig',
        fallbackName: 'folder.zip',
        signal: controller.signal,
      },
      {
        streamThresholdBytes: 10,
        fetchImpl: vi.fn(
          async () =>
            ({
              ok: true,
              status: 200,
              headers: new Headers({ 'Content-Type': 'application/zip' }),
              body: { getReader: () => reader },
            }) as unknown as Response,
        ),
        createObjectURL,
        saveObjectURL,
        saveDirectURL,
      },
    )

    expect(result).toEqual({
      status: 'cancelled',
      name: 'folder.zip',
      loadedBytes: 12,
      totalBytes: null,
      percent: null,
    })
    expect(readCount).toBe(1)
    expect(readerCancel).toHaveBeenCalled()
    expect(releaseLock).toHaveBeenCalledTimes(1)
    expect(saveDirectURL).not.toHaveBeenCalled()
    expect(createObjectURL).not.toHaveBeenCalled()
    expect(saveObjectURL).not.toHaveBeenCalled()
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

  it('tracks archive handoff as a terminal task that clearFinished removes', async () => {
    const fetchImpl = vi.fn()
    const saveDirectURL = vi.fn()
    const showSaveFilePicker = vi.fn(async () => {
      throw new Error('File picker unavailable')
    })
    const manager = createDownloadManager({
      fetchImpl,
      showSaveFilePicker,
      saveDirectURL,
      createID: () => 'handoff-1',
    })

    manager.start({ terminalID: 't1', host: 'h1', path: '/opt/project', kind: 'archive' })
    await waitUntil(() => manager.getTasks()[0]?.status === 'handoff')

    expect(manager.getTasks()[0]).toMatchObject({
      id: 'handoff-1',
      name: 'project.zip',
      kind: 'archive',
      status: 'handoff',
    })
    expect(manager.pendingCount()).toBe(0)
    expect(manager.pending('t1')).toBe(false)
    expect(fetchImpl).not.toHaveBeenCalled()
    expect(showSaveFilePicker).toHaveBeenCalledWith({ suggestedName: 'project.zip' })
    expect(saveDirectURL).toHaveBeenCalledWith(
      '/api/v1/terminals/t1/archive?path=%2Fopt%2Fproject',
      'project.zip',
    )

    manager.clearFinished()
    expect(manager.getTasks()).toEqual([])
    manager.dispose()
  })

  it('clearFinished removes done/handoff/error/cancelled tasks and keeps active downloads', async () => {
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
    const scheduler = createRevokeScheduler()
    const manager = createDownloadManager({
      fetchImpl,
      createObjectURL: () => 'blob:done',
      revokeObjectURL: () => undefined,
      saveObjectURL: () => undefined,
      scheduleRevoke: scheduler.scheduleRevoke,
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
      { id: '5', terminalID: 't', host: 'h', path: '/e', name: 'e', kind: 'file', loadedBytes: 0, totalBytes: 10, percent: null, status: 'handoff' },
    ]
    expect(clearFinishedDownloads(sample).map((task) => task.id)).toEqual(['1'])

    pendingGate.resolve(new Response(streamFromChunks([]), { status: 200 }))
    await waitUntil(() => manager.pendingCount() === 0)
    manager.dispose()
  })
})
