import { useEffect, useMemo, useRef, useState, type KeyboardEvent } from 'react'
import { Search, X } from 'lucide-react'
import { Modal } from '../../shared/ui/modal'
import {
  filterPaletteItems,
  filterPaletteItemsByGroup,
  getPaletteGroupCounts,
  type PaletteGroup,
  type PaletteGroupFilter,
  type PaletteItem,
} from './palette-items'
import './palette.css'

export type PaletteCloseReason = 'dismiss' | 'execute'

/**
 * Closes the palette with reason `'execute'` before running the item so the
 * host can distinguish cancel/dismiss from an action that may open a new dialog.
 */
export function executePaletteItem(
  item: PaletteItem | undefined,
  onClose: (reason?: PaletteCloseReason) => void,
): boolean {
  if (!item) return false
  onClose('execute')
  item.run()
  return true
}

export function CommandPalette({
  items,
  onClose,
}: {
  items: PaletteItem[]
  onClose: (reason?: PaletteCloseReason) => void
}) {
  const [query, setQuery] = useState('')
  const [activeGroup, setActiveGroup] = useState<PaletteGroupFilter>('all')
  const [selectedIndex, setSelectedIndex] = useState(0)
  const inputRef = useRef<HTMLInputElement>(null)
  const listRef = useRef<HTMLDivElement>(null)

  const availableGroups = useMemo(() => getPaletteGroupCounts(items), [items])
  const effectiveGroup: PaletteGroupFilter =
    activeGroup !== 'all' && !availableGroups.some((entry) => entry.group === activeGroup)
      ? 'all'
      : activeGroup

  const queryMatched = useMemo(() => filterPaletteItems(items, query), [items, query])
  const matchedCounts = useMemo(() => {
    const counts = new Map<PaletteGroup, number>()
    for (const entry of getPaletteGroupCounts(queryMatched)) {
      counts.set(entry.group, entry.count)
    }
    return counts
  }, [queryMatched])
  const filtered = useMemo(
    () => filterPaletteItemsByGroup(queryMatched, effectiveGroup),
    [queryMatched, effectiveGroup],
  )

  const activeIndex = filtered.length === 0 ? 0 : Math.min(selectedIndex, filtered.length - 1)
  const trimmedQuery = query.trim()

  useEffect(() => {
    setSelectedIndex(0)
  }, [query, effectiveGroup])

  useEffect(() => {
    if (selectedIndex !== activeIndex) setSelectedIndex(activeIndex)
  }, [selectedIndex, activeIndex])

  useEffect(() => {
    if (activeGroup !== effectiveGroup) setActiveGroup(effectiveGroup)
  }, [activeGroup, effectiveGroup])

  useEffect(() => {
    const active = listRef.current?.querySelector<HTMLButtonElement>('[data-selected="true"]')
    active?.scrollIntoView({ block: 'nearest' })
  }, [activeIndex, filtered])

  function runItem(item: PaletteItem | undefined) {
    executePaletteItem(item, onClose)
  }

  function clearSearch() {
    setQuery('')
    inputRef.current?.focus()
  }

  function selectGroup(group: PaletteGroupFilter) {
    setActiveGroup(group)
    inputRef.current?.focus()
  }

  function handleKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.nativeEvent.isComposing || event.key === 'Process' || event.keyCode === 229) return
    if (event.key === 'ArrowDown') {
      event.preventDefault()
      setSelectedIndex((current) =>
        filtered.length === 0 ? 0 : (Math.min(current, filtered.length - 1) + 1) % filtered.length,
      )
      return
    }
    if (event.key === 'ArrowUp') {
      event.preventDefault()
      setSelectedIndex((current) =>
        filtered.length === 0
          ? 0
          : (Math.min(current, filtered.length - 1) - 1 + filtered.length) % filtered.length,
      )
      return
    }
    if (event.key === 'Home') {
      if (filtered.length > 0) {
        event.preventDefault()
        setSelectedIndex(0)
      }
      return
    }
    if (event.key === 'End') {
      if (filtered.length > 0) {
        event.preventDefault()
        setSelectedIndex(filtered.length - 1)
      }
      return
    }
    if (event.key === 'Enter') {
      event.preventDefault()
      runItem(filtered[activeIndex])
    }
  }

  let previousGroup: PaletteGroup | null = null
  const showGroupHeaders = !trimmedQuery && effectiveGroup === 'all'
  const showGroupBadge = Boolean(trimmedQuery) && effectiveGroup === 'all'

  return (
    <Modal
      wide
      title="命令面板"
      description="快速切换会话、连接主机、插入片段或执行工作区操作。"
      onClose={() => onClose('dismiss')}
    >
      <div className="palette-body">
        <div className="palette-search">
          <Search size={15} />
          <input
            ref={inputRef}
            autoFocus
            role="combobox"
            aria-expanded="true"
            aria-controls="command-palette-list"
            aria-activedescendant={
              filtered.length > 0 ? `command-palette-option-${activeIndex}` : undefined
            }
            aria-label="搜索命令、主机或会话"
            placeholder="输入主机名、会话、片段或操作…"
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            onKeyDown={handleKeyDown}
          />
          {query && (
            <button
              type="button"
              className="palette-clear"
              aria-label="清空搜索"
              title="清空搜索"
              onClick={clearSearch}
            >
              <X size={14} />
            </button>
          )}
        </div>
        {availableGroups.length > 1 && (
          <div className="palette-filters" role="tablist" aria-label="按分组筛选">
            <button
              type="button"
              role="tab"
              aria-selected={effectiveGroup === 'all'}
              className={`palette-filter-chip ${effectiveGroup === 'all' ? 'active' : ''}`}
              onClick={() => selectGroup('all')}
            >
              <span>全部</span>
              <span className="palette-filter-count">{queryMatched.length}</span>
            </button>
            {availableGroups.map(({ group }) => {
              const count = matchedCounts.get(group) ?? 0
              const selected = effectiveGroup === group
              return (
                <button
                  key={group}
                  type="button"
                  role="tab"
                  aria-selected={selected}
                  className={`palette-filter-chip ${selected ? 'active' : ''} ${count === 0 ? 'empty' : ''}`}
                  onClick={() => selectGroup(group)}
                >
                  <span>{group}</span>
                  <span className="palette-filter-count">{count}</span>
                </button>
              )
            })}
          </div>
        )}
        <div ref={listRef} id="command-palette-list" className="palette-list" role="listbox">
          {filtered.length === 0 ? (
            <div className="palette-empty">
              <p className="palette-empty-title">
                {trimmedQuery
                  ? effectiveGroup === 'all'
                    ? `未找到与「${trimmedQuery}」匹配的项`
                    : `在「${effectiveGroup}」中未找到与「${trimmedQuery}」匹配的项`
                  : effectiveGroup === 'all'
                    ? '暂无可用项'
                    : `「${effectiveGroup}」分组暂无匹配项`}
              </p>
              <p className="palette-empty-hint">试试搜索：主机名、分屏、文件、隧道、设置</p>
              {(trimmedQuery || effectiveGroup !== 'all') && (
                <div className="palette-empty-actions">
                  {trimmedQuery && (
                    <button type="button" className="palette-reset-btn" onClick={clearSearch}>
                      清空搜索
                    </button>
                  )}
                  {effectiveGroup !== 'all' && (
                    <button
                      type="button"
                      className="palette-reset-btn"
                      onClick={() => selectGroup('all')}
                    >
                      重置分组
                    </button>
                  )}
                </div>
              )}
            </div>
          ) : (
            filtered.map((item, index) => {
              const showHeader = showGroupHeaders && item.group !== previousGroup
              previousGroup = item.group
              const selected = index === activeIndex
              return (
                <div key={item.id}>
                  {showHeader && <div className="palette-group-label">{item.group}</div>}
                  <button
                    id={`command-palette-option-${index}`}
                    type="button"
                    role="option"
                    aria-selected={selected}
                    data-selected={selected ? 'true' : undefined}
                    className={`palette-item ${selected ? 'selected' : ''}`}
                    onMouseEnter={() => setSelectedIndex(index)}
                    onClick={() => runItem(item)}
                  >
                    <span className="palette-item-main">
                      <span className="palette-item-title">
                        <span>{item.title}</span>
                        {item.badge && <span className="config-badge">{item.badge}</span>}
                      </span>
                      {item.subtitle && <small>{item.subtitle}</small>}
                    </span>
                    <span className="palette-item-meta">
                      {showGroupBadge && <span className="config-badge">{item.group}</span>}
                      {item.shortcut && <kbd>{item.shortcut}</kbd>}
                    </span>
                  </button>
                </div>
              )
            })
          )}
        </div>
        <div className="palette-footer">
          <span>↑↓ 选择 · Home/End 首尾 · Enter 执行 · Esc 关闭</span>
          <span className="palette-count">共 {filtered.length} 项</span>
        </div>
      </div>
    </Modal>
  )
}
