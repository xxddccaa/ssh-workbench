import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it, vi } from 'vitest'
import { TransferDrawer } from './transfer-drawer'
import type { DownloadTask } from './use-downloads'
import type { Transfer } from './use-transfers'

function renderDrawer(transfers: Transfer[]) {
  return renderToStaticMarkup(
    createElement(TransferDrawer, {
      transfers,
      onCancel: vi.fn(),
      onRetry: vi.fn(),
      onClear: vi.fn(),
      onClose: vi.fn(),
    }),
  )
}

function makeTransfer(overrides: Partial<Transfer> & Pick<Transfer, 'id' | 'name' | 'status'>): Transfer {
  return {
    terminalID: 't1',
    host: 'web-1',
    directory: '/srv/app',
    size: 1024,
    percent: 40,
    ...overrides,
  }
}

function renderDownloads(downloads: DownloadTask[]) {
  return renderToStaticMarkup(
    createElement(TransferDrawer, {
      transfers: [],
      downloads,
      onCancel: vi.fn(),
      onRetry: vi.fn(),
      onClear: vi.fn(),
      onClose: vi.fn(),
    }),
  )
}

function makeDownload(
  overrides: Partial<DownloadTask> & Pick<DownloadTask, 'id' | 'name' | 'status'>,
): DownloadTask {
  return {
    terminalID: 't1',
    host: 'web-1',
    path: '/srv/data.bin',
    kind: 'file',
    loadedBytes: 0,
    totalBytes: 1024,
    percent: null,
    ...overrides,
  }
}

describe('TransferDrawer upload action controls', () => {
  it('shows cancelled label without retry or cancel buttons for cancelled uploads', () => {
    const html = renderDrawer([
      makeTransfer({ id: 'tr-1', name: 'archive.tar.gz', status: 'cancelled' }),
    ])
    expect(html).toContain('已取消')
    expect(html).not.toContain('重试上传')
    expect(html).not.toContain('取消上传')
    expect(html).toContain('button-spacer')
  })

  it('shows retry button only for failed uploads', () => {
    const html = renderDrawer([
      makeTransfer({ id: 'tr-2', name: 'broken.bin', status: 'error', error: '上传失败' }),
    ])
    expect(html).toContain('aria-label="重试上传 broken.bin"')
    expect(html).not.toContain('取消上传')
  })

  it('hides retry and cancel buttons for completed uploads', () => {
    const html = renderDrawer([
      makeTransfer({ id: 'tr-3', name: 'done.txt', status: 'done', percent: 100 }),
    ])
    expect(html).toContain('已完成')
    expect(html).not.toContain('重试上传')
    expect(html).not.toContain('取消上传')
    expect(html).toContain('button-spacer')
  })

  it('shows cancel button for queued and uploading transfers', () => {
    const queuedHtml = renderDrawer([
      makeTransfer({ id: 'tr-4', name: 'queued.txt', status: 'queued', percent: 0 }),
    ])
    expect(queuedHtml).toContain('等待上传')
    expect(queuedHtml).toContain('aria-label="取消上传 queued.txt"')
    expect(queuedHtml).not.toContain('重试上传')

    const uploadingHtml = renderDrawer([
      makeTransfer({ id: 'tr-5', name: 'active.txt', status: 'uploading', percent: 55 }),
    ])
    expect(uploadingHtml).toContain('aria-label="取消上传 active.txt"')
    expect(uploadingHtml).not.toContain('重试上传')
  })
})

describe('TransferDrawer download states', () => {
  it('renders handoff downloads with a clear label and non-error state', () => {
    const html = renderDownloads([
      makeDownload({ id: 'dl-1', name: 'backup.tar.gz', status: 'handoff' }),
    ])
    expect(html).toContain('已交给浏览器下载')
    expect(html).toContain('transfer-state handoff')
    expect(html).not.toContain('transfer-state error')
    expect(html).not.toContain('失败')
    expect(html).not.toContain('已完成')
    expect(html).not.toContain('取消下载')
    expect(html).toContain('button-spacer')
  })

  it('keeps done and error download labels distinct from handoff', () => {
    const doneHtml = renderDownloads([makeDownload({ id: 'dl-2', name: 'a.txt', status: 'done' })])
    expect(doneHtml).toContain('已完成')

    const errorHtml = renderDownloads([
      makeDownload({ id: 'dl-3', name: 'b.txt', status: 'error', error: '下载失败' }),
    ])
    expect(errorHtml).toContain('transfer-state error')
    expect(errorHtml).toContain('失败')
  })
})
