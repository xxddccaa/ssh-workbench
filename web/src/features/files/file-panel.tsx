import { useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowDown,
  ArrowUp,
  ChevronDown,
  ExternalLink,
  Filter,
  Folder,
  FolderPlus,
  FolderUp,
  GitBranch,
  Link2,
  LoaderCircle,
  PanelLeft,
  PanelRight,
  RefreshCw,
  Search,
  Star,
  Terminal,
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
import { FileTreeRoot, sortEntries, type SortKey } from './file-tree'
import { filterEntriesByGitChanges, formatGitBranchLabel } from './git-status'

export { sortEntries }

type Operation =
  | { kind: 'mkdir' }
  | { kind: 'rename'; entry: FileEntry }
  | { kind: 'delete'; entry: FileEntry; usage?: TreeUsage }
  | { kind: 'chmod'; entry: FileEntry }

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
  onEdit,
  onPreview,
  onHide,
}: {
  terminalID: string
  hostLabel: string
  initialPath: string
  cwd?: string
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
  const [mode, setMode] = useState(0)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const picker = useRef<HTMLInputElement>(null)
  const folderPicker = useRef<HTMLInputElement>(null)
  const projectMenuRef = useRef<HTMLDivElement>(null)
  const callback = useRef(onDirectory)
  callback.current = onDirectory
  const notify = useNotice()
  const queries = useQueryClient()
  const listing = useQuery({
    queryKey: ['files', terminalID, directory],
    queryFn: ({ signal }) => api.files(terminalID, directory, signal),
    retry: false,
    staleTime: 15000,
  })
  const currentDir = listing.data?.path
  const gitStatusQuery = useQuery({
    queryKey: ['files', terminalID, 'git-status', currentDir ?? ''],
    queryFn: ({ signal }) => api.gitStatus(terminalID, currentDir!, signal),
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
    if (!projectsOpen) return
    const onDown = (event: MouseEvent) => {
      if (projectMenuRef.current && !projectMenuRef.current.contains(event.target as Node)) {
        setProjectsOpen(false)
      }
    }
    const onKey = (event: KeyboardEvent) => {
      if (event.key === 'Escape') setProjectsOpen(false)
    }
    window.addEventListener('mousedown', onDown)
    window.addEventListener('keydown', onKey)
    return () => {
      window.removeEventListener('mousedown', onDown)
      window.removeEventListener('keydown', onKey)
    }
  }, [projectsOpen])
  function navigate(path: string) {
    setDirectory(path)
    setFollow(false)
  }
  function toggleDir(path: string) {
    setExpanded((previous) => {
      const next = new Set(previous)
      if (next.has(path)) next.delete(path)
      else next.add(path)
      return next
    })
  }
  async function openOperation(next: Operation) {
    setError('')
    setName(next.kind === 'rename' ? next.entry.name : '')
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
    if (!operation || !listing.data) return
    setBusy(true)
    setError('')
    try {
      if (operation.kind === 'mkdir')
        await api.mutateFile(terminalID, { operation: 'mkdir', path: listing.data.path, name })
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
      await queries.invalidateQueries({ queryKey: ['files', terminalID] })
      setOperation(null)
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
    const matched =
      listing.data?.entries.filter(
        (entry) =>
          (hidden || !entry.name.startsWith('.')) &&
          entry.name.toLocaleLowerCase().includes(search.toLocaleLowerCase()),
      ) ?? []
    const gitFiltered = filterEntriesByGitChanges(matched, gitStatus, activeOnlyChanged)
    return sortEntries(gitFiltered, sortKey, ascending)
  }, [listing.data, hidden, search, gitStatus, activeOnlyChanged, sortKey, ascending])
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
                type="button"
                className={`project-trigger ${projectsOpen ? 'open' : ''}`}
                aria-expanded={projectsOpen}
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
              <div className="project-menu" role="menu" aria-label="主机项目目录">
                {pinnedProjects.length === 0 && recentProjects.length === 0 ? (
                  <div className="project-menu-empty">
                    暂无记录。点右侧星标即可把常用目录收藏为项目。
                  </div>
                ) : (
                  <>
                    {pinnedProjects.length > 0 && (
                      <div className="project-menu-group">
                        <div className="project-menu-title">已固定项目</div>
                        {pinnedProjects.map((project) => (
                          <div className="project-menu-row" key={`pin-${project.path}`}>
                            <button
                              type="button"
                              className="project-menu-open"
                              title={project.path}
                              onClick={() => {
                                navigate(project.path)
                                setProjectsOpen(false)
                              }}
                            >
                              <Star size={11} className="starred-inline" />
                              <span>
                                <strong>{projectDisplayName(project)}</strong>
                                <small>{project.path}</small>
                              </span>
                            </button>
                            <div className="project-menu-actions">
                              {onCdTerminal && (
                                <button
                                  type="button"
                                  className="icon-button"
                                  title="在终端执行 cd 到此目录"
                                  aria-label={`终端 cd ${projectDisplayName(project)}`}
                                  onClick={() => {
                                    onCdTerminal(project.path)
                                    setProjectsOpen(false)
                                  }}
                                >
                                  <Terminal size={12} />
                                </button>
                              )}
                              {onOpenInVSCode && (
                                <button
                                  type="button"
                                  className="icon-button"
                                  title="用 VS Code 打开"
                                  aria-label={`VS Code 打开 ${projectDisplayName(project)}`}
                                  onClick={() => {
                                    onOpenInVSCode(project.path)
                                    setProjectsOpen(false)
                                  }}
                                >
                                  <ExternalLink size={12} />
                                </button>
                              )}
                              <button
                                type="button"
                                className="icon-button starred"
                                title="取消收藏"
                                aria-label={`取消收藏 ${projectDisplayName(project)}`}
                                onClick={() => onTogglePinProject(project.path)}
                              >
                                <Star size={12} />
                              </button>
                            </div>
                          </div>
                        ))}
                      </div>
                    )}
                    {recentProjects.length > 0 && (
                      <div className="project-menu-group">
                        <div className="project-menu-title">最近打开</div>
                        {recentProjects.map((project) => (
                          <div className="project-menu-row" key={`recent-${project.path}`}>
                            <button
                              type="button"
                              className="project-menu-open"
                              title={project.path}
                              onClick={() => {
                                navigate(project.path)
                                setProjectsOpen(false)
                              }}
                            >
                              <Folder size={11} className="folder-icon" />
                              <span>
                                <strong>{projectDisplayName(project)}</strong>
                                <small>{project.path}</small>
                              </span>
                            </button>
                            <div className="project-menu-actions">
                              {onCdTerminal && (
                                <button
                                  type="button"
                                  className="icon-button"
                                  title="在终端执行 cd 到此目录"
                                  aria-label={`终端 cd ${projectDisplayName(project)}`}
                                  onClick={() => {
                                    onCdTerminal(project.path)
                                    setProjectsOpen(false)
                                  }}
                                >
                                  <Terminal size={12} />
                                </button>
                              )}
                              <button
                                type="button"
                                className="icon-button"
                                title="收藏为项目"
                                aria-label={`收藏项目 ${projectDisplayName(project)}`}
                                onClick={() => onTogglePinProject(project.path)}
                              >
                                <Star size={12} />
                              </button>
                              {onRemoveProject && (
                                <button
                                  type="button"
                                  className="icon-button"
                                  title="移除记录"
                                  aria-label={`移除项目记录 ${projectDisplayName(project)}`}
                                  onClick={() => onRemoveProject(project.path)}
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
              disabled={listing.isFetching}
              onClick={() => void queries.invalidateQueries({ queryKey: ['files', terminalID] })}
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
            aria-label="新建文件夹"
            title="新建文件夹"
            disabled={!listing.data}
            onClick={() => void openOperation({ kind: 'mkdir' })}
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
        {listing.isError && (
          <div className="panel-empty">
            <Folder size={28} />
            <p>{messageOf(listing.error)}</p>
            <button className="button secondary small" onClick={() => void listing.refetch()}>
              重新读取
            </button>
          </div>
        )}
        {listing.isSuccess && entries.length === 0 && (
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
              sortKey,
              ascending,
              expanded,
              gitStatus,
              onlyChanged: activeOnlyChanged,
              onToggleDir: toggleDir,
              onSetRoot: navigate,
              onEdit,
              onPreview,
              onCopyPath: (path) => void copyPath(path),
              onInsertPath,
              onChmod: (entry) => void openOperation({ kind: 'chmod', entry }),
              onRename: (entry) => void openOperation({ kind: 'rename', entry }),
              onDelete: (entry) => void openOperation({ kind: 'delete', entry }),
            }}
          />
        )}
      </div>
      <footer className="file-footer">
        <span>{listing.data ? `${entries.length} 个项目 · 可拖入终端` : '未读取'}</span>
        <span>{follow ? '目录来自 Shell 报告' : '单击展开目录 · 双击设根'}</span>
      </footer>
      {operation && (
        <Modal
          title={
            operation.kind === 'mkdir'
              ? '新建文件夹'
              : operation.kind === 'rename'
                ? '重命名'
                : operation.kind === 'chmod'
                  ? '修改权限'
                  : '确认删除'
          }
          description={`${hostLabel} · ${operation.kind === 'mkdir' ? listing.data?.path : operation.entry.path}`}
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
              {(operation.kind === 'mkdir' || operation.kind === 'rename') && (
                <label>
                  名称
                  <input
                    autoFocus
                    required
                    value={name}
                    onChange={(event) => setName(event.target.value)}
                    maxLength={255}
                  />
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
