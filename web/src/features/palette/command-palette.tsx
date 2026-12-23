import { useEffect, useMemo, useRef, useState, type KeyboardEvent } from 'react'
import { Search } from 'lucide-react'
import { Modal } from '../../shared/ui/modal'
import { filterPaletteItems, type PaletteGroup, type PaletteItem } from './palette-items'
import './palette.css'

export function CommandPalette({
  items,
  onClose,
}: {
  items: PaletteItem[]
  onClose: () => void
}) {
  const [query, setQuery] = useState('')
  const [selectedIndex, setSelectedIndex] = useState(0)
  const listRef = useRef<HTMLDivElement>(null)

  const filtered = useMemo(() => filterPaletteItems(items, query), [items, query])

  useEffect(() => {
    setSelectedIndex(0)
  }, [query])

  useEffect(() => {
    const active = listRef.current?.querySelector<HTMLButtonElement>('[data-selected="true"]')
    active?.scrollIntoView({ block: 'nearest' })
  }, [selectedIndex, filtered])

  function runItem(item: PaletteItem | undefined) {
    if (!item) return
    onClose()
    item.run()
  }

  function handleKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.nativeEvent.isComposing || event.key === 'Process' || event.keyCode === 229) return
    if (event.key === 'ArrowDown') {
      event.preventDefault()
      setSelectedIndex((current) =>
        filtered.length === 0 ? 0 : (current + 1) % filtered.length,
      )
      return
    }
    if (event.key === 'ArrowUp') {
      event.preventDefault()
      setSelectedIndex((current) =>
        filtered.length === 0 ? 0 : (current - 1 + filtered.length) % filtered.length,
      )
      return
    }
    if (event.key === 'Enter') {
      event.preventDefault()
      runItem(filtered[selectedIndex])
    }
  }

  let previousGroup: PaletteGroup | null = null
  const showGroupHeaders = !query.trim()

  return (
    <Modal
      wide
      title="命令面板"
      description="快速切换会话、连接主机、插入片段或执行工作区操作。"
      onClose={onClose}
    >
      <div className="palette-body">
        <div className="palette-search">
          <Search size={15} />
          <input
            autoFocus
            role="combobox"
            aria-expanded="true"
            aria-controls="command-palette-list"
            aria-label="搜索命令、主机或会话"
            placeholder="输入主机名、会话、片段或操作…"
            value={query}
            onChange={(event) => setQuery(event.target.value)}
            onKeyDown={handleKeyDown}
          />
        </div>
        <div ref={listRef} id="command-palette-list" className="palette-list" role="listbox">
          {filtered.length === 0 ? (
            <div className="palette-empty">没有匹配项</div>
          ) : (
            filtered.map((item, index) => {
              const showHeader = showGroupHeaders && item.group !== previousGroup
              previousGroup = item.group
              const selected = index === selectedIndex
              return (
                <div key={item.id}>
                  {showHeader && <div className="palette-group-label">{item.group}</div>}
                  <button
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
                      {!showGroupHeaders && <span className="config-badge">{item.group}</span>}
                      {item.shortcut && <kbd>{item.shortcut}</kbd>}
                    </span>
                  </button>
                </div>
              )
            })
          )}
        </div>
      </div>
    </Modal>
  )
}
