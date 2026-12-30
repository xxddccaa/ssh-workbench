import { useEffect, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { ApiError, messageOf, uploadFile } from '../../shared/api/client'
import { checkItems, type UploadItem } from '../../shared/lib/upload-items'
import { invalidateDirectoryPaths } from '../files/use-file-sync'

export type TransferStatus = 'queued' | 'uploading' | 'done' | 'error' | 'cancelled'
export interface Transfer {
  id: string
  terminalID: string
  host: string
  directory: string
  name: string
  size: number
  percent: number
  status: TransferStatus
  error?: string
}
export type TransferJob = { transfer: Transfer; item?: UploadItem; abort?: AbortController }

export interface TransferControllerDeps {
  upload: typeof uploadFile
  onFilesChanged: (terminalID: string) => void
  onDirectoryChanged?: (terminalID: string, directory: string, relativePath: string) => void
  onChange: (transfers: Transfer[]) => void
  createID?: () => string
  now?: () => number
  maxConcurrent?: number
}

export interface TransferController {
  readonly jobs: ReadonlyMap<string, TransferJob>
  readonly waiting: readonly string[]
  readonly active: ReadonlySet<string>
  enqueue: (terminalID: string, host: string, directory: string, items: UploadItem[]) => void
  cancel: (identifier: string) => void
  retry: (identifier: string) => void
  clearFinished: () => void
  hasPending: (terminalID?: string) => boolean
  activate: () => void
  dispose: () => void
}

function isFinished(status: TransferStatus) {
  return status === 'done' || status === 'error' || status === 'cancelled'
}

/**
 * Returns the target directory plus every intermediate subdirectory created or
 * updated when uploading `relativePath` into `directory`.
 */
export function affectedUploadDirectories(directory: string, relativePath: string): string[] {
  const normalized =
    directory === '/' ? '/' : directory.replace(/\/+$/, '') || '/'
  const result: string[] = [normalized]
  const base = normalized === '/' ? '' : normalized
  const segments = relativePath.split('/').filter(Boolean)
  for (let index = 0; index < segments.length - 1; index++) {
    result.push(`${base}/${segments.slice(0, index + 1).join('/')}`)
  }
  return result
}

export function createTransferController(deps: TransferControllerDeps): TransferController {
  const jobs = new Map<string, TransferJob>()
  const waiting: string[] = []
  const active = new Set<string>()
  let disposed = false
  const createID = deps.createID ?? (() => crypto.randomUUID())
  const now = deps.now ?? (() => Date.now())
  const maxConcurrent = deps.maxConcurrent ?? 2

  function publish() {
    if (!disposed) deps.onChange(Array.from(jobs.values(), (job) => ({ ...job.transfer })))
  }

  function releaseJob(job: TransferJob) {
    job.item = undefined
    job.abort = undefined
  }

  function drain() {
    while (!disposed && active.size < maxConcurrent && waiting.length > 0) {
      const identifier = waiting.shift()!
      const job = jobs.get(identifier)
      if (!job || job.transfer.status !== 'queued' || !job.item) continue
      const { transfer } = job
      const { file, relativePath } = job.item
      const abort = new AbortController()
      job.abort = abort
      transfer.status = 'uploading'
      transfer.error = undefined
      transfer.percent = 0
      active.add(identifier)
      publish()
      let lastProgressPublish = 0
      void deps
        .upload(
          transfer.terminalID,
          transfer.directory,
          file,
          abort.signal,
          (percent) => {
            if (disposed || transfer.status !== 'uploading' || percent === transfer.percent) return
            const currentTime = now()
            if (percent < 100 && currentTime - lastProgressPublish < 120) return
            lastProgressPublish = currentTime
            transfer.percent = percent
            publish()
          },
          relativePath,
        )
        .then(() => {
          transfer.status = 'done'
          transfer.percent = 100
          releaseJob(job)
          if (!disposed) {
            deps.onFilesChanged(transfer.terminalID)
            deps.onDirectoryChanged?.(transfer.terminalID, transfer.directory, relativePath)
          }
        })
        .catch((problem: unknown) => {
          const cancelled = problem instanceof ApiError && problem.code === 'upload_cancelled'
          transfer.status = cancelled ? 'cancelled' : 'error'
          transfer.error = messageOf(problem)
          job.abort = undefined
          if (cancelled) job.item = undefined
        })
        .finally(() => {
          active.delete(identifier)
          publish()
          drain()
        })
    }
  }

  function enqueue(terminalID: string, host: string, directory: string, items: UploadItem[]) {
    const problem = checkItems(items)
    if (problem) throw new Error(problem)
    if (items.length + jobs.size > 10000)
      throw new Error('任务列表最多保留 10,000 项，请先清理已完成任务。')
    for (const item of items) {
      const identifier = createID()
      const transfer: Transfer = {
        id: identifier,
        terminalID,
        host,
        directory,
        name: item.relativePath,
        size: item.file.size,
        percent: 0,
        status: 'queued',
      }
      jobs.set(identifier, { transfer, item })
      waiting.push(identifier)
    }
    publish()
    drain()
  }

  function cancel(identifier: string) {
    const job = jobs.get(identifier)
    if (!job) return
    if (job.transfer.status === 'queued') {
      job.transfer.status = 'cancelled'
      releaseJob(job)
      const index = waiting.indexOf(identifier)
      if (index !== -1) waiting.splice(index, 1)
      publish()
    } else if (job.transfer.status === 'uploading') {
      job.abort?.abort()
    }
  }

  function retry(identifier: string) {
    const job = jobs.get(identifier)
    if (!job || !job.item || job.transfer.status !== 'error') return
    job.transfer.status = 'queued'
    job.transfer.error = undefined
    waiting.push(identifier)
    publish()
    drain()
  }

  function clearFinished() {
    for (const [identifier, job] of jobs) {
      if (isFinished(job.transfer.status)) {
        releaseJob(job)
        jobs.delete(identifier)
      }
    }
    publish()
  }

  function hasPending(terminalID?: string) {
    for (const job of jobs.values()) {
      if (
        (!terminalID || job.transfer.terminalID === terminalID) &&
        (job.transfer.status === 'queued' || job.transfer.status === 'uploading')
      )
        return true
    }
    return false
  }

  function activate() {
    disposed = false
  }

  function dispose() {
    disposed = true
    waiting.length = 0
    for (const job of jobs.values()) {
      const abort = job.abort
      releaseJob(job)
      abort?.abort()
    }
  }

  return {
    jobs,
    waiting,
    active,
    enqueue,
    cancel,
    retry,
    clearFinished,
    hasPending,
    activate,
    dispose,
  }
}

export function useTransfers() {
  const [transfers, setTransfers] = useState<Transfer[]>([])
  const queries = useQueryClient()
  const [controller] = useState(() =>
    createTransferController({
      upload: uploadFile,
      onFilesChanged: () => undefined,
      onDirectoryChanged: (terminalID, directory, relativePath) => {
        invalidateDirectoryPaths(
          queries,
          terminalID,
          affectedUploadDirectories(directory, relativePath),
        )
      },
      onChange: setTransfers,
    }),
  )

  useEffect(() => {
    controller.activate()
    // Browser uploads read from this page; closing it interrupts them, so
    // ask before leaving while any upload is queued or running.
    const preventLoss = (event: BeforeUnloadEvent) => {
      if (controller.hasPending()) {
        event.preventDefault()
        event.returnValue = ''
      }
    }
    window.addEventListener('beforeunload', preventLoss)
    return () => {
      window.removeEventListener('beforeunload', preventLoss)
      controller.dispose()
    }
  }, [controller])

  return {
    transfers,
    enqueue: controller.enqueue,
    cancel: controller.cancel,
    retry: controller.retry,
    clearFinished: controller.clearFinished,
    pending: (terminalID?: string) =>
      transfers.some(
        (transfer) =>
          (!terminalID || transfer.terminalID === terminalID) &&
          ['queued', 'uploading'].includes(transfer.status),
      ),
  }
}
