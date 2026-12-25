import { describe, expect, it, vi } from 'vitest'
import type { PaletteItem } from './palette-items'

vi.stubGlobal('location', { hash: '', pathname: '/', search: '' })

const { executePaletteItem } = await import('./command-palette')

describe('executePaletteItem', () => {
  it('returns false and does not call onClose when item is undefined', () => {
    const onClose = vi.fn()
    expect(executePaletteItem(undefined, onClose)).toBe(false)
    expect(onClose).not.toHaveBeenCalled()
  })

  it('closes with reason "execute" before invoking item.run', () => {
    const order: string[] = []
    const onClose = vi.fn((reason?: 'dismiss' | 'execute') => {
      order.push(`close:${reason}`)
    })
    const item: PaletteItem = {
      id: 'act:new-host',
      group: '操作',
      title: '新建 SSH 主机配置',
      run: () => {
        order.push('run')
      },
    }

    expect(executePaletteItem(item, onClose)).toBe(true)
    expect(order).toEqual(['close:execute', 'run'])
    expect(onClose).toHaveBeenCalledTimes(1)
  })
})
