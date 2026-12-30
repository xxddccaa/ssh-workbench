import {
  useEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
} from 'react'
import { useQuery } from '@tanstack/react-query'
import {
  ChevronDown,
  ChevronRight,
  ClipboardCopy,
  CornerDownLeft,
  Download,
  Eye,
  FileArchive,
  FileCode2,
  FileText,
  Folder,
  FolderOpen,
  KeyRound,
  Link2,
  LoaderCircle,
  Pencil,
  Trash2,
} from 'lucide-react'
import { api, messageOf } from '../../shared/api/client'
import type { FileEntry, GitStatusResponse } from '../../shared/api/types'
import { formatBytes, shortDate } from '../../shared/lib/format'
import { REMOTE_PATH_MIME } from '../../shared/lib/remote-path'
import { isRenderablePath } from '../peek/preview-kind'
import { filterEntriesByGitChanges, resolveEntryGitDecoration } from './git-status'
import {
  FILE_LIST_STALE_MS,
  HOVER_PREFETCH_DELAY_MS,
  usePrefetchSubdirectories,
} from './file-prefetch'

export type SortKey = 'name' | 'size' | 'modified'

export interface HighlightSegment {
  text: string
  match: boolean
}

export function canExpandEntry(entry: FileEntry): boolean {
  return entry.accessible && Boolean(entry.path) && entry.directory && !entry.symlink
}

export function filterTreeEntriesForSearch(
  entries: readonly FileEntry[],
  hidden: boolean,
  search: string,
  expanded: ReadonlySet<string>,
): FileEntry[] {
  const trimmedSearch = search.trim()
  return entries.filter((entry) => {
    if (!hidden && entry.name.startsWith('.')) return false
    if (!trimmedSearch) return true
    if (canExpandEntry(entry) && expanded.has(entry.path)) return true
    return matchesFileSearch(entry.name, trimmedSearch)
  })
}

export function matchesFileSearch(name: string, search: string): boolean {
  const needle = search.trim().toLocaleLowerCase()
  if (!needle) return true
  return name.toLocaleLowerCase().includes(needle)
}

export function splitSearchHighlight(name: string, search: string): HighlightSegment[] {
  const needle = search.trim().toLocaleLowerCase()
  if (!needle) return [{ text: name, match: false }]
  const lowerName = name.toLocaleLowerCase()
  if (!lowerName.includes(needle)) return [{ text: name, match: false }]
  if (lowerName.length !== name.length) return [{ text: name, match: true }]
  const segments: HighlightSegment[] = []
  let cursor = 0
  while (cursor < name.length) {
    const index = lowerName.indexOf(needle, cursor)
    if (index === -1) {
      segments.push({ text: name.slice(cursor), match: false })
      break
    }
    if (index > cursor) {
      segments.push({ text: name.slice(cursor, index), match: false })
    }
    segments.push({ text: name.slice(index, index + needle.length), match: true })
    cursor = index + needle.length
  }
  return segments
}

function HighlightedName({ name, search }: { name: string; search: string }) {
  const segments = splitSearchHighlight(name, search)
  if (segments.length === 1 && !segments[0].match) return <>{name}</>
  return (
    <>
      {segments.map((segment, index) =>
        segment.match ? (
          <mark className="file-search-hit" key={index}>
            {segment.text}
          </mark>
        ) : (
          segment.text
        ),
      )}
    </>
  )
}

export function sortEntries(entries: FileEntry[], key: SortKey, ascending: boolean) {
  const direction = ascending ? 1 : -1
  return [...entries].sort((first, second) => {
    if (first.directory !== second.directory) return first.directory ? -1 : 1
    const order =
      key === 'size'
        ? first.size - second.size
        : key === 'modified'
          ? first.modifiedAt.localeCompare(second.modifiedAt)
          : first.name.localeCompare(second.name, 'zh-CN', { numeric: true })
    return order * direction || first.name.localeCompare(second.name, 'zh-CN')
  })
}

