import {
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
  type ReactNode,
} from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowDown,
  ArrowUp,
  ChevronDown,
  ClipboardCopy,
  CornerDownLeft,
  Download,
  ExternalLink,
  Eye,
  FileArchive,
  FileCode2,
  FilePlus,
  Filter,
  Folder,
  FolderOpen,
  FolderPlus,
  FolderUp,
  GitBranch,
  KeyRound,
  Link2,
  LoaderCircle,
  PanelLeft,
  PanelRight,
  Pencil,
  RefreshCw,
  Search,
  Star,
  Terminal,
  Trash2,
  Upload,
  X,
} from 'lucide-react'
import { api, messageOf } from '../../shared/api/client'
import type { FileEntry, TreeUsage, WorkspaceProject } from '../../shared/api/types'
import { formatBytes, parentPath } from '../../shared/lib/format'
import { projectDisplayName } from '../../shared/lib/projects'
import { fromDataTransfer, fromFileList, type UploadItem } from '../../shared/lib/upload-items'
import { Modal } from '../../shared/ui/modal'
import { useNotice } from '../../shared/ui/notices'
import { isRenderablePath } from '../peek/preview-kind'
import {
  FileTreeRoot,
  filterTreeEntriesForSearch,
  sortEntries,
  type SortKey,
} from './file-tree'
import {
  filterEntriesByGitChanges,
  findMatchingRepoRoot,
  forgetRepoRoot,
  formatGitBranchLabel,
  normalizeGitPath,
  planGitStatusCacheUpdate,
  rememberRepoRoot,
} from './git-status'
import {
  bumpPathInvalidationVersion,
  FILE_LIST_STALE_MS,
  prefetchSingleDirectory,
  usePrefetchSubdirectories,
} from './file-prefetch'
import { invalidateDirectoryPaths, useFileSync } from './use-file-sync'

export { sortEntries }

type Operation =
  | { kind: 'touch'; parentPath: string }
  | { kind: 'mkdir'; parentPath: string }
  | { kind: 'rename'; entry: FileEntry }
  | { kind: 'delete'; entry: FileEntry; usage?: TreeUsage }
  | { kind: 'chmod'; entry: FileEntry }

type ContextMenuState = {
  entry: FileEntry
  x: number
  y: number
}

function joinRemotePath(directory: string, name: string): string {
  if (directory === '/') return `/${name}`
  return `${directory.replace(/\/+$/, '')}/${name}`
}

const permissionBits = [
  ['所有者', 0o400, 0o200, 0o100],
  ['组', 0o040, 0o020, 0o010],
  ['其他', 0o004, 0o002, 0o001],
] as const

