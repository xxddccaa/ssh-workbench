import { describe, expect, it } from 'vitest'
import { filterPaletteItems, type PaletteItem } from './palette-items'

const noop = () => undefined

const sample: PaletteItem[] = [
  { id: 'act-1', group: '操作', title: '切换文件面板', keywords: 'sftp files', run: noop },
  { id: 'host-1', group: '主机', title: 'prod-web-01', subtitle: 'ubuntu@10.0.0.1', run: noop },
  { id: 'sess-1', group: '会话', title: 'staging', subtitle: 'root@10.0.0.2', run: noop },
  { id: 'snip-1', group: '片段', title: '查看磁盘空间', subtitle: 'df -h', run: noop },
  { id: 'host-2', group: '主机', title: 'my-prod-db', subtitle: 'postgres@10.0.0.3', run: noop },
]

describe('command palette filtering', () => {
  it('orders empty query by group', () => {
    expect(filterPaletteItems(sample, '').map((item) => item.group)).toEqual([
      '会话',
      '主机',
      '主机',
      '片段',
      '操作',
    ])
  })

  it('ranks prefix matches ahead of inner substring matches', () => {
    expect(filterPaletteItems(sample, 'prod').map((item) => item.id)).toEqual(['host-1', 'host-2'])
  })

  it('matches keywords, subtitles and fuzzy subsequences', () => {
    expect(filterPaletteItems(sample, 'sftp').map((item) => item.id)).toEqual(['act-1'])
    expect(filterPaletteItems(sample, 'df -h').map((item) => item.id)).toEqual(['snip-1'])
    expect(filterPaletteItems(sample, 'pw1').map((item) => item.id)).toEqual(['host-1'])
    expect(filterPaletteItems(sample, '不存在')).toEqual([])
  })
})