export interface FileTreeHandlers {
  terminalID: string
  hidden: boolean
  search: string
  sortKey: SortKey
  ascending: boolean
  expanded: ReadonlySet<string>
  contextMenuPath?: string | null
  gitStatus?: GitStatusResponse
  onlyChanged?: boolean
  onToggleDir: (path: string) => void
  onSetRoot: (path: string) => void
  onEdit: (path: string) => void
  onPreview?: (path: string) => void
  onCopyPath: (path: string) => void
  onInsertPath?: (path: string) => void
  onDownload?: (entry: FileEntry) => void
  onChmod: (entry: FileEntry) => void
  onRename: (entry: FileEntry) => void
  onDelete: (entry: FileEntry) => void
  onContextMenu?: (entry: FileEntry, event: FileTreeContextMenuEvent) => void
  onPrefetchDir?: (path: string) => void
  activePath?: string | null
  onActivatePath?: (path: string) => void
}

export interface FileTreeContextMenuEvent {
  clientX: number
  clientY: number
  currentTarget?: HTMLElement | null
}

function FileTreeRows({
  entries,
  level,
  handlers,
}: {
  entries: FileEntry[]
  level: number
  handlers: FileTreeHandlers
}) {
  const {
    terminalID,
    search,
    expanded,
    contextMenuPath,
    onToggleDir,
    onSetRoot,
    onEdit,
    onPreview,
    onCopyPath,
    onInsertPath,
    onDownload,
    onChmod,
    onRename,
    onDelete,
    onContextMenu,
    onPrefetchDir,
    activePath,
    onActivatePath,
  } = handlers
  const hoverTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  useEffect(
    () => () => {
      if (hoverTimerRef.current !== null) {
        clearTimeout(hoverTimerRef.current)
        hoverTimerRef.current = null
      }
    },
    [],
  )
  function cancelHoverPrefetch() {
    if (hoverTimerRef.current !== null) {
      clearTimeout(hoverTimerRef.current)
      hoverTimerRef.current = null
    }
  }
  function scheduleHoverPrefetch(dirPath: string) {
    if (!onPrefetchDir || !dirPath) return
    cancelHoverPrefetch()
    hoverTimerRef.current = setTimeout(() => {
      hoverTimerRef.current = null
      onPrefetchDir(dirPath)
    }, HOVER_PREFETCH_DELAY_MS)
  }

  return (
    <>
      {entries.map((entry, index) => {
        const isDir = entry.directory && !entry.symlink
        const expandable = canExpandEntry(entry)
        const isExpanded = expandable && expanded.has(entry.path)
        const decoration = resolveEntryGitDecoration(entry, handlers.gitStatus)
        const gitTitleSuffix = decoration ? `\nGit：${decoration.label}` : ''
        const title = entry.accessible
          ? `${entry.path}\n${entry.mode} · ${shortDate(entry.modifiedAt)}${gitTitleSuffix}${
              entry.symlink
                ? '\n符号链接（可拖动或插入路径）'
                : isDir
                  ? '\n拖动写入路径 · 双击设为根目录'
                  : '\n拖动写入路径 · 点击编辑'
            }`
          : entry.name
        const gitClass = decoration
          ? `git-status-${decoration.status}${decoration.isDirectoryBubble ? ' git-dir-bubble' : ''}`
          : ''
        const menuOpenClass = entry.accessible && contextMenuPath === entry.path ? ' context-menu-open' : ''
        const tabbable = activePath ? activePath === entry.path : level === 0 && index === 0

        return (
          <div
            className="file-tree-node"
            role="none"
            key={entry.path || `unsupported-${level}-${index}`}
          >
            <div
              className={`file-row file-tree-row ${!entry.accessible ? 'unsupported' : ''} ${gitClass}${menuOpenClass}`}
              style={{ paddingLeft: `${8 + level * 14}px` }}
              role="treeitem"
              aria-level={level + 1}
              aria-label={entry.symlink ? `${entry.name}（符号链接）` : entry.name}
              aria-expanded={expandable ? isExpanded : undefined}
              aria-disabled={!entry.accessible ? true : undefined}
              tabIndex={tabbable ? 0 : -1}
              data-tree-path={entry.path}
              data-tree-directory={expandable ? 'true' : undefined}
              draggable={entry.accessible}
              onFocus={() => {
                onActivatePath?.(entry.path)
                if (expandable && !isExpanded) onPrefetchDir?.(entry.path)
              }}
              onMouseEnter={() => {
                if (expandable && !isExpanded) scheduleHoverPrefetch(entry.path)
              }}
              onMouseLeave={cancelHoverPrefetch}
              onKeyDown={(event) => {
                if (
                  event.target === event.currentTarget &&
                  (event.key === 'Enter' || event.key === ' ')
                ) {
                  if (!entry.accessible) return
                  event.preventDefault()
                  if (expandable) onToggleDir(entry.path)
                  else if (!isDir && !entry.symlink) onEdit(entry.path)
                  return
                }
                if (event.key !== 'F10' || !event.shiftKey) return
                if (!entry.accessible || !onContextMenu) return
                event.preventDefault()
                event.stopPropagation()
                onActivatePath?.(entry.path)
                const rect = event.currentTarget.getBoundingClientRect()
                onContextMenu(entry, {
                  clientX: rect.left + 8,
                  clientY: rect.bottom,
                  currentTarget: event.currentTarget,
                })
              }}
              onDragStart={(event) => {
                if (!entry.accessible) {
                  event.preventDefault()
                  return
                }
                event.dataTransfer.setData(REMOTE_PATH_MIME, entry.path)
                event.dataTransfer.setData('text/plain', entry.path)
                event.dataTransfer.effectAllowed = 'copy'
              }}
              onContextMenu={(event) => {
                if (!entry.accessible || !onContextMenu) return
                event.preventDefault()
                event.stopPropagation()
                onContextMenu(entry, event)
              }}
            >
              <button
                type="button"
                tabIndex={-1}
                className="file-open file-tree-open"
                disabled={!entry.accessible || entry.symlink}
                title={title}
                onClick={(event) => {
                  if (expandable) {
                    if (event.detail <= 1) onToggleDir(entry.path)
                  } else if (!isDir && !entry.symlink) {
                    onEdit(entry.path)
                  }
                }}
                onDoubleClick={() => {
                  if (expandable) onSetRoot(entry.path)
                }}
              >
                <span className="file-tree-chevron" aria-hidden="true">
                  {isDir ? (
                    isExpanded ? (
                      <ChevronDown size={13} />
                    ) : (
                      <ChevronRight size={13} />
                    )
                  ) : null}
                </span>
                {entry.symlink ? (
                  <Link2 size={14} className="tree-icon" />
                ) : isDir ? (
                  isExpanded ? (
                    <FolderOpen size={15} className="folder-icon tree-icon" />
                  ) : (
                    <Folder size={15} className="folder-icon tree-icon" />
                  )
                ) : /\.(go|ts|tsx|js|json|yaml|yml|sh|py|md)$/.test(entry.name) ? (
                  <FileCode2 size={14} className="tree-icon" />
                ) : (
                  <FileText size={14} className="tree-icon" />
                )}
                <span className="file-tree-label">
                  <strong>
                    <HighlightedName name={entry.name} search={entry.accessible ? search : ''} />
                  </strong>
                  {entry.symlink && <small>符号链接</small>}
                </span>
              </button>
              {decoration && decoration.status !== 'ignored' && (
                <span
                  className={
                    decoration.isDirectoryBubble
                      ? `git-dir-dot git-tone-${decoration.status}`
                      : `git-badge git-tone-${decoration.status}`
                  }
                  title={decoration.label}
                  aria-label={decoration.label}
                >
                  {decoration.badge}
                </span>
              )}
              {entry.accessible && (
                <div
                  className="file-row-actions"
                  draggable={false}
                  onDragStart={(event) => {
                    event.preventDefault()
                    event.stopPropagation()
                  }}
                >
                  {onInsertPath && (
                    <button
                      type="button"
                      tabIndex={-1}
                      className="icon-button"
                      title="写入绝对路径到终端（也可直接拖入终端）"
                      aria-label={`插入路径 ${entry.name}`}
                      onClick={() => onInsertPath(entry.path)}
                    >
                      <CornerDownLeft size={12} />
                    </button>
                  )}
                  {onPreview && !entry.symlink && !entry.directory && isRenderablePath(entry.name) && (
                    <button
                      type="button"
                      tabIndex={-1}
                      className="icon-button"
                      title="预览 Markdown / HTML"
                      aria-label={`预览 ${entry.name}`}
                      onClick={() => onPreview(entry.path)}
                    >
                      <Eye size={12} />
                    </button>
                  )}
                  {isDir && (
                    <button
                      type="button"
                      tabIndex={-1}
                      className="icon-button"
                      title="设为根目录"
                      aria-label={`设为根目录 ${entry.name}`}
                      onClick={() => onSetRoot(entry.path)}
                    >
                      <FolderOpen size={12} />
                    </button>
                  )}
                  <button
                    type="button"
                    tabIndex={-1}
                    className="icon-button"
                    title="复制远端路径"
                    aria-label={`复制路径 ${entry.name}`}
                    onClick={() => onCopyPath(entry.path)}
                  >
                    <ClipboardCopy size={12} />
                  </button>
                  {!entry.symlink &&
                    (entry.directory ? (
                      onDownload ? (
                        <button
                          type="button"
                          tabIndex={-1}
                          className="icon-button"
                          title={`打包下载 ${entry.name}（zip，跳过符号链接）`}
                          aria-label={`打包下载 ${entry.name}`}
                          onClick={() => onDownload(entry)}
                        >
                          <FileArchive size={12} />
                        </button>
                      ) : (
                        <a
                          href={api.archiveURL(terminalID, entry.path)}
                          download
                          draggable={false}
                          tabIndex={-1}
                          className="icon-button"
                          title={`打包下载 ${entry.name}（zip，跳过符号链接）`}
                          aria-label={`打包下载 ${entry.name}`}
                        >
                          <FileArchive size={12} />
                        </a>
                      )
                    ) : onDownload ? (
                      <button
                        type="button"
                        tabIndex={-1}
                        className="icon-button"
                        title={`下载 ${entry.name}`}
                        aria-label={`下载 ${entry.name}`}
                        onClick={() => onDownload(entry)}
                      >
                        <Download size={12} />
                      </button>
                    ) : (
                      <a
                        href={api.downloadURL(terminalID, entry.path)}
                        download
                        draggable={false}
                        tabIndex={-1}
                        className="icon-button"
                        title={`下载 ${entry.name}`}
                        aria-label={`下载 ${entry.name}`}
                      >
                        <Download size={12} />
                      </a>
                    ))}
                  {!entry.symlink && (
                    <>
                      <button
                        type="button"
                        tabIndex={-1}
                        className="icon-button"
                        title={`修改权限（${entry.mode}）`}
                        aria-label={`修改权限 ${entry.name}`}
                        onClick={() => onChmod(entry)}
                      >
                        <KeyRound size={11} />
                      </button>
                      <button
                        type="button"
                        tabIndex={-1}
                        className="icon-button"
                        title={`重命名（${formatBytes(entry.size)}）`}
                        aria-label={`重命名 ${entry.name}`}
                        onClick={() => onRename(entry)}
                      >
                        <Pencil size={11} />
                      </button>
                    </>
                  )}
                  <button
                    type="button"
                    tabIndex={-1}
                    className="icon-button danger-hover"
                    title="删除"
                    aria-label={`删除 ${entry.name}`}
                    onClick={() => onDelete(entry)}
                  >
                    <Trash2 size={11} />
                  </button>
                </div>
              )}
            </div>
            {isExpanded && (
              <div role="group">
                <LazyFileTreeBranch
                  dirPath={entry.path}
                  level={level + 1}
                  handlers={handlers}
                />
              </div>
            )}
          </div>
        )
      })}
    </>
  )
}

