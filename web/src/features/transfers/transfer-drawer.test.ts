import { createElement } from 'react'
import { renderToStaticMarkup } from 'react-dom/server'
import { describe, expect, it, vi } from 'vitest'
import { TransferDrawer } from './transfer-drawer'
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
