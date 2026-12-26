import { describe, expect, it } from 'vitest'
import {
  filterPaletteItems,
  filterPaletteItemsByGroup,
  getPaletteGroupCounts,
  scorePaletteItem,
  type PaletteItem,
} from './palette-items'

const noop = () => undefined

const sample: PaletteItem[] = [
  { id: 'act-1', group: '操作', title: '切换文件面板', keywords: 'sftp files', run: noop },
  { id: 'host-1', group: '主机', title: 'prod-web-01', subtitle: 'ubuntu@10.0.0.1', run: noop },
  { id: 'sess-1', group: '会话', title: 'staging', subtitle: 'root@10.0.0.2', run: noop },
  { id: 'snip-1', group: '片段', title: '查看磁盘空间', subtitle: 'df -h', run: noop },
  { id: 'host-2', group: '主机', title: 'my-prod-db', subtitle: 'postgres@10.0.0.3', run: noop },
]

const workbenchSample: PaletteItem[] = [
  { id: 'session:tab-1', group: '会话', title: 'prod-api', subtitle: 'root@10.0.0.10:22', run: noop },
  {
    id: 'project:h1:/srv/app',
    group: '项目',
    title: 'app',
    subtitle: 'prod-api · /srv/app',
    run: noop,
  },
  { id: 'host:local', group: '主机', title: '本地终端', subtitle: '打开本机默认 Shell (PTY)', run: noop },
  { id: 'host:h1', group: '主机', title: 'prod-api', subtitle: 'root@10.0.0.10:22', run: noop },
  { id: 'snippet:s1', group: '片段', title: '查看日志', subtitle: 'journalctl -f', run: noop },
  { id: 'act:layout:single', group: '操作', title: '切换单屏', run: noop },
  { id: 'act:layout:columns', group: '操作', title: '切换左右分屏', run: noop },
  { id: 'act:layout:rows', group: '操作', title: '切换上下分屏', run: noop },
  { id: 'act:layout:grid', group: '操作', title: '切换四宫格', run: noop },
  { id: 'act:files', group: '操作', title: '展开远端文件树', run: noop },
  { id: 'act:tunnels', group: '操作', title: '打开端口转发隧道 / 发现远端端口', run: noop },
  { id: 'act:transfers', group: '操作', title: '打开传输任务', run: noop },
  { id: 'act:snippets', group: '操作', title: '打开命令片段与广播', run: noop },
  { id: 'act:new-host', group: '操作', title: '新建 SSH 主机配置', run: noop },
  { id: 'act:import', group: '操作', title: '导入 OpenSSH 配置', run: noop },
  { id: 'act:theme', group: '操作', title: '切换浅色主题', run: noop },
  { id: 'act:settings', group: '操作', title: '打开工作区设置', run: noop },
  { id: 'act:passthrough', group: '操作', title: '开启按键直通模式', run: noop },
  { id: 'act:zoom', group: '操作', title: '放大当前分屏 (Zoom)', run: noop },
  { id: 'act:vscode', group: '操作', title: '在 VS Code 中打开当前远端目录', run: noop },
  { id: 'act:keyboard-lock', group: '操作', title: '进入全屏键盘锁', run: noop },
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

  it('matches built-in Chinese and English aliases for real workbench IDs', () => {
    expect(filterPaletteItems(workbenchSample, '分屏').map((item) => item.id)).toEqual(
      expect.arrayContaining([
        'act:layout:single',
        'act:layout:columns',
        'act:layout:rows',
        'act:layout:grid',
        'act:zoom',
      ]),
    )
    expect(filterPaletteItems(workbenchSample, '左右').map((item) => item.id)).toContain(
      'act:layout:columns',
    )
    expect(filterPaletteItems(workbenchSample, '聚焦文件').map((item) => item.id)).toContain(
      'act:files',
    )
    expect(filterPaletteItems(workbenchSample, '隧道').map((item) => item.id)).toContain(
      'act:tunnels',
    )
    expect(filterPaletteItems(workbenchSample, '新建连接').map((item) => item.id)).toContain(
      'act:new-host',
    )
    expect(filterPaletteItems(workbenchSample, '设置').map((item) => item.id)).toContain(
      'act:settings',
    )
    expect(filterPaletteItems(workbenchSample, '主题').map((item) => item.id)).toContain(
      'act:theme',
    )
    expect(filterPaletteItems(workbenchSample, '广播').map((item) => item.id)).toContain(
      'act:snippets',
    )
    expect(filterPaletteItems(workbenchSample, '导入').map((item) => item.id)).toContain(
      'act:import',
    )
    expect(filterPaletteItems(workbenchSample, '本地终端').map((item) => item.id)).toContain(
      'host:local',
    )
    expect(filterPaletteItems(workbenchSample, '标签').map((item) => item.id)).toContain(
      'session:tab-1',
    )
    expect(filterPaletteItems(workbenchSample, 'explorer').map((item) => item.id)).toContain(
      'act:files',
    )
    expect(filterPaletteItems(workbenchSample, 'keybindings').map((item) => item.id)).toContain(
      'act:settings',
    )
    expect(filterPaletteItems(workbenchSample, 'fullscreen').map((item) => item.id)).toContain(
      'act:keyboard-lock',
    )
    expect(filterPaletteItems(workbenchSample, 'pty').map((item) => item.id)).toContain(
      'host:local',
    )
    expect(filterPaletteItems(workbenchSample, 'passthrough').map((item) => item.id)).toContain(
      'act:passthrough',
    )
    expect(filterPaletteItems(workbenchSample, 'maximize').map((item) => item.id)).toContain(
      'act:zoom',
    )
    expect(filterPaletteItems(workbenchSample, 'editor').map((item) => item.id)).toContain(
      'act:vscode',
    )
    expect(filterPaletteItems(workbenchSample, 'transfer').map((item) => item.id)).toContain(
      'act:transfers',
    )
    expect(filterPaletteItems(workbenchSample, '远端').map((item) => item.id)).not.toContain(
      'host:local',
    )
  })

  it('supports multi-word mixed Chinese/English queries independent of word order', () => {
    const columnsItem = workbenchSample.find((item) => item.id === 'act:layout:columns')!
    expect(filterPaletteItems(workbenchSample, '左右 split').map((item) => item.id)).toEqual([
      'act:layout:columns',
    ])
    expect(filterPaletteItems(workbenchSample, 'split 左右').map((item) => item.id)).toEqual([
      'act:layout:columns',
    ])
    expect(scorePaletteItem(columnsItem, '左右 split')).toBe(
      scorePaletteItem(columnsItem, 'split 左右'),
    )

    expect(filterPaletteItems(workbenchSample, 'tunnel 端口').map((item) => item.id)).toEqual([
      'act:tunnels',
    ])
    expect(filterPaletteItems(workbenchSample, '端口 tunnel').map((item) => item.id)).toEqual([
      'act:tunnels',
    ])

    expect(filterPaletteItems(workbenchSample, 'sftp 文件').map((item) => item.id)).toEqual([
      'act:files',
    ])
    expect(filterPaletteItems(workbenchSample, '文件 sftp').map((item) => item.id)).toEqual([
      'act:files',
    ])
    expect(filterPaletteItems(workbenchSample, '分屏 左右').map((item) => item.id)).toEqual([
      'act:layout:columns',
    ])
  })

  it('preserves full 5-group ordering for empty and whitespace queries', () => {
    const ordered: PaletteItem[] = [
      { id: 'o1', group: '操作', title: 'op', run: noop },
      { id: 'p1', group: '项目', title: 'proj', run: noop },
      { id: 's1', group: '片段', title: 'snip', run: noop },
      { id: 'h1', group: '主机', title: 'host', run: noop },
      { id: 'c1', group: '会话', title: 'sess', run: noop },
    ]
    expect(filterPaletteItems(ordered, '').map((item) => item.group)).toEqual([
      '会话',
      '项目',
      '主机',
      '片段',
      '操作',
    ])
    expect(filterPaletteItems(ordered, '   ').map((item) => item.group)).toEqual([
      '会话',
      '项目',
      '主机',
      '片段',
      '操作',
    ])
  })

  it('ranks title exact > prefix > substring > keywords > alias > subtitle > fuzzy', () => {
    const items: PaletteItem[] = [
      { id: 'fuzzy', group: '操作', title: 'a-l-p-h-a', run: noop },
      { id: 'subtitle', group: '操作', title: 'other', subtitle: 'contains alpha', run: noop },
      { id: 'act:theme', group: '操作', title: 'other theme', run: noop },
      { id: 'keyword', group: '操作', title: 'other kw', keywords: 'alpha', run: noop },
      { id: 'title-sub', group: '操作', title: 'my alpha item', run: noop },
      { id: 'title-prefix', group: '操作', title: 'alpha item', run: noop },
      { id: 'title-exact', group: '操作', title: 'alpha', run: noop },
    ]
    const scores = Object.fromEntries(items.map((item) => [item.id, scorePaletteItem(item, 'alpha')!]))
    expect(scores['title-exact']).toBeGreaterThan(scores['title-prefix'])
    expect(scores['title-prefix']).toBeGreaterThan(scores['title-sub'])
    expect(scores['title-sub']).toBeGreaterThan(scores['keyword'])
    const aliasScore = scorePaletteItem(items[2], 'dark')!
    expect(scores['keyword']).toBeGreaterThan(aliasScore)
    expect(aliasScore).toBeGreaterThan(scores['subtitle'])
    expect(scores['subtitle']).toBeGreaterThan(scores['fuzzy'])
  })

  it('breaks equal scores by group order then original index', () => {
    const tied: PaletteItem[] = [
      { id: 'act-a', group: '操作', title: 'same', run: noop },
      { id: 'host-a', group: '主机', title: 'same', run: noop },
      { id: 'sess-a', group: '会话', title: 'same', run: noop },
      { id: 'host-b', group: '主机', title: 'same', run: noop },
    ]
    expect(filterPaletteItems(tied, 'same').map((item) => item.id)).toEqual([
      'sess-a',
      'host-a',
      'host-b',
      'act-a',
    ])
  })

  it('counts and filters groups in canonical order', () => {
    expect(getPaletteGroupCounts(sample)).toEqual([
      { group: '会话', count: 1 },
      { group: '主机', count: 2 },
      { group: '片段', count: 1 },
      { group: '操作', count: 1 },
    ])
    expect(getPaletteGroupCounts([])).toEqual([])
    expect(filterPaletteItemsByGroup(sample, 'all')).toEqual(sample)
    expect(filterPaletteItemsByGroup(sample, '主机').map((item) => item.id)).toEqual([
      'host-1',
      'host-2',
    ])
    expect(filterPaletteItemsByGroup(sample, '项目')).toEqual([])
  })

  it('handles casing, extra whitespace and partial multi-word misses', () => {
    expect(filterPaletteItems(workbenchSample, '  SFTP   文件  ').map((item) => item.id)).toEqual([
      'act:files',
    ])
    expect(filterPaletteItems(workbenchSample, 'TUNNEL 端口').map((item) => item.id)).toEqual([
      'act:tunnels',
    ])
    expect(filterPaletteItems(workbenchSample, '左右 隧道')).toEqual([])
  })
})
