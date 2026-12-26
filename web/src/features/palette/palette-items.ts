export type PaletteGroup = '会话' | '项目' | '主机' | '片段' | '操作'

export type PaletteGroupFilter = PaletteGroup | 'all'

export interface PaletteGroupCount {
  group: PaletteGroup
  count: number
}

export interface PaletteItem {
  id: string
  group: PaletteGroup
  title: string
  subtitle?: string
  keywords?: string
  shortcut?: string
  badge?: string
  run: () => void
}

export const PALETTE_GROUPS: readonly PaletteGroup[] = ['会话', '项目', '主机', '片段', '操作']

const groupOrder: Record<PaletteGroup, number> = {
  会话: 0,
  项目: 1,
  主机: 2,
  片段: 3,
  操作: 4,
}

const EXACT_ITEM_ALIASES: Record<string, string> = {
  'act:layout:single': '单屏 单栏 独享 分屏 布局 single solo one split layout pane',
  'act:layout:columns':
    '左右 左右分屏 双栏 垂直分屏 分屏 布局 columns vertical side-by-side split layout pane',
  'act:layout:rows': '上下 上下分屏 横向分屏 分屏 布局 rows horizontal stacked split layout pane',
  'act:layout:grid': '四宫格 四分屏 网格 分屏 布局 grid quad 2x2 four split layout pane',
  'act:files': '文件 文件树 聚焦文件 远端文件 侧边栏 目录树 sftp files file explorer tree sidebar',
  'act:tunnels': '隧道 端口 转发 映射 发现端口 远端端口 tunnel tunnels port forward mapping',
  'act:transfers': '传输 上传 下载 任务 队列 transfer transfers upload download queue',
  'act:snippets': '片段 命令 广播 多主机 群发 snippet snippets command broadcast',
  'act:new-host': '新建 连接 新建连接 主机 服务器 添加 new host connect ssh add server',
  'act:import': '导入 配置 openssh sshconfig import config',
  'act:theme': '主题 深色 浅色 暗黑 明亮 外观 theme dark light appearance',
  'act:settings': '设置 偏好 快捷键 外观 settings preferences keybindings shortcut appearance',
  'act:passthrough': '直通 透传 按键 快捷键 锁键 passthrough lock unlock key',
  'act:zoom': '放大 还原 最大化 分屏 zoom maximize restore split pane',
  'act:vscode': 'vscode 编辑器 远端目录 远程编辑器 remote editor code',
  'act:keyboard-lock': '全屏 键盘锁 锁键 fullscreen keyboard lock',
  'host:local': '本地 终端 本机 本地终端 local shell terminal pty',
}

const PREFIX_ITEM_ALIASES: readonly [prefix: string, aliases: string][] = [
  ['session:', '会话 切换 标签 tab session'],
  ['project:', '项目 目录 工程 project directory repo'],
  ['host:', '主机 服务器 连接 远端 host server connect ssh'],
  ['snippet:', '片段 命令 脚本 快捷命令 snippet command'],
]

function getBuiltinAliases(id: string): string {
  const exact = EXACT_ITEM_ALIASES[id]
  if (exact) return exact
  for (const [prefix, aliases] of PREFIX_ITEM_ALIASES) {
    if (id.startsWith(prefix)) return aliases
  }
  return ''
}

interface SearchFields {
  title: string
  explicitKeywords: string
  aliasKeywords: string
  haystack: string
}

function buildSearchFields(item: PaletteItem): SearchFields {
  const title = item.title.toLocaleLowerCase()
  const subtitle = (item.subtitle ?? '').toLocaleLowerCase()
  const explicitKeywords = (item.keywords ?? '').toLocaleLowerCase()
  const aliasKeywords = getBuiltinAliases(item.id).toLocaleLowerCase()
  const group = item.group.toLocaleLowerCase()
  const haystack = `${title} ${subtitle} ${explicitKeywords} ${aliasKeywords} ${group}`
  return { title, explicitKeywords, aliasKeywords, haystack }
}

function scoreToken(fields: SearchFields, token: string): number | null {
  const { title, explicitKeywords, aliasKeywords, haystack } = fields
  if (title === token) return 1000
  if (title.startsWith(token)) return 800 - Math.min(title.length * 0.01, 99)
  const titleIndex = title.indexOf(token)
  if (titleIndex >= 0) return 650 - Math.min(titleIndex, 99)
  if (explicitKeywords) {
    const keywordIndex = explicitKeywords.indexOf(token)
    if (keywordIndex >= 0) return 500 - Math.min(keywordIndex * 0.1, 40)
  }
  if (aliasKeywords) {
    const aliasIndex = aliasKeywords.indexOf(token)
    if (aliasIndex >= 0) return 440 - Math.min(aliasIndex * 0.1, 40)
  }
  const fullIndex = haystack.indexOf(token)
  if (fullIndex >= 0) return 340 - Math.min(fullIndex * 0.1, 80)
  let cursor = 0
  let gaps = 0
  for (const ch of token) {
    const found = haystack.indexOf(ch, cursor)
    if (found < 0) return null
    gaps += found - cursor
    cursor = found + 1
  }
  return Math.max(1, 200 - gaps)
}

/**
 * Scores a palette entry against the query: empty query preserves group order;
 * multi-word queries require every whitespace-delimited token to match and
 * average token scores so word order does not affect alias/keyword combinations.
 * Priority: title exact > title prefix > title substring > keywords > aliases >
 * subtitle/full substring > ordered fuzzy subsequence.
 */
export function scorePaletteItem(item: PaletteItem, rawQuery: string): number | null {
  const query = rawQuery.trim().toLocaleLowerCase()
  if (!query) return 0
  const fields = buildSearchFields(item)
  if (fields.title === query) return 1000
  const tokens = query.split(/\s+/).filter(Boolean)
  if (tokens.length === 1) return scoreToken(fields, tokens[0])
  let total = 0
  for (const token of tokens) {
    const tokenScore = scoreToken(fields, token)
    if (tokenScore === null) return null
    total += tokenScore
  }
  return total / tokens.length
}

export function filterPaletteItems(items: PaletteItem[], query: string): PaletteItem[] {
  const trimmed = query.trim()
  const scored: { item: PaletteItem; score: number; index: number }[] = []
  items.forEach((item, index) => {
    const score = scorePaletteItem(item, query)
    if (score !== null) scored.push({ item, score, index })
  })
  scored.sort((a, b) => {
    if (trimmed && b.score !== a.score) return b.score - a.score
    if (groupOrder[a.item.group] !== groupOrder[b.item.group]) {
      return groupOrder[a.item.group] - groupOrder[b.item.group]
    }
    return a.index - b.index
  })
  return scored.map((entry) => entry.item)
}

export function getPaletteGroupCounts(items: PaletteItem[]): PaletteGroupCount[] {
  const counts = new Map<PaletteGroup, number>()
  for (const item of items) {
    counts.set(item.group, (counts.get(item.group) ?? 0) + 1)
  }
  return PALETTE_GROUPS.flatMap((group) => {
    const count = counts.get(group)
    return count ? [{ group, count }] : []
  })
}

export function filterPaletteItemsByGroup(
  items: PaletteItem[],
  group: PaletteGroupFilter,
): PaletteItem[] {
  if (group === 'all') return items
  return items.filter((item) => item.group === group)
}