export function FileTreeRoot({
  entries,
  handlers,
}: {
  entries: FileEntry[]
  handlers: FileTreeHandlers
}) {
  const [activePath, setActivePath] = useState<string | null>(null)
  const treeRef = useRef<HTMLDivElement>(null)
  const firstPath = entries[0]?.path ?? null
  const effectiveActivePath = activePath ?? firstPath
  const treeHandlers = useMemo(
    () => ({ ...handlers, activePath: effectiveActivePath, onActivatePath: setActivePath }),
    [handlers, effectiveActivePath],
  )

  useEffect(() => {
    if (!activePath) return
    const root = treeRef.current
    if (!root) return
    const items = Array.from(root.querySelectorAll<HTMLElement>('[role="treeitem"]'))
    if (!items.some((item) => item.dataset.treePath === activePath)) setActivePath(null)
  }, [activePath, entries, handlers.expanded])

  function handleKeyDown(event: ReactKeyboardEvent<HTMLDivElement>) {
    if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return
    const target = event.target as HTMLElement | null
    const row = target?.closest<HTMLElement>('[role="treeitem"]')
    const root = treeRef.current
    if (!row || !root || !root.contains(row)) return
    const items = Array.from(root.querySelectorAll<HTMLElement>('[role="treeitem"]'))
    const index = items.indexOf(row)
    if (index < 0) return
    const path = row.dataset.treePath ?? ''
    const isDirectory = row.dataset.treeDirectory === 'true'
    const expanded = row.getAttribute('aria-expanded') === 'true'
    const disabled = row.getAttribute('aria-disabled') === 'true'
    let next: HTMLElement | null = null
    switch (event.key) {
      case 'ArrowDown':
        next = items[index + 1] ?? null
        break
      case 'ArrowUp':
        next = items[index - 1] ?? null
        break
      case 'Home':
        next = items[0] ?? null
        break
      case 'End':
        next = items[items.length - 1] ?? null
        break
      case 'ArrowRight':
        if (!isDirectory || disabled || !path) return
        event.preventDefault()
        if (!expanded) {
          handlers.onToggleDir(path)
          return
        }
        next =
          row.parentElement?.querySelector<HTMLElement>(
            ':scope > [role="group"] [role="treeitem"]',
          ) ?? null
        break
      case 'ArrowLeft': {
        event.preventDefault()
        if (isDirectory && !disabled && path && expanded) {
          handlers.onToggleDir(path)
          return
        }
        const group = row.closest('[role="group"]')
        const parentRow = group?.previousElementSibling
        if (parentRow instanceof HTMLElement && parentRow.getAttribute('role') === 'treeitem') {
          next = parentRow
        }
        break
      }
      default:
        return
    }
    event.preventDefault()
    next?.focus()
  }

  return (
    <div
      ref={treeRef}
      className="file-tree"
      role="tree"
      aria-label="文件树"
      onKeyDown={handleKeyDown}
    >
      <FileTreeRows entries={entries} level={0} handlers={treeHandlers} />
    </div>
  )
}