export function FilePanel({
  terminalID,
  hostLabel,
  initialPath,
  cwd,
  terminalActivity,
  revealRequest,
  headerTabs,
  dock = 'left',
  pinnedProjects = [],
  recentProjects = [],
  isPathPinned,
  onTogglePinProject,
  onRemoveProject,
  onCdTerminal,
  onRevealHandled,
  onToggleDock,
  onInsertPath,
  onOpenInVSCode,
  onDirectory,
  onUpload,
  onDownload,
  onEdit,
  onPreview,
  onHide,
}: {
  terminalID: string
  hostLabel: string
  initialPath: string
  cwd?: string
  terminalActivity?: number
  revealRequest?: { path: string; serial: number }
  headerTabs?: ReactNode
  dock?: 'left' | 'right'
  pinnedProjects?: WorkspaceProject[]
  recentProjects?: WorkspaceProject[]
  isPathPinned?: (path: string) => boolean
  onTogglePinProject?: (path: string) => void
  onRemoveProject?: (path: string) => void
  onCdTerminal?: (path: string) => void
  onRevealHandled?: (serial: number) => void
  onToggleDock?: () => void
  onInsertPath?: (path: string) => void
  onOpenInVSCode?: (directory: string) => void
  onDirectory: (path: string) => void
  onUpload: (items: UploadItem[], directory: string) => void
  onDownload?: (entry: FileEntry) => void
  onEdit: (path: string) => void
  onPreview?: (path: string) => void
  onHide: () => void
}) {
  const [directory, setDirectory] = useState(initialPath || '.')
  const [address, setAddress] = useState(initialPath || '.')
  const [search, setSearch] = useState('')
  const [hidden, setHidden] = useState(true)
  const [onlyChanged, setOnlyChanged] = useState(false)
  const [follow, setFollow] = useState(false)
  const [projectsOpen, setProjectsOpen] = useState(false)
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set())
  const [sortKey, setSortKey] = useState<SortKey>('name')
  const [ascending, setAscending] = useState(true)
  const [operation, setOperation] = useState<Operation | null>(null)
  const [name, setName] = useState('')
  const [openAfterCreate, setOpenAfterCreate] = useState(false)
  const [mode, setMode] = useState(0)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [contextMenu, setContextMenu] = useState<ContextMenuState | null>(null)
  const [knownRepoRoots, setKnownRepoRoots] = useState<Record<string, readonly string[]>>({})
  const picker = useRef<HTMLInputElement>(null)
  const folderPicker = useRef<HTMLInputElement>(null)
  const projectMenuRef = useRef<HTMLDivElement>(null)
  const projectTriggerRef = useRef<HTMLButtonElement>(null)
  const projectMenuFocusIndexRef = useRef(0)
  const projectMenuHadItemsRef = useRef(false)
  const contextMenuRef = useRef<HTMLDivElement>(null)
  const contextMenuTriggerRef = useRef<HTMLElement | null>(null)
  const callback = useRef(onDirectory)
  callback.current = onDirectory
  const notify = useNotice()
  const queries = useQueryClient()
  const listing = useQuery({
    queryKey: ['files', terminalID, directory],
    queryFn: ({ signal }) => api.files(terminalID, directory, signal),
    retry: false,
    staleTime: FILE_LIST_STALE_MS,
  })
  const currentDir = listing.data?.path
  const handleDeletedWatchedPaths = useCallback((deletedPaths: string[]) => {
    setExpanded((previous) => {
      let changed = false
      const next = new Set<string>()
      for (const item of previous) {
        const removed = deletedPaths.some((deleted) => {
          const prefix = deleted.endsWith('/') ? deleted : `${deleted}/`
          return item === deleted || item.startsWith(prefix)
        })
        if (removed) changed = true
        else next.add(item)
      }
      return changed ? next : previous
    })
  }, [])
  const { resetBaseline } = useFileSync({
    terminalID,
    currentDir,
    expanded,
    terminalActivity,
    cwd,
    enabled: Boolean(currentDir),
    onDeletedPaths: handleDeletedWatchedPaths,
  })
  const prefetchDir = useCallback(
    (dirPath: string) => {
      if (!dirPath) return
      void prefetchSingleDirectory({ queries, terminalID, dirPath })
    },
    [queries, terminalID],
  )
  const matchedRepoRoot = useMemo(() => {
    if (!currentDir) return null
    return findMatchingRepoRoot(currentDir, knownRepoRoots[terminalID] ?? [])
  }, [currentDir, knownRepoRoots, terminalID])
  const gitStatusCacheKey = matchedRepoRoot ?? currentDir ?? ''
  const gitStatusQuery = useQuery({
    queryKey: ['files', terminalID, 'git-status', gitStatusCacheKey],
    queryFn: async ({ signal }) => {
      const targetDir = currentDir!
      const activeKey = gitStatusCacheKey
      const outerRoot = matchedRepoRoot
      const queryKey = ['files', terminalID, 'git-status', activeKey] as const
      const previousOuterData = queries.getQueryData<typeof gitStatusQuery.data>(queryKey)
      const result = await api.gitStatus(terminalID, targetDir, signal)
      if (signal.aborted) return result
      const plan = planGitStatusCacheUpdate(result, activeKey, outerRoot, previousOuterData)
      if (result.isRepo && result.repoRoot) {
        const normalizedRoot = normalizeGitPath(result.repoRoot)
        if (plan.nestedRootToWrite) {
          queries.setQueryData(['files', terminalID, 'git-status', plan.nestedRootToWrite], result)
        }
        setKnownRepoRoots((previous) => {
          const current = previous[terminalID] ?? []
          const next = rememberRepoRoot(current, normalizedRoot)
          return next === current ? previous : { ...previous, [terminalID]: next }
        })
      } else if (outerRoot) {
        setKnownRepoRoots((previous) => {
          const current = previous[terminalID] ?? []
          const next = forgetRepoRoot(current, outerRoot)
          return next === current ? previous : { ...previous, [terminalID]: next }
        })
      }
      if (plan.outerAction === 'invalidate') {
        const snapshot = plan.valueForActiveKey
        setTimeout(() => {
          if (queries.getQueryData(queryKey) === snapshot) {
            void queries.invalidateQueries({ queryKey, exact: true, refetchType: 'none' })
          }
        }, 0)
      } else if (plan.outerAction === 'remove') {
        setTimeout(() => {
          const latest = queries.getQueryData<typeof gitStatusQuery.data>(queryKey)
          if (latest && !latest.isRepo && latest.repoRoot === '') {
            queries.removeQueries({ queryKey, exact: true })
          }
        }, 0)
      }
      return plan.valueForActiveKey
    },
    enabled: Boolean(currentDir),
    retry: false,
    staleTime: 15000,
  })
  const gitStatus = gitStatusQuery.data?.isRepo ? gitStatusQuery.data : undefined
  const activeOnlyChanged = Boolean(onlyChanged && gitStatus?.isRepo)
  useEffect(() => {
    if (listing.data) {
      setAddress(listing.data.path)
      callback.current(listing.data.path)
    }
  }, [listing.data])
  useEffect(() => {
    if (follow && cwd) setDirectory(cwd)
  }, [follow, cwd])
  const handledRevealRef = useRef(0)
  const revealHandledCallback = useRef(onRevealHandled)
  revealHandledCallback.current = onRevealHandled
  useEffect(() => {
    if (revealRequest?.path && revealRequest.serial > handledRevealRef.current) {
      handledRevealRef.current = revealRequest.serial
      setDirectory(revealRequest.path)
      setFollow(false)
      revealHandledCallback.current?.(revealRequest.serial)
    }
  }, [revealRequest?.serial, revealRequest?.path])
  useEffect(() => {
    folderPicker.current?.setAttribute('webkitdirectory', '')
  }, [])
  useEffect(() => {
    if (!projectsOpen) {
      projectMenuHadItemsRef.current = false
      projectMenuFocusIndexRef.current = 0
      return
    }
    const items = projectMenuItems(projectMenuRef.current)
    projectMenuHadItemsRef.current = items.length > 0
    projectMenuFocusIndexRef.current = 0
    items[0]?.focus({ preventScroll: true })
    const onDown = (event: MouseEvent) => {
      if (projectMenuRef.current && !projectMenuRef.current.contains(event.target as Node)) {
        closeProjects(false)
      }
    }
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') closeProjects(true)
    }
    window.addEventListener('mousedown', onDown)
    window.addEventListener('keydown', onKey)
    return () => {
      window.removeEventListener('mousedown', onDown)
      window.removeEventListener('keydown', onKey)
    }
  }, [projectsOpen])
  useLayoutEffect(() => {
    if (!projectsOpen) return
    const items = projectMenuItems(projectMenuRef.current)
    if (items.length === 0) {
      if (projectMenuHadItemsRef.current) closeProjects(true)
      return
    }
    projectMenuHadItemsRef.current = true
    const active = document.activeElement
    if (active instanceof HTMLElement && items.includes(active)) {
      projectMenuFocusIndexRef.current = items.indexOf(active)
      return
    }
    if (active === null || active === document.body) {
      const index = Math.min(projectMenuFocusIndexRef.current, items.length - 1)
      items[index]?.focus({ preventScroll: true })
    }
  }, [projectsOpen, pinnedProjects, recentProjects])
  useLayoutEffect(() => {
    const node = contextMenuRef.current
    if (!contextMenu || !node) return
    const rect = node.getBoundingClientRect()
    const maxX = Math.max(8, window.innerWidth - rect.width - 8)
    const maxY = Math.max(8, window.innerHeight - rect.height - 8)
    const nextX = Math.min(Math.max(8, contextMenu.x), maxX)
    const nextY = Math.min(Math.max(8, contextMenu.y), maxY)
    node.style.left = `${nextX}px`
    node.style.top = `${nextY}px`
    const first = node.querySelector<HTMLElement>('[role="menuitem"]:not([disabled])')
    first?.focus({ preventScroll: true })
  }, [contextMenu])
  useEffect(() => {
    if (!contextMenu) return
    const closeMenu = () => closeContextMenu(true)
    const onDown = (event: MouseEvent) => {
      if (contextMenuRef.current && !contextMenuRef.current.contains(event.target as Node)) {
        closeContextMenu(false)
      }
    }
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') closeContextMenu(true)
    }
    window.addEventListener('mousedown', onDown)
    window.addEventListener('keydown', onKey)
    window.addEventListener('scroll', closeMenu, true)
    window.addEventListener('resize', closeMenu)
    return () => {
      window.removeEventListener('mousedown', onDown)
      window.removeEventListener('keydown', onKey)
      window.removeEventListener('scroll', closeMenu, true)
      window.removeEventListener('resize', closeMenu)
    }
  }, [contextMenu])
  function closeProjects(restoreFocus: boolean) {
    setProjectsOpen(false)
    if (restoreFocus) projectTriggerRef.current?.focus()
  }
  function projectMenuItems(container: HTMLElement | null): HTMLElement[] {
    if (!container) return []
    return Array.from(
      container.querySelectorAll<HTMLElement>('[role="menuitem"]:not([disabled])'),
    )
  }
  function rememberProjectMenuFocus(button: HTMLButtonElement) {
    const items = projectMenuItems(projectMenuRef.current)
    const index = items.indexOf(button)
    if (index >= 0) projectMenuFocusIndexRef.current = index
  }
  function closeContextMenu(restoreFocus: boolean) {
    setContextMenu(null)
    const trigger = contextMenuTriggerRef.current
    if (restoreFocus && trigger?.isConnected) trigger.focus({ preventScroll: true })
    contextMenuTriggerRef.current = null
  }
  function handleMenuKeyDown(
    event: ReactKeyboardEvent<HTMLDivElement>,
    close: (restoreFocus: boolean) => void,
  ) {
    if (event.key === 'Escape') {
      event.preventDefault()
      event.stopPropagation()
      close(true)
      return
    }
    if (event.key === 'Tab') {
      close(false)
      return
    }
    const items = Array.from(
      event.currentTarget.querySelectorAll<HTMLElement>(
        '[role="menuitem"]:not([disabled])',
      ),
    )
    if (items.length === 0) return
    const current =
      document.activeElement instanceof HTMLElement ? items.indexOf(document.activeElement) : -1
    let nextIndex: number | null = null
    if (event.key === 'ArrowDown') {
      nextIndex = current < 0 ? 0 : (current + 1) % items.length
    } else if (event.key === 'ArrowUp') {
      nextIndex = current < 0 ? items.length - 1 : (current - 1 + items.length) % items.length
    } else if (event.key === 'Home') {
      nextIndex = 0
    } else if (event.key === 'End') {
      nextIndex = items.length - 1
    }
    if (nextIndex === null) return
    event.preventDefault()
    event.stopPropagation()
    items[nextIndex]?.focus()
  }
  function navigate(path: string) {
    closeContextMenu(false)
    setDirectory(path)
    setFollow(false)
  }
  function toggleDir(path: string) {
    if (!path) return
    setExpanded((previous) => {
      const next = new Set(previous)
      if (next.has(path)) next.delete(path)
      else next.add(path)
      return next
    })
  }
  async function openOperation(next: Operation) {
    closeContextMenu(true)
    setError('')
    setName(next.kind === 'rename' ? next.entry.name : '')
    setOpenAfterCreate(false)
    if (next.kind === 'chmod') setMode(parseInt(next.entry.mode, 8) & 0o777)
    if (next.kind === 'delete' && next.entry.directory) {
      setOperation(next)
      setBusy(true)
      try {
        const usage = await api.usage(terminalID, next.entry.path)
        setOperation({ ...next, usage })
      } catch (problem) {
        setError(messageOf(problem))
      } finally {
        setBusy(false)
      }
      return
    }
    setOperation(next)
  }
  async function mutate() {
    if (!operation) return
    setBusy(true)
    setError('')
    try {
      if (operation.kind === 'touch')
        await api.mutateFile(terminalID, { operation: 'touch', path: operation.parentPath, name })
      if (operation.kind === 'mkdir')
        await api.mutateFile(terminalID, { operation: 'mkdir', path: operation.parentPath, name })
      if (operation.kind === 'rename')
        await api.mutateFile(terminalID, { operation: 'rename', path: operation.entry.path, name })
      if (operation.kind === 'chmod')
        await api.mutateFile(terminalID, {
          operation: 'chmod',
          path: operation.entry.path,
          mode: mode.toString(8).padStart(3, '0'),
        })
      if (operation.kind === 'delete') {
        const usage = operation.usage
        const entries = usage ? usage.files + usage.directories + usage.symlinks : 0
        await api.mutateFile(terminalID, {
          operation: 'delete',
          path: operation.entry.path,
          directory: operation.entry.directory,
          recursive: operation.entry.directory && entries > 0,
          expected: entries,
        })
      }
      if (
        (operation.kind === 'touch' || operation.kind === 'mkdir') &&
        listing.data?.path &&
        operation.parentPath !== listing.data.path
      ) {
        setExpanded((previous) => {
          if (previous.has(operation.parentPath)) return previous
          const next = new Set(previous)
          next.add(operation.parentPath)
          return next
        })
      }
      if (operation.kind === 'rename' || operation.kind === 'delete') {
        const oldPath = operation.entry.path
        const prefix = oldPath.endsWith('/') ? oldPath : `${oldPath}/`
        setExpanded((previous) => {
          let changed = false
          const next = new Set<string>()
          for (const item of previous) {
            if (item === oldPath || item.startsWith(prefix)) changed = true
            else next.add(item)
          }
          return changed ? next : previous
        })
      }
      if (operation.kind === 'touch' || operation.kind === 'mkdir') {
        invalidateDirectoryPaths(queries, terminalID, [operation.parentPath])
      } else {
        const affectedParent = parentPath(operation.entry.path)
        const removed =
          operation.kind === 'rename' || operation.kind === 'delete'
            ? [operation.entry.path]
            : undefined
        invalidateDirectoryPaths(queries, terminalID, [affectedParent], {
          removeSubtrees: removed,
        })
      }
      const shouldOpen = operation.kind === 'touch' && openAfterCreate
      const createdPath =
        operation.kind === 'touch' ? joinRemotePath(operation.parentPath, name) : ''
      setOperation(null)
      if (shouldOpen && createdPath) {
        onEdit(createdPath)
      }
    } catch (problem) {
      setError(messageOf(problem))
    } finally {
      setBusy(false)
    }
  }
  async function copyPath(path: string) {
    try {
      await navigator.clipboard.writeText(path)
      notify(`已复制远端路径：${path}`)
    } catch {
      notify('浏览器未授予剪贴板权限。')
    }
  }
  const entries = useMemo(() => {
    const matched = filterTreeEntriesForSearch(
      listing.data?.entries ?? [],
      hidden,
      search,
      expanded,
    )
    const gitFiltered = filterEntriesByGitChanges(matched, gitStatus, activeOnlyChanged)
    return sortEntries(gitFiltered, sortKey, ascending)
  }, [listing.data, hidden, search, expanded, gitStatus, activeOnlyChanged, sortKey, ascending])
  usePrefetchSubdirectories(
    terminalID,
    entries,
    hidden,
    Boolean(listing.isSuccess && entries.length > 0),
  )
  function sortButton(key: SortKey, label: string) {
    const selected = sortKey === key
    return (
      <button
        className={`sort-button ${selected ? 'selected' : ''}`}
        aria-label={`按${label}排序${selected ? (ascending ? '（升序）' : '（降序）') : ''}`}
        onClick={() => {
          if (selected) setAscending(!ascending)
          else {
            setSortKey(key)
            setAscending(key === 'name')
          }
        }}
      >
        {label}
        {selected && (ascending ? <ArrowUp size={11} /> : <ArrowDown size={11} />)}
      </button>
    )
  }
  const deleteUsage = operation?.kind === 'delete' ? operation.usage : undefined
  return (
    <aside className={`file-panel dock-${dock}`} aria-label="SFTP 文件管理">
      <header className="panel-heading">
        {headerTabs ?? (
          <div>
            <Folder size={16} />
            <h2>远端文件</h2>
            <span className="subtle-badge">SFTP</span>
          </div>
        )}
        <div className="panel-heading-tools">
          {onToggleDock && (
            <button
              type="button"
              className="icon-button"
              title={dock === 'left' ? '停靠到右侧' : '移回左侧'}
              aria-label={dock === 'left' ? '停靠到右侧' : '移回左侧'}
              onClick={onToggleDock}
            >
              {dock === 'left' ? <PanelRight size={14} /> : <PanelLeft size={14} />}
            </button>
          )}
          <button
            type="button"
            className="icon-button"
            aria-label="收起文件面板"
            title="收起文件面板"
            onClick={onHide}
          >
            <X size={15} />
          </button>
        </div>
      </header>
      <div className="file-controls compact">
        <div className="project-bar" ref={projectMenuRef}>
          {onTogglePinProject ? (
            <>
              <button
                ref={projectTriggerRef}
                type="button"
                className={`project-trigger ${projectsOpen ? 'open' : ''}`}
                aria-expanded={projectsOpen}
                aria-haspopup="menu"
                aria-label="切换常用或最近项目"
                onClick={() => setProjectsOpen((open) => !open)}
              >
                <Folder size={12} className="folder-icon" />
                <span>
                  {listing.data
                    ? projectDisplayName({ path: listing.data.path })
                    : '选择项目'}
                </span>
                <span className="sidebar-count">
                  {pinnedProjects.length + recentProjects.length}
                </span>
                <ChevronDown size={12} />
              </button>
              <button
                type="button"
                className={`icon-button bordered compact-icon project-pin-btn ${
                  listing.data && isPathPinned?.(listing.data.path) ? 'starred' : ''
                }`}
                disabled={!listing.data}
                aria-label={
                  listing.data && isPathPinned?.(listing.data.path)
                    ? '取消收藏当前项目'
                    : '收藏当前目录为项目'
                }
                title={
                  listing.data && isPathPinned?.(listing.data.path)
                    ? '取消收藏当前项目'
                    : '收藏当前目录为项目'
                }
                onClick={() => {
                  if (listing.data) onTogglePinProject(listing.data.path)
                }}
              >
                <Star size={12} />
              </button>
            </>
          ) : (
            <span className="project-spacer" />
          )}
          {onOpenInVSCode && (
            <button
              type="button"
              className="icon-button bordered compact-icon"
              disabled={!listing.data}
              aria-label="用 VS Code 打开当前目录"
              title="使用本机 VS Code Remote-SSH 打开当前目录"
              onClick={() => {
                if (listing.data) onOpenInVSCode(listing.data.path)
              }}
            >
              <ExternalLink size={12} />
            </button>
          )}
          <button
            type="button"
            className={`icon-button bordered compact-icon follow-icon ${follow ? 'enabled' : ''}`}
            disabled={!cwd}
            aria-label={follow ? '跟随终端' : '手动目录'}
            aria-pressed={follow}
            title={
              cwd
                ? `${follow ? '已跟随终端目录' : '手动目录（点击跟随终端）'}：${cwd}`
                : '跟随终端（需远端 Shell 发送 OSC 7 目录报告）'
            }
            onClick={() => {
              setFollow(!follow)
              if (!follow && cwd) setDirectory(cwd)
            }}
          >
            <Link2 size={12} />
          </button>
          {onTogglePinProject && projectsOpen && (
              <div
                className="project-menu"
                role="menu"
                aria-label="主机项目目录"
                onKeyDown={(event) => handleMenuKeyDown(event, closeProjects)}
              >
                {pinnedProjects.length === 0 && recentProjects.length === 0 ? (
                  <div className="project-menu-empty" role="none">
                    暂无记录。点右侧星标即可把常用目录收藏为项目。
                  </div>
                ) : (
                  <>
                    {pinnedProjects.length > 0 && (
                      <div className="project-menu-group" role="none">
                        <div className="project-menu-title" role="presentation">
                          已固定项目
                        </div>
                        {pinnedProjects.map((project) => (
                          <div
                            className="project-menu-row"
                            role="none"
                            key={`pin-${project.path}`}
                          >
                            <button
                              type="button"
                              role="menuitem"
                              tabIndex={-1}
                              className="project-menu-open"
                              title={project.path}
                              onClick={() => {
                                navigate(project.path)
                                closeProjects(true)
                              }}
                            >
                              <Star size={11} className="starred-inline" />
                              <span>
                                <strong>{projectDisplayName(project)}</strong>
                                <small>{project.path}</small>
                              </span>
                            </button>
                            <div className="project-menu-actions" role="none">
                              {onCdTerminal && (
                                <button
                                  type="button"
                                  role="menuitem"
                                  tabIndex={-1}
                                  className="icon-button"
                                  title="在终端执行 cd 到此目录"
                                  aria-label={`终端 cd ${projectDisplayName(project)}`}
                                  onClick={() => {
                                    closeProjects(true)
                                    onCdTerminal(project.path)
                                  }}
                                >
                                  <Terminal size={12} />
                                </button>
                              )}
                              {onOpenInVSCode && (
                                <button
                                  type="button"
                                  role="menuitem"
                                  tabIndex={-1}
                                  className="icon-button"
                                  title="用 VS Code 打开"
                                  aria-label={`VS Code 打开 ${projectDisplayName(project)}`}
                                  onClick={() => {
                                    onOpenInVSCode(project.path)
                                    closeProjects(true)
                                  }}
                                >
                                  <ExternalLink size={12} />
                                </button>
                              )}
                              <button
                                type="button"
                                role="menuitem"
                                tabIndex={-1}
                                className="icon-button starred"
                                title="取消收藏"
                                aria-label={`取消收藏 ${projectDisplayName(project)}`}
                                onClick={(event) => {
                                  rememberProjectMenuFocus(event.currentTarget)
                                  onTogglePinProject(project.path)
                                }}
                              >
                                <Star size={12} />
                              </button>
                            </div>
                          </div>
                        ))}
                      </div>
                    )}
                    {recentProjects.length > 0 && (
                      <div className="project-menu-group" role="none">
                        <div className="project-menu-title" role="presentation">
                          最近打开
                        </div>
                        {recentProjects.map((project) => (
                          <div
                            className="project-menu-row"
                            role="none"
                            key={`recent-${project.path}`}
                          >
                            <button
                              type="button"
                              role="menuitem"
                              tabIndex={-1}
                              className="project-menu-open"
                              title={project.path}
                              onClick={() => {
                                navigate(project.path)
                                closeProjects(true)
                              }}
                            >
                              <Folder size={11} className="folder-icon" />
                              <span>
                                <strong>{projectDisplayName(project)}</strong>
                                <small>{project.path}</small>
                              </span>
                            </button>
                            <div className="project-menu-actions" role="none">
                              {onCdTerminal && (
                                <button
                                  type="button"
                                  role="menuitem"
                                  tabIndex={-1}
                                  className="icon-button"
                                  title="在终端执行 cd 到此目录"
                                  aria-label={`终端 cd ${projectDisplayName(project)}`}
                                  onClick={() => {
                                    closeProjects(true)
                                    onCdTerminal(project.path)
                                  }}
                                >
                                  <Terminal size={12} />
                                </button>
                              )}
                              <button
                                type="button"
                                role="menuitem"
                                tabIndex={-1}
                                className="icon-button"
                                title="收藏为项目"
                                aria-label={`收藏项目 ${projectDisplayName(project)}`}
                                onClick={(event) => {
                                  rememberProjectMenuFocus(event.currentTarget)
                                  onTogglePinProject(project.path)
                                }}
                              >
                                <Star size={12} />
                              </button>
                              {onRemoveProject && (
                                <button
                                  type="button"
                                  role="menuitem"
                                  tabIndex={-1}
                                  className="icon-button"
                                  title="移除记录"
                                  aria-label={`移除项目记录 ${projectDisplayName(project)}`}
                                  onClick={(event) => {
                                    rememberProjectMenuFocus(event.currentTarget)
                                    onRemoveProject(project.path)
                                  }}
                                >
                                  <X size={12} />
                                </button>
                              )}
                            </div>
                          </div>
                        ))}
                      </div>
                    )}
                  </>
                )}
              </div>
            )}
          </div>
        <div className="path-toolbar-row">
          <form
            className="path-input"
            onSubmit={(event) => {
              event.preventDefault()
              navigate(address)
            }}
          >
            <button
              type="button"
              className="icon-button"
              aria-label="上级目录"
              disabled={!listing.data || listing.data.path === '/'}
              onClick={() => navigate(parentPath(listing.data?.path ?? '/'))}
            >
              <ArrowUp size={13} />
            </button>
            <input
              aria-label="远端路径"
              value={address}
              onChange={(event) => setAddress(event.target.value)}
              spellCheck={false}
            />
            <button
              className="icon-button"
              type="button"
              aria-label="刷新文件列表"
              title="已开启自动变更同步（切回/终端操作/每10秒校验）· 点击立即全量刷新"
              disabled={listing.isFetching}
              onClick={() => {
                bumpPathInvalidationVersion(terminalID)
                resetBaseline()
                void queries.cancelQueries({
                  predicate: (query) =>
                    query.queryKey[0] === 'files' &&
                    query.queryKey[1] === terminalID &&
                    query.getObserversCount() === 0,
                })
                void queries.invalidateQueries({ queryKey: ['files', terminalID] })
              }}
            >
              <RefreshCw size={12} className={listing.isFetching ? 'spin' : ''} />
            </button>
          </form>
          <button
            type="button"
            className="icon-button bordered compact-icon"
            aria-label="上传"
            title="上传文件"
            disabled={!listing.data}
            onClick={() => picker.current?.click()}
          >
            <Upload size={12} />
          </button>
          <button
            type="button"
            className="icon-button bordered compact-icon"
            aria-label="上传文件夹"
            title="上传文件夹"
            disabled={!listing.data}
            onClick={() => folderPicker.current?.click()}
          >
            <FolderUp size={12} />
          </button>
          <button
            type="button"
            className="icon-button bordered compact-icon"
            aria-label="新建文件"
            title="新建文件"
            disabled={!listing.data}
            onClick={() => {
              if (listing.data) void openOperation({ kind: 'touch', parentPath: listing.data.path })
            }}
          >
            <FilePlus size={12} />
          </button>
          <button
            type="button"
            className="icon-button bordered compact-icon"
            aria-label="新建文件夹"
            title="新建文件夹"
            disabled={!listing.data}
            onClick={() => {
              if (listing.data) void openOperation({ kind: 'mkdir', parentPath: listing.data.path })
            }}
          >
            <FolderPlus size={12} />
          </button>
        </div>
        <input
          ref={picker}
          type="file"
          multiple
          className="visually-hidden"
          aria-label="上传文件"
          onChange={(event) => {
            const files = Array.from(event.target.files ?? [])
            if (files.length && listing.data)
              onUpload(
                files.map((file) => ({ file, relativePath: file.name })),
                listing.data.path,
              )
            event.target.value = ''
          }}
        />
        <input
          ref={folderPicker}
          type="file"
          multiple
          className="visually-hidden"
          aria-label="上传文件夹"
          onChange={(event) => {
            const files = Array.from(event.target.files ?? [])
            if (files.length && listing.data) onUpload(fromFileList(files), listing.data.path)
            event.target.value = ''
          }}
        />
        <div className="file-filter-row">
          <div className="file-search">
            <Search size={12} />
            <input
              aria-label="筛选文件"
              placeholder="筛选…"
              value={search}
              onChange={(event) => setSearch(event.target.value)}
            />
            <label title="显示隐藏文件">
              <input
                type="checkbox"
                checked={hidden}
                onChange={(event) => setHidden(event.target.checked)}
              />
              <span>隐藏</span>
            </label>
          </div>
          <div className="file-sort" role="group" aria-label="排序方式">
            {sortButton('name', '名')}
            {sortButton('size', '大小')}
            {sortButton('modified', '时间')}
          </div>
        </div>
        {gitStatus?.isRepo && (
          <div className="git-bar" aria-label="Git 仓库状态">
            <span
              className="git-branch-badge"
              title={`Git 仓库根目录：${gitStatus.repoRoot}${
                gitStatus.ahead > 0 || gitStatus.behind > 0
                  ? `\n领先 ${gitStatus.ahead} / 落后 ${gitStatus.behind}`
                  : ''
              }\n变更文件数：${gitStatus.changedCount}`}
            >
              <GitBranch size={11} className="git-branch-icon" />
              <span className="git-branch-name">{formatGitBranchLabel(gitStatus)}</span>
              {(gitStatus.ahead > 0 || gitStatus.behind > 0) && (
                <span className="git-sync-counts">
                  {gitStatus.ahead > 0 ? `↑${gitStatus.ahead}` : ''}
                  {gitStatus.ahead > 0 && gitStatus.behind > 0 ? ' ' : ''}
                  {gitStatus.behind > 0 ? `↓${gitStatus.behind}` : ''}
                </span>
              )}
              {gitStatus.changedCount > 0 && (
                <span className="git-changed-count">{gitStatus.changedCount}</span>
              )}
            </span>
            <button
              type="button"
              className={`git-filter-toggle ${activeOnlyChanged ? 'active' : ''}`}
              aria-pressed={activeOnlyChanged}
              title="仅显示有 Git 变更的文件及其祖先目录"
              onClick={() => setOnlyChanged((previous) => !previous)}
            >
              <Filter size={10} />
              <span>仅看变更</span>
            </button>
          </div>
        )}
      </div>
      <div
        className="file-list"
        onDragOver={(event) => {
          if (event.dataTransfer.types.includes('Files')) event.preventDefault()
        }}
        onDrop={(event) => {
          event.preventDefault()
          const target = listing.data?.path
          if (!target) return
          fromDataTransfer(event.dataTransfer)
            .then((items) => onUpload(items, target))
            .catch((problem: unknown) =>
              notify(problem instanceof Error ? problem.message : '无法读取拖入的文件。'),
            )
        }}
      >
        {listing.isPending && (
          <div className="panel-empty">
            <LoaderCircle size={24} className="spin" />
            <p>正在读取远端目录…</p>
          </div>
        )}
        {listing.isError && !listing.data && (
          <div className="panel-empty">
            <Folder size={28} />
            <p>{messageOf(listing.error)}</p>
            <button className="button secondary small" onClick={() => void listing.refetch()}>
              重新读取
            </button>
          </div>
        )}
        {listing.isError && listing.data && (
          <div className="file-tree-status error" role="alert">
            <span>刷新失败：{messageOf(listing.error)}</span>
          </div>
        )}
        {listing.data && entries.length === 0 && (
          <div className="panel-empty">
            <Folder size={30} />
            <p>
              {activeOnlyChanged
                ? '当前目录下没有 Git 变更'
                : search
                  ? '没有匹配的文件'
                  : '目录是空的'}
            </p>
            {activeOnlyChanged ? (
              <button
                type="button"
                className="button secondary small"
                onClick={() => setOnlyChanged(false)}
              >
                显示全部文件
              </button>
            ) : (
              <span>可以将文件或文件夹拖到这里上传</span>
            )}
          </div>
        )}
        {entries.length > 0 && (
          <FileTreeRoot
            entries={entries}
            handlers={{
              terminalID,
              hidden,
              search,
              sortKey,
              ascending,
              expanded,
              contextMenuPath: contextMenu?.entry.path ?? null,
              gitStatus,
              onlyChanged: activeOnlyChanged,
              onToggleDir: toggleDir,
              onSetRoot: navigate,
              onEdit,
              onPreview,
              onCopyPath: (path) => void copyPath(path),
              onInsertPath,
              onDownload,
              onChmod: (entry) => void openOperation({ kind: 'chmod', entry }),
              onRename: (entry) => void openOperation({ kind: 'rename', entry }),
              onDelete: (entry) => void openOperation({ kind: 'delete', entry }),
              onContextMenu: (entry, event) => {
                contextMenuTriggerRef.current = event.currentTarget ?? null
                setContextMenu({ entry, x: event.clientX, y: event.clientY })
              },
              onPrefetchDir: prefetchDir,
            }}
          />
        )}
      </div>
      <footer className="file-footer">
        <span>{listing.data ? `${entries.length} 个项目 · 可拖入终端` : '未读取'}</span>
        <span>{follow ? '目录来自 Shell 报告' : '单击展开目录 · 右键更多操作'}</span>
      </footer>
      {contextMenu && (() => {
        const { entry } = contextMenu
        const isDir = entry.directory && !entry.symlink
        const isExpanded =
          isDir && entry.accessible && Boolean(entry.path) && expanded.has(entry.path)
        const targetDir = isDir ? entry.path : parentPath(entry.path)
        const canPreview = Boolean(
          onPreview && !entry.symlink && !entry.directory && isRenderablePath(entry.name),
        )
        const closeAnd = (action: () => void) => {
          closeContextMenu(true)
          action()
        }
        const downloadItem = !entry.symlink ? (
          onDownload ? (
            <button
              type="button"
              role="menuitem"
              tabIndex={-1}
              className="file-context-menu-item"
              onClick={() => closeAnd(() => onDownload(entry))}
            >
              {isDir ? <FileArchive size={13} /> : <Download size={13} />}
              <span>{isDir ? '打包下载' : '下载'}</span>
            </button>
          ) : (
            <a
              role="menuitem"
              tabIndex={-1}
              className="file-context-menu-item"
              href={
                isDir
                  ? api.archiveURL(terminalID, entry.path)
                  : api.downloadURL(terminalID, entry.path)
              }
              download
              draggable={false}
              onClick={() => closeContextMenu(true)}
            >
              {isDir ? <FileArchive size={13} /> : <Download size={13} />}
              <span>{isDir ? '打包下载' : '下载'}</span>
            </a>
          )
        ) : null
        return (
          <div
            ref={contextMenuRef}
            className="file-context-menu"
            role="menu"
            aria-label={`${entry.name} 操作菜单`}
            style={{ left: `${contextMenu.x}px`, top: `${contextMenu.y}px` }}
            onContextMenu={(event) => event.preventDefault()}
            onKeyDown={(event) => handleMenuKeyDown(event, closeContextMenu)}
          >
            {isDir ? (
              <>
                <button
                  type="button"
                  role="menuitem"
                  tabIndex={-1}
                  className="file-context-menu-item"
                  onClick={() => closeAnd(() => toggleDir(entry.path))}
                >
                  <Folder size={13} />
                  <span>{isExpanded ? '收起文件夹' : '展开文件夹'}</span>
                </button>
                <button
                  type="button"
                  role="menuitem"
                  tabIndex={-1}
                  className="file-context-menu-item"
                  onClick={() => closeAnd(() => navigate(entry.path))}
                >
                  <FolderOpen size={13} />
                  <span>设为根目录</span>
                </button>
              </>
            ) : !entry.symlink ? (
              <button
                type="button"
                role="menuitem"
                tabIndex={-1}
                className="file-context-menu-item"
                onClick={() => closeAnd(() => onEdit(entry.path))}
              >
                <FileCode2 size={13} />
                <span>打开 / 编辑</span>
              </button>
            ) : null}
            {canPreview && (
              <button
                type="button"
                role="menuitem"
                tabIndex={-1}
                className="file-context-menu-item"
                onClick={() => closeAnd(() => onPreview?.(entry.path))}
              >
                <Eye size={13} />
                <span>预览</span>
              </button>
            )}
            {downloadItem}
            {!entry.symlink && <div className="file-context-menu-separator" role="separator" />}
            <button
              type="button"
              role="menuitem"
              tabIndex={-1}
              className="file-context-menu-item"
              onClick={() => void openOperation({ kind: 'touch', parentPath: targetDir })}
            >
              <FilePlus size={13} />
              <span>新建文件</span>
            </button>
            <button
              type="button"
              role="menuitem"
              tabIndex={-1}
              className="file-context-menu-item"
              onClick={() => void openOperation({ kind: 'mkdir', parentPath: targetDir })}
            >
              <FolderPlus size={13} />
              <span>新建文件夹</span>
            </button>
            <div className="file-context-menu-separator" role="separator" />
            {onInsertPath && (
              <button
                type="button"
                role="menuitem"
                tabIndex={-1}
                className="file-context-menu-item"
                onClick={() => closeAnd(() => onInsertPath(entry.path))}
              >
                <CornerDownLeft size={13} />
                <span>写入路径到终端</span>
              </button>
            )}
            <button
              type="button"
              role="menuitem"
              tabIndex={-1}
              className="file-context-menu-item"
              onClick={() => closeAnd(() => void copyPath(entry.path))}
            >
              <ClipboardCopy size={13} />
              <span>复制远端路径</span>
            </button>
            <div className="file-context-menu-separator" role="separator" />
            {!entry.symlink && (
              <>
                <button
                  type="button"
                  role="menuitem"
                  tabIndex={-1}
                  className="file-context-menu-item"
                  onClick={() => void openOperation({ kind: 'rename', entry })}
                >
                  <Pencil size={13} />
                  <span>重命名</span>
                </button>
                <button
                  type="button"
                  role="menuitem"
                  tabIndex={-1}
                  className="file-context-menu-item"
                  onClick={() => void openOperation({ kind: 'chmod', entry })}
                >
                  <KeyRound size={13} />
                  <span>修改权限</span>
                </button>
              </>
            )}
            <button
              type="button"
              role="menuitem"
              tabIndex={-1}
              className="file-context-menu-item danger"
              onClick={() => void openOperation({ kind: 'delete', entry })}
            >
              <Trash2 size={13} />
              <span>删除</span>
            </button>
          </div>
        )
      })()}
      {operation && (
        <Modal
          title={
            operation.kind === 'touch'
              ? '新建文件'
              : operation.kind === 'mkdir'
                ? '新建文件夹'
                : operation.kind === 'rename'
                  ? '重命名'
                  : operation.kind === 'chmod'
                    ? '修改权限'
                    : '确认删除'
          }
          description={`${hostLabel} · ${
            operation.kind === 'touch' || operation.kind === 'mkdir'
              ? operation.parentPath
              : operation.entry.path
          }`}
          onClose={() => {
            if (!busy) setOperation(null)
          }}
        >
          <form
            onSubmit={(event) => {
              event.preventDefault()
              void mutate()
            }}
          >
            <div className="modal-body form-stack">
              {operation.kind === 'delete' &&
                (operation.entry.directory ? (
                  deleteUsage ? (
                    deleteUsage.files + deleteUsage.directories + deleteUsage.symlinks === 0 ? (
                      <p className="muted-copy">这是一个空目录。此操作无法撤销。</p>
                    ) : (
                      <div className="danger-summary">
                        <strong>
                          将递归删除 {deleteUsage.files} 个文件、{deleteUsage.directories}{' '}
                          个子目录和 {deleteUsage.symlinks} 个符号链接（
                          {formatBytes(deleteUsage.bytes)}）。
                        </strong>
                        <span>
                          符号链接只删除链接本身，不跟随到目标。删除前会再次核对数量，内容变化则不删除。此操作无法撤销。
                        </span>
                      </div>
                    )
                  ) : (
                    !error && (
                      <div className="attempt-progress">
                        <LoaderCircle size={15} className="spin" />
                        正在统计目录内容…
                      </div>
                    )
                  )
                ) : (
                  <p className="muted-copy">此操作无法撤销。</p>
                ))}
              {(operation.kind === 'touch' ||
                operation.kind === 'mkdir' ||
                operation.kind === 'rename') && (
                <label>
                  名称
                  <input
                    autoFocus
                    required
                    value={name}
                    placeholder={operation.kind === 'touch' ? '例如 notes.txt' : undefined}
                    onChange={(event) => setName(event.target.value)}
                    maxLength={255}
                  />
                </label>
              )}
              {operation.kind === 'touch' && (
                <label className="checkbox-inline">
                  <input
                    type="checkbox"
                    checked={openAfterCreate}
                    onChange={(event) => setOpenAfterCreate(event.target.checked)}
                  />
                  <span>创建后立即在编辑器中打开</span>
                </label>
              )}
              {operation.kind === 'chmod' && (
                <>
                  <table className="permission-table">
                    <thead>
                      <tr>
                        <th />
                        <th>读</th>
                        <th>写</th>
                        <th>执行</th>
                      </tr>
                    </thead>
                    <tbody>
                      {permissionBits.map(([label, ...bits]) => (
                        <tr key={label}>
                          <th>{label}</th>
                          {bits.map((bit) => (
                            <td key={bit}>
                              <input
                                type="checkbox"
                                aria-label={`${label} ${bit}`}
                                checked={(mode & bit) !== 0}
                                onChange={(event) =>
                                  setMode(event.target.checked ? mode | bit : mode & ~bit)
                                }
                              />
                            </td>
                          ))}
                        </tr>
                      ))}
                    </tbody>
                  </table>
                  <label>
                    八进制权限
                    <input
                      value={mode.toString(8).padStart(3, '0')}
                      pattern="[0-7]{3}"
                      maxLength={3}
                      onChange={(event) => {
                        const parsed = parseInt(event.target.value || '0', 8)
                        if (!Number.isNaN(parsed) && parsed <= 0o777) setMode(parsed)
                      }}
                    />
                  </label>
                  <p className="form-hint">只修改此项本身的权限，不递归，不修改特殊位。</p>
                </>
              )}
              {error && (
                <div className="inline-error" role="alert">
                  {error}
                </div>
              )}
            </div>
            <footer className="modal-footer">
              <button
                type="button"
                className="button secondary"
                disabled={busy}
                onClick={() => setOperation(null)}
              >
                取消
              </button>
              <button
                className={`button ${operation.kind === 'delete' ? 'danger' : 'primary'}`}
                disabled={
                  busy || (operation.kind === 'delete' && operation.entry.directory && !deleteUsage)
                }
              >
                {busy && <LoaderCircle size={15} className="spin" />}
                {operation.kind === 'delete' ? '永久删除' : '确认'}
              </button>
            </footer>
          </form>
        </Modal>
      )}
    </aside>
  )
}
