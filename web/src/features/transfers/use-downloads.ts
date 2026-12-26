import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { ApiError, api, apiError, messageOf } from '../../shared/api/client'

export type DownloadKind = 'file' | 'archive'
export type DownloadStatus = 'downloading' | 'done' | 'handoff' | 'error' | 'cancelled'

export interface DownloadTask {
  id: string
  terminalID: string
  host: string
  path: string
  name: string
  kind: DownloadKind
  loadedBytes: number
  totalBytes: number | null
  percent: number | null
  status: DownloadStatus
  error?: string
}

export interface DownloadRequest {
  terminalID: string
  host: string
  path: string
  kind: DownloadKind
  name?: string
  size?: number
}

export interface DownloadProgressUpdate {
  name?: string
  loadedBytes: number
  totalBytes: number | null
  percent: number | null
}

export interface SaveFileWritableStreamLike {
  write: (chunk: Uint8Array<ArrayBuffer>) => Promise<void>
  close: () => Promise<void>
  abort?: (reason?: unknown) => Promise<void>
}

export interface SaveFileHandleLike {
  createWritable: () => Promise<SaveFileWritableStreamLike>
}

export type ShowSaveFilePickerFn = (options?: {
  suggestedName?: string
}) => Promise<SaveFileHandleLike>

export interface DownloadExecutorDeps {
  fetchImpl?: typeof fetch
  createObjectURL?: (blob: Blob) => string
  revokeObjectURL?: (url: string) => void
  saveObjectURL?: (url: string, filename: string) => void
  saveDirectURL?: (url: string, filename: string) => void
  showSaveFilePicker?: ShowSaveFilePickerFn
  revokeDelayMs?: number
  scheduleRevoke?: (fn: () => void, delayMs: number) => () => void
  streamThresholdBytes?: number
  now?: () => number
  throttleMs?: number
  onUnauthenticated?: () => void
}

export interface ExecuteDownloadParams {
  url: string
  fallbackName: string
  contentType?: string
  expectedSize?: number
  kind?: DownloadKind
  signal: AbortSignal
  onProgress?: (update: DownloadProgressUpdate) => void
}

export interface ExecuteDownloadResult {
  status: 'done' | 'handoff' | 'cancelled' | 'error'
  name: string
  loadedBytes: number
  totalBytes: number | null
  percent: number | null
  error?: string
  errorCode?: string
}

export interface DownloadManagerOptions extends DownloadExecutorDeps {
  resolveURL?: (request: DownloadRequest) => string
  createID?: () => string
  onError?: (task: DownloadTask, error: string) => void
}

export interface DownloadManager {
  start: (request: DownloadRequest) => string
  cancel: (id: string) => void
  cancelAll: () => void
  clearFinished: () => void
  revokePending: () => void
  dispose: () => void
  getTasks: () => DownloadTask[]
  pending: (terminalID?: string) => boolean
  pendingCount: () => number
  subscribe: (listener: (tasks: DownloadTask[]) => void) => () => void
}

const DEFAULT_THROTTLE_MS = 120
export const DEFAULT_REVOKE_DELAY_MS = 60_000
export const DEFAULT_STREAM_THRESHOLD_BYTES = 256 * 1024 * 1024

function sanitizeFilename(value: string): string | null {
  const trimmed = value.trim()
  if (!trimmed) return null
  const base = trimmed.replace(/^.*[\\/]/, '').trim()
  if (!base || base === '.' || base === '..') return null
  return base
}

export function remoteBaseName(path: string): string {
  const trimmed = path.replace(/\/+$/, '')
  if (!trimmed || trimmed === '/') return ''
  const lastSlash = trimmed.lastIndexOf('/')
  return lastSlash >= 0 ? trimmed.slice(lastSlash + 1) : trimmed
}

export function fallbackDownloadName(path: string, kind: DownloadKind, hint?: string): string {
  const candidate = hint?.trim() || remoteBaseName(path)
  if (kind === 'archive') {
    const base = candidate || 'archive'
    return base.toLowerCase().endsWith('.zip') ? base : `${base}.zip`
  }
  return candidate || 'download'
}