function LazyFileTreeBranch({
  dirPath,
  level,
  handlers,
}: {
  dirPath: string
  level: number
  handlers: FileTreeHandlers
}) {
  const listing = useQuery({
    queryKey: ['files', handlers.terminalID, dirPath],
    queryFn: ({ signal }) => api.files(handlers.terminalID, dirPath, signal, { canonical: true }),
    enabled: Boolean(dirPath),
    retry: false,
    staleTime: FILE_LIST_STALE_MS,
  })

  const entries = useMemo(() => {
    const visible = filterTreeEntriesForSearch(
      listing.data?.entries ?? [],
      handlers.hidden,
      handlers.search,
      handlers.expanded,
    )
    const gitFiltered = filterEntriesByGitChanges(
      visible,
      handlers.gitStatus,
      Boolean(handlers.onlyChanged),
    )
    return sortEntries(gitFiltered, handlers.sortKey, handlers.ascending)
  }, [
    listing.data,
    handlers.hidden,
    handlers.search,
    handlers.expanded,
    handlers.gitStatus,
    handlers.onlyChanged,
    handlers.sortKey,
    handlers.ascending,
  ])

  usePrefetchSubdirectories(
    handlers.terminalID,
    entries,
    handlers.hidden,
    Boolean(listing.isSuccess && entries.length > 0),
  )

  if (!dirPath) return null
  if (listing.isPending) {
    return (
      <div className="file-tree-status" style={{ paddingLeft: `${24 + level * 14}px` }}>
        <LoaderCircle size={12} className="spin" />
        <span>读取中…</span>
      </div>
    )
  }
  if (listing.isError && !listing.data) {
    return (
      <div className="file-tree-status error" style={{ paddingLeft: `${24 + level * 14}px` }}>
        <span>{messageOf(listing.error)}</span>
      </div>
    )
  }
  const refreshErrorBanner =
    listing.isError && listing.data ? (
      <div
        className="file-tree-status error"
        role="alert"
        style={{ paddingLeft: `${24 + level * 14}px` }}
      >
        <span>刷新失败：{messageOf(listing.error)}</span>
      </div>
    ) : null

  if (entries.length === 0) {
    return (
      <>
        {refreshErrorBanner}
        <div className="file-tree-status" style={{ paddingLeft: `${24 + level * 14}px` }}>
          {handlers.onlyChanged
            ? '无变更文件'
            : handlers.search.trim()
              ? '无匹配文件'
              : '空目录'}
        </div>
      </>
    )
  }
  return (
    <>
      {refreshErrorBanner}
      <FileTreeRows entries={entries} level={level} handlers={handlers} />
    </>
  )
}
