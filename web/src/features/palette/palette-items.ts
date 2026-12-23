export type PaletteGroup = '会话' | '项目' | '主机' | '片段' | '操作'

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

const groupOrder: Record<PaletteGroup, number> = {
  会话: 0,
  项目: 1,
  主机: 2,
  片段: 3,
  操作: 4,
}

/**
 * Scores a palette entry against the query: empty query preserves group order;
 * substring prefix matches rank above inner substring matches, which rank
 * above ordered fuzzy subsequence matches.
 */
export function scorePaletteItem(item: PaletteItem, rawQuery: string): number | null {
  const query = rawQuery.trim().toLocaleLowerCase()
  if (!query) return 0
  const title = item.title.toLocaleLowerCase()
  const haystack = `${title} ${item.subtitle ?? ''} ${item.keywords ?? ''} ${item.group}`.toLocaleLowerCase()
  if (title === query) return 1000
  if (title.startsWith(query)) return 800 - title.length * 0.01
  const titleIndex = title.indexOf(query)
  if (titleIndex >= 0) return 600 - titleIndex
  const fullIndex = haystack.indexOf(query)
  if (fullIndex >= 0) return 400 - fullIndex * 0.1
  let cursor = 0
  let gaps = 0
  for (const ch of query) {
    const found = haystack.indexOf(ch, cursor)
    if (found < 0) return null
    gaps += found - cursor
    cursor = found + 1
  }
  return Math.max(1, 200 - gaps)
}

export function filterPaletteItems(items: PaletteItem[], query: string): PaletteItem[] {
  const scored: { item: PaletteItem; score: number; index: number }[] = []
  items.forEach((item, index) => {
    const score = scorePaletteItem(item, query)
    if (score !== null) scored.push({ item, score, index })
  })
  scored.sort((a, b) => {
    if (query.trim()) {
      if (b.score !== a.score) return b.score - a.score
    } else if (groupOrder[a.item.group] !== groupOrder[b.item.group]) {
      return groupOrder[a.item.group] - groupOrder[b.item.group]
    }
    return a.index - b.index
  })
  return scored.map((entry) => entry.item)
}
