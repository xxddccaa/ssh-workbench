import { describe, expect, it, vi } from 'vitest'
import { ApiError } from '../../shared/api/client'
import type { UploadItem } from '../../shared/lib/upload-items'
import { affectedUploadDirectories, createTransferController, type Transfer } from './use-transfers'

interface DeferredUpload {
  id: string
  signal: AbortSignal
  progress: (percent: number) => void
  resolve: () => void
  reject: (error: unknown) => void
}

function makeItem(name: string, content = 'payload'): UploadItem {
  return {
    file: new File([content], name, { type: 'application/octet-stream' }),
    relativePath: name,
  }
}

async function flushMicrotasks() {
  for (let index = 0; index < 4; index += 1) await Promise.resolve()
}

function createHarness() {
  let seq = 0
  let latest: Transfer[] = []
  const uploads: DeferredUpload[] = []
  const onFilesChanged = vi.fn<(terminalID: string) => void>()
  const onChange = vi.fn((next: Transfer[]) => {
    latest = next
  })
  const upload = vi.fn(
    (
      _terminalID: string,
      _directory: string,
      _file: File,
      signal: AbortSignal,
      progress: (percent: number) => void,
      relative = '',
    ) =>
      new Promise<void>((resolve, reject) => {
        uploads.push({ id: relative, signal, progress, resolve, reject })
      }),
  )
  const controller = createTransferController({
    upload,
    onFilesChanged,
    onChange,
    createID: () => `job-${++seq}`,
    now: () => 1000,
  })
  return {
    controller,
    uploads,
    upload,
    onFilesChanged,
    onChange,
    transfers: () => latest,
  }
}