export function parseContentDispositionFilename(header: string | null): string | null {
  if (!header) return null
  const extMatch = header.match(/(?:^|;)\s*filename\*\s*=\s*(?:"([^"]*)"|([^;]*))/i)
  if (extMatch) {
    const raw = (extMatch[1] ?? extMatch[2] ?? '').trim()
    const parts = raw.match(/^[^']*'[^']*'(.*)$/)
    if (parts) {
      try {
        const decoded = sanitizeFilename(decodeURIComponent(parts[1]))
        if (decoded) return decoded
      } catch {
        // Ignore malformed percent-encoding and fall back to plain filename.
      }
    }
  }
  const plainMatch = header.match(/(?:^|;)\s*filename\s*=\s*(?:"((?:\\.|[^"\\])*)"|([^;]*))/i)
  if (plainMatch) {
    const raw =
      plainMatch[1] !== undefined
        ? plainMatch[1].replace(/\\(.)/g, '$1').trim()
        : (plainMatch[2] ?? '').trim()
    const cleaned = sanitizeFilename(raw)
    if (cleaned) return cleaned
  }
  return null
}

export function parseContentLength(header: string | null): number | null {
  if (!header) return null
  const trimmed = header.trim()
  if (!/^\d+$/.test(trimmed)) return null
  const parsed = Number(trimmed)
  if (!Number.isSafeInteger(parsed) || parsed <= 0) return null
  return parsed
}

export function computeDownloadPercent(loadedBytes: number, totalBytes: number | null): number | null {
  if (totalBytes === null || totalBytes <= 0) return null
  return Math.min(100, Math.max(0, Math.round((loadedBytes / totalBytes) * 100)))
}

export function isActiveDownload(task: DownloadTask): boolean {
  return task.status === 'downloading'
}

export function isTerminalDownloadStatus(status: DownloadStatus): boolean {
  return status === 'done' || status === 'handoff' || status === 'error' || status === 'cancelled'
}

export function isFinishedDownload(task: DownloadTask): boolean {
  return isTerminalDownloadStatus(task.status)
}

export function clearFinishedDownloads(tasks: readonly DownloadTask[]): DownloadTask[] {
  return tasks.filter((task) => !isFinishedDownload(task))
}

export function hasPendingDownloads(
  tasks: readonly DownloadTask[],
  terminalID?: string,
): boolean {
  return tasks.some(
    (task) => (!terminalID || task.terminalID === terminalID) && isActiveDownload(task),
  )
}

export function isAbortError(error: unknown, signal?: AbortSignal): boolean {
  if (signal?.aborted) return true
  if (typeof DOMException !== 'undefined' && error instanceof DOMException && error.name === 'AbortError') {
    return true
  }
  return error instanceof Error && error.name === 'AbortError'
}

export async function parseDownloadError(response: Response): Promise<ApiError> {
  const fallback = `下载失败（HTTP ${response.status}）`
  let payload: unknown = null
  const raw = await response.text()
  if (raw.trim()) {
    try {
      payload = JSON.parse(raw)
    } catch {
      payload = null
    }
  }
  return apiError(payload, fallback)
}

function triggerBrowserDownload(objectURL: string, filename: string) {
  const anchor = document.createElement('a')
  anchor.href = objectURL
  anchor.download = filename
  anchor.style.display = 'none'
  document.body.appendChild(anchor)
  anchor.click()
  anchor.remove()
}

function defaultScheduleRevoke(fn: () => void, delayMs: number): () => void {
  const timer = setTimeout(fn, delayMs)
  return () => clearTimeout(timer)
}

function getDefaultShowSaveFilePicker(): ShowSaveFilePickerFn | undefined {
  if (typeof window === 'undefined') return undefined
  const candidate = (window as unknown as { showSaveFilePicker?: unknown }).showSaveFilePicker
  if (typeof candidate !== 'function') return undefined
  return (options) => (candidate as ShowSaveFilePickerFn).call(window, options)
}

async function discardWritable(writable: SaveFileWritableStreamLike): Promise<void> {
  try {
    if (typeof writable.abort === 'function') {
      await writable.abort()
    } else {
      await writable.close()
    }
  } catch {
    // Ignore cleanup failures after abort or write errors.
  }
}

function normalizeExpectedSize(value: number | undefined): number | null {
  if (typeof value !== 'number' || !Number.isFinite(value) || value <= 0) return null
  return value
}

function defaultOnUnauthenticated() {
  if (typeof window !== 'undefined') {
    window.dispatchEvent(new Event('workbench:unauthenticated'))
  }
}

function defaultResolveURL(request: DownloadRequest): string {
  return request.kind === 'archive'
    ? api.archiveURL(request.terminalID, request.path)
    : api.downloadURL(request.terminalID, request.path)
}

export async function executeDownload(
  params: ExecuteDownloadParams,
  deps: DownloadExecutorDeps = {},
): Promise<ExecuteDownloadResult> {
  const { url, fallbackName, contentType, expectedSize, kind, signal, onProgress } = params
  const fetchImpl = deps.fetchImpl ?? fetch
  const createObjectURL = deps.createObjectURL ?? ((blob: Blob) => URL.createObjectURL(blob))
  const revokeObjectURL = deps.revokeObjectURL ?? ((objectURL: string) => URL.revokeObjectURL(objectURL))
  const saveObjectURL = deps.saveObjectURL ?? triggerBrowserDownload
  const saveDirectURL = deps.saveDirectURL ?? triggerBrowserDownload
  const showSaveFilePicker = deps.showSaveFilePicker ?? getDefaultShowSaveFilePicker()
  const revokeDelayMs = deps.revokeDelayMs ?? DEFAULT_REVOKE_DELAY_MS
  const scheduleRevoke = deps.scheduleRevoke ?? defaultScheduleRevoke
  const streamThresholdBytes = deps.streamThresholdBytes ?? DEFAULT_STREAM_THRESHOLD_BYTES
  const now = deps.now ?? (() => Date.now())
  const throttleMs = deps.throttleMs ?? DEFAULT_THROTTLE_MS
  const onUnauthenticated = deps.onUnauthenticated ?? defaultOnUnauthenticated

  const fallbackToDirectDownload = async (
    body: ReadableStream<Uint8Array> | null,
    targetName: string,
    targetTotalBytes: number | null,
  ): Promise<ExecuteDownloadResult> => {
    if (body) {
      await body.cancel().catch(() => undefined)
    }
    try {
      saveDirectURL(url, targetName)
    } catch (error) {
      return {
        status: 'error',
        name: targetName,
        loadedBytes: 0,
        totalBytes: targetTotalBytes,
        percent: null,
        error: messageOf(error),
      }
    }
    return {
      status: 'handoff',
      name: targetName,
      loadedBytes: 0,
      totalBytes: targetTotalBytes,
      percent: null,
    }
  }

  if (signal.aborted) {
    return {
      status: 'cancelled',
      name: fallbackName,
      loadedBytes: 0,
      totalBytes: null,
      percent: null,
    }
  }

  const knownExpectedSize = normalizeExpectedSize(expectedSize)
  const isArchiveDownload = kind === 'archive' || url.includes('/archive')
  const prefersPreopenedPicker =
    (knownExpectedSize !== null && knownExpectedSize > streamThresholdBytes) || isArchiveDownload
  if (knownExpectedSize !== null && knownExpectedSize > streamThresholdBytes && !showSaveFilePicker) {
    onProgress?.({
      name: fallbackName,
      loadedBytes: 0,
      totalBytes: knownExpectedSize,
      percent: null,
    })
    return fallbackToDirectDownload(null, fallbackName, knownExpectedSize)
  }

  let preopenedHandle: SaveFileHandleLike | null = null
  if (prefersPreopenedPicker && showSaveFilePicker) {
    try {
      // Call the picker before the first await so the transient user activation
      // from the click that started the download is still valid. Otherwise the
      // picker rejects after the network round trip and the fallback downloads
      // the payload a second time.
      preopenedHandle = await showSaveFilePicker({ suggestedName: fallbackName })
      if (signal.aborted) {
        return {
          status: 'cancelled',
          name: fallbackName,
          loadedBytes: 0,
          totalBytes: knownExpectedSize,
          percent: null,
        }
      }
    } catch (error) {
      if (isAbortError(error, signal)) {
        return {
          status: 'cancelled',
          name: fallbackName,
          loadedBytes: 0,
          totalBytes: knownExpectedSize,
          percent: null,
        }
      }
      onProgress?.({
        name: fallbackName,
        loadedBytes: 0,
        totalBytes: knownExpectedSize,
        percent: null,
      })
      return fallbackToDirectDownload(null, fallbackName, knownExpectedSize)
    }
  }

  let response: Response
  try {
    response = await fetchImpl(url, { credentials: 'same-origin', signal })
  } catch (error) {
    if (isAbortError(error, signal)) {
      return {
        status: 'cancelled',
        name: fallbackName,
        loadedBytes: 0,
        totalBytes: null,
        percent: null,
      }
    }
    return {
      status: 'error',
      name: fallbackName,
      loadedBytes: 0,
      totalBytes: null,
      percent: null,
      error: messageOf(error),
    }
  }

  if (!response.ok) {
    if (signal.aborted) {
      return {
        status: 'cancelled',
        name: fallbackName,
        loadedBytes: 0,
        totalBytes: null,
        percent: null,
      }
    }
    let problem: ApiError
    try {
      problem = await parseDownloadError(response)
    } catch (error) {
      if (isAbortError(error, signal)) {
        return {
          status: 'cancelled',
          name: fallbackName,
          loadedBytes: 0,
          totalBytes: null,
          percent: null,
        }
      }
      problem = new ApiError('network_error', `下载失败（HTTP ${response.status}）`)
    }
    if (signal.aborted) {
      return {
        status: 'cancelled',
        name: fallbackName,
        loadedBytes: 0,
        totalBytes: null,
        percent: null,
      }
    }
    if (problem.code === 'unauthenticated') {
      onUnauthenticated()
    }
    return {
      status: 'error',
      name: fallbackName,
      loadedBytes: 0,
      totalBytes: null,
      percent: null,
      error: problem.message,
      errorCode: problem.code,
    }
  }

  const filename =
    parseContentDispositionFilename(response.headers.get('Content-Disposition')) ?? fallbackName
  const totalBytes = parseContentLength(response.headers.get('Content-Length'))
  const effectiveTotalBytes = totalBytes ?? knownExpectedSize
  const mimeType = response.headers.get('Content-Type') || contentType || 'application/octet-stream'

  let loadedBytes = 0
  onProgress?.({
    name: filename,
    loadedBytes: 0,
    totalBytes: effectiveTotalBytes,
    percent: computeDownloadPercent(0, effectiveTotalBytes),
  })

  const exceedsStreamThreshold =
    (knownExpectedSize !== null && knownExpectedSize > streamThresholdBytes) ||
    (totalBytes !== null && totalBytes > streamThresholdBytes)

  const shouldStreamToPicker =
    response.body !== null &&
    (preopenedHandle !== null || (exceedsStreamThreshold && showSaveFilePicker !== undefined))

  if (shouldStreamToPicker && response.body) {
    let writable: SaveFileWritableStreamLike | null = null
    try {
      let fileHandle = preopenedHandle
      if (!fileHandle) {
        if (!showSaveFilePicker) {
          return fallbackToDirectDownload(response.body, filename, effectiveTotalBytes)
        }
        fileHandle = await showSaveFilePicker({ suggestedName: filename })
      }
      if (signal.aborted) {
        await response.body.cancel().catch(() => undefined)
        return {
          status: 'cancelled',
          name: filename,
          loadedBytes: 0,
          totalBytes: effectiveTotalBytes,
          percent: computeDownloadPercent(0, effectiveTotalBytes),
        }
      }
      writable = await fileHandle.createWritable()
      if (signal.aborted) {
        await discardWritable(writable)
        await response.body.cancel().catch(() => undefined)
        return {
          status: 'cancelled',
          name: filename,
          loadedBytes: 0,
          totalBytes: effectiveTotalBytes,
          percent: computeDownloadPercent(0, effectiveTotalBytes),
        }
      }
    } catch (error) {
      if (writable) await discardWritable(writable)
      if (isAbortError(error, signal)) {
        await response.body.cancel().catch(() => undefined)
        return {
          status: 'cancelled',
          name: filename,
          loadedBytes: 0,
          totalBytes: effectiveTotalBytes,
          percent: computeDownloadPercent(0, effectiveTotalBytes),
        }
      }
      return fallbackToDirectDownload(response.body, filename, effectiveTotalBytes)
    }

    const reader = response.body.getReader()
    let lastPublish = 0
    const abortReader = () => {
      void reader.cancel().catch(() => undefined)
    }
    signal.addEventListener('abort', abortReader, { once: true })
    let finished = false
    try {
      while (true) {
        if (signal.aborted) {
          await reader.cancel().catch(() => undefined)
          await discardWritable(writable)
          return {
            status: 'cancelled',
            name: filename,
            loadedBytes,
            totalBytes: effectiveTotalBytes,
            percent: computeDownloadPercent(loadedBytes, effectiveTotalBytes),
          }
        }
        const { done, value } = await reader.read()
        if (done) break
        if (value && value.byteLength > 0) {
          await writable.write(new Uint8Array(value))
          loadedBytes += value.byteLength
          const percent = computeDownloadPercent(loadedBytes, effectiveTotalBytes)
          const currentTime = now()
          if (percent === 100 || lastPublish === 0 || currentTime - lastPublish >= throttleMs) {
            lastPublish = currentTime
            onProgress?.({ name: filename, loadedBytes, totalBytes: effectiveTotalBytes, percent })
          }
        }
      }
      if (signal.aborted) {
        await discardWritable(writable)
        return {
          status: 'cancelled',
          name: filename,
          loadedBytes,
          totalBytes: effectiveTotalBytes,
          percent: computeDownloadPercent(loadedBytes, effectiveTotalBytes),
        }
      }
      await writable.close()
      finished = true
    } catch (error) {
      if (!finished) {
        await reader.cancel().catch(() => undefined)
        await discardWritable(writable)
      }
      if (isAbortError(error, signal)) {
        return {
          status: 'cancelled',
          name: filename,
          loadedBytes,
          totalBytes: effectiveTotalBytes,
          percent: computeDownloadPercent(loadedBytes, effectiveTotalBytes),
        }
      }
      return {
        status: 'error',
        name: filename,
        loadedBytes,
        totalBytes: effectiveTotalBytes,
        percent: computeDownloadPercent(loadedBytes, effectiveTotalBytes),
        error: messageOf(error),
      }
    } finally {
      signal.removeEventListener('abort', abortReader)
      try {
        reader.releaseLock()
      } catch {
        // Ignore lock release errors after cancellation.
      }
    }

    const finalPercent = computeDownloadPercent(loadedBytes, effectiveTotalBytes)
    onProgress?.({ name: filename, loadedBytes, totalBytes: effectiveTotalBytes, percent: finalPercent })
    return {
      status: 'done',
      name: filename,
      loadedBytes,
      totalBytes: effectiveTotalBytes,
      percent: finalPercent,
    }
  }

  if (exceedsStreamThreshold) {
    return fallbackToDirectDownload(response.body, filename, effectiveTotalBytes)
  }

  let blob: Blob
  try {
    if (response.body) {
      const reader = response.body.getReader()
      const chunks: BlobPart[] = []
      let lastPublish = 0
      const abortReader = () => {
        void reader.cancel().catch(() => undefined)
      }
      signal.addEventListener('abort', abortReader, { once: true })
      try {
        while (true) {
          if (signal.aborted) {
            await reader.cancel().catch(() => undefined)
            return {
              status: 'cancelled',
              name: filename,
              loadedBytes,
              totalBytes: effectiveTotalBytes,
              percent: computeDownloadPercent(loadedBytes, effectiveTotalBytes),
            }
          }
          const { done, value } = await reader.read()
          if (done) break
          if (value && value.byteLength > 0) {
            loadedBytes += value.byteLength
            if (loadedBytes > streamThresholdBytes) {
              chunks.length = 0
              await reader.cancel().catch(() => undefined)
              if (signal.aborted) {
                return {
                  status: 'cancelled',
                  name: filename,
                  loadedBytes,
                  totalBytes: effectiveTotalBytes,
                  percent: computeDownloadPercent(loadedBytes, effectiveTotalBytes),
                }
              }
              return fallbackToDirectDownload(null, filename, effectiveTotalBytes)
            }
            chunks.push(new Uint8Array(value))
            const percent = computeDownloadPercent(loadedBytes, effectiveTotalBytes)
            const currentTime = now()
            if (percent === 100 || lastPublish === 0 || currentTime - lastPublish >= throttleMs) {
              lastPublish = currentTime
              onProgress?.({ name: filename, loadedBytes, totalBytes: effectiveTotalBytes, percent })
            }
          }
        }
      } finally {
        signal.removeEventListener('abort', abortReader)
        try {
          reader.releaseLock()
        } catch {
          // Ignore lock release errors after cancellation.
        }
      }
      blob = new Blob(chunks, { type: mimeType })
    } else {
      blob = await response.blob()
      if (signal.aborted) {
        return {
          status: 'cancelled',
          name: filename,
          loadedBytes: 0,
          totalBytes: effectiveTotalBytes,
          percent: computeDownloadPercent(0, effectiveTotalBytes),
        }
      }
      loadedBytes = blob.size
    }
  } catch (error) {
    if (isAbortError(error, signal)) {
      return {
        status: 'cancelled',
        name: filename,
        loadedBytes,
        totalBytes: effectiveTotalBytes,
        percent: computeDownloadPercent(loadedBytes, effectiveTotalBytes),
      }
    }
    return {
      status: 'error',
      name: filename,
      loadedBytes,
      totalBytes: effectiveTotalBytes,
      percent: computeDownloadPercent(loadedBytes, effectiveTotalBytes),
      error: messageOf(error),
    }
  }

  if (signal.aborted) {
    return {
      status: 'cancelled',
      name: filename,
      loadedBytes,
      totalBytes: effectiveTotalBytes,
      percent: computeDownloadPercent(loadedBytes, effectiveTotalBytes),
    }
  }

  const finalPercent = computeDownloadPercent(loadedBytes, effectiveTotalBytes)
  onProgress?.({ name: filename, loadedBytes, totalBytes: effectiveTotalBytes, percent: finalPercent })

  let objectURL: string | null = null
  let revoked = false
  const revokeOnce = () => {
    if (objectURL === null || revoked) return
    revoked = true
    revokeObjectURL(objectURL)
  }

  try {
    objectURL = createObjectURL(blob)
    saveObjectURL(objectURL, filename)
  } catch (error) {
    revokeOnce()
    return {
      status: 'error',
      name: filename,
      loadedBytes,
      totalBytes: effectiveTotalBytes,
      percent: finalPercent,
      error: messageOf(error),
    }
  }

  // Keep the object URL alive past the synthetic anchor click so Safari and
  // Firefox do not abort the download before reading the blob.
  scheduleRevoke(revokeOnce, Math.max(0, revokeDelayMs))

  return {
    status: 'done',
    name: filename,
    loadedBytes,
    totalBytes: effectiveTotalBytes,
    percent: finalPercent,
  }
}

type DownloadJob = {
  task: DownloadTask
  abort?: AbortController
}

export function createDownloadManager(options: DownloadManagerOptions = {}): DownloadManager {
  const jobs = new Map<string, DownloadJob>()
  const listeners = new Set<(tasks: DownloadTask[]) => void>()
  const trackedRevokes = new Set<() => void>()
  const resolveURL = options.resolveURL ?? defaultResolveURL
  const createID = options.createID ?? (() => crypto.randomUUID())
  const baseScheduleRevoke = options.scheduleRevoke ?? defaultScheduleRevoke
  let disposed = false

  const scheduleTrackedRevoke = (fn: () => void, delayMs: number): (() => void) => {
    if (disposed) {
      fn()
      return () => undefined
    }
    let active = true
    let cancelTimer: () => void = () => undefined
    const flush = () => {
      if (!active) return
      active = false
      trackedRevokes.delete(flush)
      cancelTimer()
      fn()
    }
    const cancel = () => {
      if (!active) return
      active = false
      trackedRevokes.delete(flush)
      cancelTimer()
    }
    trackedRevokes.add(flush)
    cancelTimer = baseScheduleRevoke(() => {
      if (!active) return
      active = false
      trackedRevokes.delete(flush)
      fn()
    }, delayMs)
    return cancel
  }

  const snapshot = (): DownloadTask[] => Array.from(jobs.values(), (job) => ({ ...job.task }))

  const publish = () => {
    if (disposed) return
    const next = snapshot()
    for (const listener of listeners) {
      listener(next)
    }
  }

  function start(request: DownloadRequest): string {
    const id = createID()
    const abort = new AbortController()
    const fallbackName = fallbackDownloadName(request.path, request.kind, request.name)
    const task: DownloadTask = {
      id,
      terminalID: request.terminalID,
      host: request.host,
      path: request.path,
      name: fallbackName,
      kind: request.kind,
      loadedBytes: 0,
      totalBytes: null,
      percent: null,
      status: 'downloading',
    }
    const job: DownloadJob = { task, abort }
    jobs.set(id, job)
    publish()

    const url = resolveURL(request)
    void executeDownload(
      {
        url,
        fallbackName,
        contentType: request.kind === 'archive' ? 'application/zip' : 'application/octet-stream',
        expectedSize: request.size,
        kind: request.kind,
        signal: abort.signal,
        onProgress: (update) => {
          if (disposed || job.task.status !== 'downloading') return
          if (update.name) job.task.name = update.name
          job.task.loadedBytes = update.loadedBytes
          job.task.totalBytes = update.totalBytes
          job.task.percent = update.percent
          publish()
        },
      },
      { ...options, scheduleRevoke: scheduleTrackedRevoke },
    ).then((result) => {
      job.abort = undefined
      if (disposed || job.task.status === 'cancelled') return
      job.task.name = result.name
      job.task.loadedBytes = result.loadedBytes
      job.task.totalBytes = result.totalBytes
      job.task.percent = result.percent
      job.task.status = result.status
      job.task.error = result.status === 'error' ? result.error : undefined
      publish()
      if (result.status === 'error' && result.error) {
        options.onError?.({ ...job.task }, result.error)
      }
    })

    return id
  }

  function cancel(id: string) {
    const job = jobs.get(id)
    if (!job || job.task.status !== 'downloading') return
    job.task.status = 'cancelled'
    job.task.error = undefined
    const controller = job.abort
    job.abort = undefined
    controller?.abort()
    publish()
  }

  function cancelAll() {
    let changed = false
    for (const job of jobs.values()) {
      if (job.task.status === 'downloading') {
        job.task.status = 'cancelled'
        job.task.error = undefined
        const controller = job.abort
        job.abort = undefined
        controller?.abort()
        changed = true
      }
    }
    if (changed) publish()
  }

  function clearFinished() {
    let changed = false
    for (const [id, job] of jobs) {
      if (isFinishedDownload(job.task)) {
        jobs.delete(id)
        changed = true
      }
    }
    if (changed) publish()
  }

  function revokePending() {
    for (const flush of [...trackedRevokes]) {
      try {
        flush()
      } catch {
        // Continue revoking remaining pending object URLs.
      }
    }
  }

  function dispose() {
    disposed = true
    for (const job of jobs.values()) {
      job.abort?.abort()
      job.abort = undefined
    }
    revokePending()
    listeners.clear()
  }

  function getTasks(): DownloadTask[] {
    return snapshot()
  }

  function pending(terminalID?: string): boolean {
    return hasPendingDownloads(snapshot(), terminalID)
  }

  function pendingCount(): number {
    let count = 0
    for (const job of jobs.values()) {
      if (isActiveDownload(job.task)) count += 1
    }
    return count
  }

  function subscribe(listener: (tasks: DownloadTask[]) => void): () => void {
    listeners.add(listener)
    return () => {
      listeners.delete(listener)
    }
  }

  return {
    start,
    cancel,
    cancelAll,
    clearFinished,
    revokePending,
    dispose,
    getTasks,
    pending,
    pendingCount,
    subscribe,
  }
}

export function useDownloads(options?: {
  onError?: (task: DownloadTask, error: string) => void
}) {
  const [downloads, setDownloads] = useState<DownloadTask[]>([])
  const onErrorRef = useRef(options?.onError)
  onErrorRef.current = options?.onError
  const mountedRef = useRef(false)
  const managerRef = useRef<DownloadManager | null>(null)
  if (!managerRef.current) {
    managerRef.current = createDownloadManager({
      onError: (task, error) => {
        if (mountedRef.current) {
          onErrorRef.current?.(task, error)
        }
      },
    })
  }

  useEffect(() => {
    mountedRef.current = true
    const manager = managerRef.current!
    const unsubscribe = manager.subscribe(setDownloads)
    const preventLoss = (event: BeforeUnloadEvent) => {
      if (manager.pending()) {
        event.preventDefault()
        event.returnValue = ''
      }
    }
    window.addEventListener('beforeunload', preventLoss)
    return () => {
      mountedRef.current = false
      window.removeEventListener('beforeunload', preventLoss)
      unsubscribe()
      manager.cancelAll()
      manager.revokePending()
    }
  }, [])

  const start = useCallback((request: DownloadRequest) => managerRef.current!.start(request), [])
  const cancel = useCallback((id: string) => managerRef.current!.cancel(id), [])
  const clearFinished = useCallback(() => managerRef.current!.clearFinished(), [])
  const pending = useCallback(
    (terminalID?: string) => hasPendingDownloads(downloads, terminalID),
    [downloads],
  )
  const pendingCount = useMemo(
    () => downloads.filter(isActiveDownload).length,
    [downloads],
  )

  return {
    downloads,
    start,
    cancel,
    clearFinished,
    pending,
    pendingCount,
  }
}