describe('createTransferController', () => {
  it('releases item and abort references when an upload succeeds', async () => {
    const h = createHarness()
    h.controller.enqueue('term-1', 'host-1', '/tmp', [makeItem('a.bin')])

    const job = h.controller.jobs.get('job-1')!
    expect(job.transfer.status).toBe('uploading')
    expect(job.item).toBeDefined()
    expect(job.abort).toBeDefined()

    h.uploads[0].resolve()
    await flushMicrotasks()

    expect(job.transfer.status).toBe('done')
    expect(job.transfer.percent).toBe(100)
    expect(job.item).toBeUndefined()
    expect(job.abort).toBeUndefined()
    expect(h.onFilesChanged).toHaveBeenCalledWith('term-1')
    expect(h.controller.hasPending()).toBe(false)
  })

  it('collects every ancestor directory affected by nested folder uploads', () => {
    expect(affectedUploadDirectories('/work/', 'a/b/file.txt')).toEqual([
      '/work',
      '/work/a',
      '/work/a/b',
    ])
    expect(affectedUploadDirectories('/', 'a/file.txt')).toEqual(['/', '/a'])
    expect(affectedUploadDirectories('/work', 'plain.txt')).toEqual(['/work'])
  })

  it('removes cancelled queued items from waiting synchronously and releases their Blob references', async () => {
    const h = createHarness()
    h.controller.enqueue('term-1', 'host-1', '/tmp', [
      makeItem('first.bin'),
      makeItem('second.bin'),
      makeItem('third.bin'),
    ])

    const thirdJob = h.controller.jobs.get('job-3')!
    expect(thirdJob.transfer.status).toBe('queued')
    expect(h.controller.waiting).toEqual(['job-3'])
    expect(thirdJob.item).toBeDefined()

    h.controller.cancel('job-3')

    expect(thirdJob.transfer.status).toBe('cancelled')
    expect(thirdJob.item).toBeUndefined()
    expect(thirdJob.abort).toBeUndefined()
    expect(h.controller.waiting).toEqual([])

    h.uploads[0].resolve()
    h.uploads[1].resolve()
    await flushMicrotasks()

    expect(h.upload).toHaveBeenCalledTimes(2)
    expect(thirdJob.transfer.status).toBe('cancelled')
  })

  it('aborts an uploading item and releases item and abort references on cancellation', async () => {
    const h = createHarness()
    h.controller.enqueue('term-1', 'host-1', '/tmp', [makeItem('big.bin')])

    const job = h.controller.jobs.get('job-1')!
    const aborted = vi.fn()
    h.uploads[0].signal.addEventListener('abort', () => {
      aborted()
      h.uploads[0].reject(new ApiError('upload_cancelled', '已取消上传'))
    })

    h.controller.cancel('job-1')
    expect(aborted).toHaveBeenCalledTimes(1)

    await flushMicrotasks()

    expect(job.transfer.status).toBe('cancelled')
    expect(job.item).toBeUndefined()
    expect(job.abort).toBeUndefined()
  })

  it('keeps item on error for retry, clears abort, and releases item after retry succeeds', async () => {
    const h = createHarness()
    h.controller.enqueue('term-1', 'host-1', '/tmp', [makeItem('flaky.bin')])

    const job = h.controller.jobs.get('job-1')!
    const originalItem = job.item

    h.uploads[0].reject(new ApiError('upload_failed', '网络中断'))
    await flushMicrotasks()

    expect(job.transfer.status).toBe('error')
    expect(job.transfer.error).toBe('网络中断')
    expect(job.item).toBe(originalItem)
    expect(job.abort).toBeUndefined()

    h.controller.retry('job-1')
    expect(job.transfer.status).toBe('uploading')
    expect(job.transfer.error).toBeUndefined()
    expect(h.upload).toHaveBeenCalledTimes(2)

    h.uploads[1].resolve()
    await flushMicrotasks()

    expect(job.transfer.status).toBe('done')
    expect(job.item).toBeUndefined()
    expect(job.abort).toBeUndefined()
  })

  it('treats retry on cancelled or missing-item jobs as a safe no-op', async () => {
    const h = createHarness()
    h.controller.enqueue('term-1', 'host-1', '/tmp', [
      makeItem('first.bin'),
      makeItem('second.bin'),
      makeItem('cancelled.bin'),
    ])

    h.controller.cancel('job-3')
    expect(() => h.controller.retry('job-3')).not.toThrow()
    expect(h.controller.waiting).toEqual([])
    expect(h.controller.jobs.get('job-3')?.transfer.status).toBe('cancelled')

    h.uploads[0].resolve()
    h.uploads[1].resolve()
    await flushMicrotasks()

    expect(() => h.controller.retry('job-1')).not.toThrow()
    expect(() => h.controller.retry('non-existent')).not.toThrow()
    expect(h.upload).toHaveBeenCalledTimes(2)
  })

  it('releases item and abort references for error jobs when clearFinished runs', async () => {
    const h = createHarness()
    h.controller.enqueue('term-1', 'host-1', '/tmp', [
      makeItem('ok.bin'),
      makeItem('fail.bin'),
      makeItem('still-running.bin'),
    ])

    const okJob = h.controller.jobs.get('job-1')!
    const failedJob = h.controller.jobs.get('job-2')!
    const runningJob = h.controller.jobs.get('job-3')!

    h.uploads[0].resolve()
    h.uploads[1].reject(new ApiError('upload_failed', '失败'))
    await flushMicrotasks()

    expect(failedJob.item).toBeDefined()
    expect(runningJob.transfer.status).toBe('uploading')

    h.controller.clearFinished()

    expect(h.controller.jobs.has('job-1')).toBe(false)
    expect(h.controller.jobs.has('job-2')).toBe(false)
    expect(h.controller.jobs.has('job-3')).toBe(true)
    expect(okJob.item).toBeUndefined()
    expect(okJob.abort).toBeUndefined()
    expect(failedJob.item).toBeUndefined()
    expect(failedJob.abort).toBeUndefined()
    expect(runningJob.item).toBeDefined()
  })

  it('aborts active uploads, clears waiting, and releases all references on dispose', () => {
    const h = createHarness()
    h.controller.enqueue('term-1', 'host-1', '/tmp', [
      makeItem('active-1.bin'),
      makeItem('active-2.bin'),
      makeItem('queued-3.bin'),
    ])

    const job1 = h.controller.jobs.get('job-1')!
    const job2 = h.controller.jobs.get('job-2')!
    const job3 = h.controller.jobs.get('job-3')!

    h.controller.dispose()

    expect(h.uploads[0].signal.aborted).toBe(true)
    expect(h.uploads[1].signal.aborted).toBe(true)
    expect(h.controller.waiting).toEqual([])
    expect(job1.item).toBeUndefined()
    expect(job1.abort).toBeUndefined()
    expect(job2.item).toBeUndefined()
    expect(job2.abort).toBeUndefined()
    expect(job3.item).toBeUndefined()
    expect(job3.abort).toBeUndefined()
  })
})
