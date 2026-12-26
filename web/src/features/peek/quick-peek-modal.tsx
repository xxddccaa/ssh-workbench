import { useEffect, useMemo, useRef, useState, type PointerEvent as ReactPointerEvent } from 'react'
import { useQuery } from '@tanstack/react-query'
import {
  ArrowUp,
  ClipboardCopy,
  Code2,
  CornerDownLeft,
  Download,
  ExternalLink,
  Eye,
  FileCode2,
  Folder,
  FolderOpen,
  LoaderCircle,
  Maximize2,
  Minimize2,
  Pencil,
  Star,
} from 'lucide-react'
import { api, messageOf } from '../../shared/api/client'
import { formatBytes, parentPath, shortDate } from '../../shared/lib/format'
import { Modal } from '../../shared/ui/modal'
import { useNotice } from '../../shared/ui/notices'
import { MarkdownView } from './markdown-view'
import { isHtmlPath, isMarkdownPath, isRenderablePath } from './preview-kind'
import './quick-peek.css'

export interface PeekRequest {
  terminalID: string
  hostName: string
  isLocal: boolean
  path: string
  base?: string
  alt?: string
  line?: number
}

const PEEK_SIZE_STORAGE = 'sshw.quickPeekSize.v1'
const PEEK_LINE_HEIGHT = 20
const PEEK_VIRTUAL_THRESHOLD = 400
const PEEK_OVERSCAN = 40

interface PeekSize {
  width: number
  height: number
}

function defaultPeekSize(): PeekSize {
  return {
    width: Math.min(980, Math.max(480, window.innerWidth - 48)),
    height: Math.min(760, Math.max(300, window.innerHeight - 64)),
  }
}

function clampPeekSize(size: PeekSize): PeekSize {
  const minWidth = Math.min(480, Math.max(240, window.innerWidth - 32))
  const maxWidth = Math.max(minWidth, window.innerWidth - 32)
  const maxHeight = Math.max(300, window.innerHeight - 32)
  return {
    width: Math.round(Math.min(maxWidth, Math.max(minWidth, size.width))),
    height: Math.round(Math.min(maxHeight, Math.max(300, size.height))),
  }
}

function loadPeekSize(): PeekSize {
  try {
    const raw = localStorage.getItem(PEEK_SIZE_STORAGE)
    if (raw) {
      const parsed: unknown = JSON.parse(raw)
      if (
        typeof parsed === 'object' &&
        parsed !== null &&
        typeof (parsed as PeekSize).width === 'number' &&
        typeof (parsed as PeekSize).height === 'number' &&
        Number.isFinite((parsed as PeekSize).width) &&
        Number.isFinite((parsed as PeekSize).height)
      ) {
        return clampPeekSize(parsed as PeekSize)
      }
    }
  } catch {
    // Ignore storage errors.
  }
  return clampPeekSize(defaultPeekSize())
}

function savePeekSize(size: PeekSize) {
  try {
    localStorage.setItem(PEEK_SIZE_STORAGE, JSON.stringify(size))
  } catch {
    // Ignore storage errors.
  }
}

type ResizeEdge = 'left' | 'right' | 'bottom' | 'sw' | 'se'

export function QuickPeekModal({
  target,
  onNavigate,
  onOpenInFiles,
  onOpenInEditor,
  onInsertPath,
  onOpenInVSCode,
  onDownload,
  isPathPinned,
  onTogglePinProject,
  onClose,
}: {
  target: PeekRequest
  onNavigate: (next: PeekRequest) => void
  onOpenInFiles: (directory: string) => void
  onOpenInEditor: (path: string) => void
  onInsertPath?: (path: string) => void
  onOpenInVSCode?: (directory: string) => void
  onDownload?: (path: string, name?: string, size?: number) => void
  isPathPinned?: (path: string) => boolean
  onTogglePinProject?: (path: string) => void
  onClose: () => void
}) {
  const notice = useNotice()
  const [size, setSize] = useState<PeekSize>(() => loadPeekSize())
  const [expanded, setExpanded] = useState(false)
  const [resizing, setResizing] = useState(false)
  const dragRef = useRef<{
    edge: ResizeEdge
    startX: number
    startY: number
    startSize: PeekSize
  } | null>(null)
  const sizeRef = useRef(size)
  sizeRef.current = size
  const [viewMode, setViewMode] = useState<'rendered' | 'source'>(() =>
    isRenderablePath(target.alt ?? target.path) && !target.line ? 'rendered' : 'source',
  )
  const highlightedLineRef = useRef<HTMLDivElement>(null)
  const contentRef = useRef<HTMLDivElement>(null)
  const jumpedKeyRef = useRef('')
  const [scrollTop, setScrollTop] = useState(0)
  const [viewportHeight, setViewportHeight] = useState(600)

  useEffect(() => {
    const onResize = () => setSize((current) => clampPeekSize(current))
    window.addEventListener('resize', onResize)
    return () => window.removeEventListener('resize', onResize)
  }, [])

  function startResize(edge: ResizeEdge, event: ReactPointerEvent<HTMLDivElement>) {
    if (event.button !== 0 || expanded) return
    event.preventDefault()
    event.stopPropagation()
    event.currentTarget.setPointerCapture(event.pointerId)
    dragRef.current = {
      edge,
      startX: event.clientX,
      startY: event.clientY,
      startSize: sizeRef.current,
    }
    setResizing(true)
  }

  function moveResize(event: ReactPointerEvent<HTMLDivElement>) {
    const drag = dragRef.current
    if (!drag) return
    const dx = event.clientX - drag.startX
    const dy = event.clientY - drag.startY
    let width = drag.startSize.width
    let height = drag.startSize.height
    // Modal is centered via margin: auto, so double deltas keep the dragged
    // edge pinned pixel-for-pixel under the cursor.
    if (drag.edge === 'right' || drag.edge === 'se') width += dx * 2
    if (drag.edge === 'left' || drag.edge === 'sw') width -= dx * 2
    if (drag.edge === 'bottom' || drag.edge === 'se' || drag.edge === 'sw') height += dy * 2
    setSize(clampPeekSize({ width, height }))
  }

  function endResize(event: ReactPointerEvent<HTMLDivElement>) {
    if (!dragRef.current) return
    dragRef.current = null
    setResizing(false)
    if (event.currentTarget.hasPointerCapture(event.pointerId)) {
      event.currentTarget.releasePointerCapture(event.pointerId)
    }
    savePeekSize(sizeRef.current)
  }

  function resetSize() {
    const next = clampPeekSize(defaultPeekSize())
    setExpanded(false)
    setSize(next)
    savePeekSize(next)
  }

  const peek = useQuery({
    queryKey: ['peek', target.terminalID, target.path, target.base ?? '', target.alt ?? ''],
    queryFn: ({ signal }) =>
      api.peekPath(target.terminalID, target.path, {
        base: target.base,
        alt: target.alt,
        signal,
      }),
    retry: false,
    staleTime: 0,
  })

  const data = peek.data
  const markdown = !!data && data.kind === 'file' && isMarkdownPath(data.path)
  const htmlFile = !!data && data.kind === 'file' && isHtmlPath(data.path)
  const renderable = markdown || htmlFile

  useEffect(() => {
    if (data?.kind === 'file') {
      setViewMode(isRenderablePath(data.path) && !target.line ? 'rendered' : 'source')
    }
  }, [data?.path, data?.kind, target.line])

  const lines = useMemo(
    () => (data?.content !== undefined ? data.content.split('\n') : []),
    [data?.content],
  )
  const virtualized = viewMode === 'source' && lines.length > PEEK_VIRTUAL_THRESHOLD

  useEffect(() => {
    const element = contentRef.current
    if (!element) return
    const updateHeight = () => {
      if (element.clientHeight > 0) setViewportHeight(element.clientHeight)
    }
    updateHeight()
    if (typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(updateHeight)
    observer.observe(element)
    return () => observer.disconnect()
  }, [size.height, expanded, viewMode, data?.path])

  useEffect(() => {
    setScrollTop(0)
    jumpedKeyRef.current = ''
    if (contentRef.current) contentRef.current.scrollTop = 0
  }, [data?.path, viewMode])

  useEffect(() => {
    if (viewMode !== 'source' || !target.line || data?.content === undefined) return
    const jumpKey = `${data.path}:${target.line}:${viewMode}`
    if (jumpedKeyRef.current === jumpKey) return
    jumpedKeyRef.current = jumpKey
    if (virtualized && contentRef.current) {
      const container = contentRef.current
      const height = container.clientHeight || 600
      const nextTop = Math.max(0, (target.line - 1) * PEEK_LINE_HEIGHT - Math.floor(height / 2))
      container.scrollTop = nextTop
      setScrollTop(nextTop)
      return
    }
    if (highlightedLineRef.current) {
      highlightedLineRef.current.scrollIntoView({ block: 'center' })
    }
  }, [viewMode, target.line, data?.path, data?.content, virtualized])

  const visibleStart = virtualized
    ? Math.max(0, Math.floor(scrollTop / PEEK_LINE_HEIGHT) - PEEK_OVERSCAN)
    : 0
  const visibleEnd = virtualized
    ? Math.min(lines.length, Math.ceil((scrollTop + viewportHeight) / PEEK_LINE_HEIGHT) + PEEK_OVERSCAN)
    : lines.length
  const visibleLines = virtualized ? lines.slice(visibleStart, visibleEnd) : lines
  const topSpacer = virtualized ? visibleStart * PEEK_LINE_HEIGHT : 0
  const bottomSpacer = virtualized ? (lines.length - visibleEnd) * PEEK_LINE_HEIGHT : 0

  const activePath = data?.path ?? target.alt ?? target.path
  const description = data
    ? `${target.hostName} · ${data.path} · ${data.kind === 'directory' ? `${data.entries?.length ?? 0} 项` : formatBytes(data.size)} · ${data.mode}`
    : `${target.hostName} · ${target.alt ?? target.path}`

  async function copyPath() {
    try {
      await navigator.clipboard.writeText(activePath)
      notice(`已复制 ${activePath}`)
    } catch {
      notice(activePath)
    }
  }

  const modalStyle = expanded
    ? { width: 'calc(100vw - 32px)', height: 'calc(100dvh - 32px)' }
    : { width: `${size.width}px`, height: `${size.height}px` }

  const resizeHandles = !expanded ? (
    <>
      {(['left', 'right', 'bottom', 'sw', 'se'] as ResizeEdge[]).map((edge) => (
        <div
          key={edge}
          className={`peek-resize-handle peek-resize-${edge}`}
          title="拖动调整大小（双击恢复默认）"
          aria-hidden="true"
          onPointerDown={(event) => startResize(edge, event)}
          onPointerMove={moveResize}
          onPointerUp={endResize}
          onPointerCancel={endResize}
          onDoubleClick={resetSize}
        />
      ))}
    </>
  ) : undefined

  return (
    <Modal
      wide
      className={`quick-peek-modal ${resizing ? 'resizing' : ''}`}
      style={modalStyle}
      overlay={resizeHandles}
      title={data ? data.name : '快速预览'}
      description={description}
      onClose={onClose}
    >
      <div className="quick-peek">
        <div className="quick-peek-toolbar">
          <div className="quick-peek-toolbar-group">
            {data?.kind === 'directory' && data.path !== '/' && (
              <button
                type="button"
                className="button secondary small"
                onClick={() =>
                  onNavigate({
                    ...target,
                    path: parentPath(data.path),
                    alt: undefined,
                    line: undefined,
                  })
                }
              >
                <ArrowUp size={13} />
                上级目录
              </button>
            )}
            {renderable && !data.truncated && (
              <div className="peek-mode-switch" role="group" aria-label="预览模式">
                <button
                  type="button"
                  className={viewMode === 'rendered' ? 'selected' : ''}
                  aria-pressed={viewMode === 'rendered'}
                  onClick={() => setViewMode('rendered')}
                >
                  <Eye size={13} />
                  预览
                </button>
                <button
                  type="button"
                  className={viewMode === 'source' ? 'selected' : ''}
                  aria-pressed={viewMode === 'source'}
                  onClick={() => setViewMode('source')}
                >
                  <Code2 size={13} />
                  源码
                </button>
              </div>
            )}
            {htmlFile && !data.truncated && viewMode === 'rendered' && (
              <span
                className="subtle-badge"
                title="在隔离沙箱中渲染 HTML/CSS/SVG，禁用脚本且无法访问工作台或会话凭据"
              >
                沙箱预览（禁用脚本）
              </span>
            )}
            {target.line && data?.kind === 'file' && (
              <span className="config-badge">第 {target.line} 行</span>
            )}
          </div>
          <div className="quick-peek-toolbar-group">
            {data && !data.local && data.kind === 'directory' && onTogglePinProject && (
              <button
                type="button"
                className="button secondary small"
                onClick={() => onTogglePinProject(data.path)}
              >
                <Star
                  size={13}
                  className={isPathPinned?.(data.path) ? 'starred-inline' : ''}
                />
                {isPathPinned?.(data.path) ? '已收藏' : '收藏项目'}
              </button>
            )}
            {data && !data.local && onInsertPath && (
              <button
                type="button"
                className="button secondary small"
                onClick={() => onInsertPath(data.path)}
              >
                <CornerDownLeft size={13} />
                插入路径
              </button>
            )}
            <button
              type="button"
              className="button secondary small"
              onClick={() => void copyPath()}
            >
              <ClipboardCopy size={13} />
              复制路径
            </button>
            {data && !data.local && onOpenInVSCode && (
              <button
                type="button"
                className="button secondary small"
                onClick={() =>
                  onOpenInVSCode(data.kind === 'directory' ? data.path : parentPath(data.path))
                }
              >
                <ExternalLink size={13} />
                VS Code
              </button>
            )}
            <button
              type="button"
              className="button secondary small"
              title={expanded ? '还原自定义尺寸' : '铺满窗口'}
              aria-label={expanded ? '还原自定义尺寸' : '铺满窗口'}
              onClick={() => setExpanded((current) => !current)}
            >
              {expanded ? <Minimize2 size={13} /> : <Maximize2 size={13} />}
              {expanded ? '还原' : '铺满'}
            </button>
            {data && !data.local && (
              <button
                type="button"
                className="button secondary small"
                onClick={() => {
                  onClose()
                  onOpenInFiles(data.kind === 'directory' ? data.path : parentPath(data.path))
                }}
              >
                <FolderOpen size={13} />
                文件面板
              </button>
            )}
            {data && data.kind === 'file' && !data.local && !data.truncated && (
              <button
                type="button"
                className="button secondary small"
                onClick={() => {
                  onClose()
                  onOpenInEditor(data.path)
                }}
              >
                <Pencil size={13} />
                编辑
              </button>
            )}
            {data && data.kind === 'file' && !data.local && (
              onDownload ? (
                <button
                  type="button"
                  className="button secondary small"
                  onClick={() => onDownload(data.path, data.name, data.size)}
                >
                  <Download size={13} />
                  下载
                </button>
              ) : (
                <a
                  className="button secondary small"
                  href={api.downloadURL(target.terminalID, data.path)}
                >
                  <Download size={13} />
                  下载
                </a>
              )
            )}
          </div>
        </div>

        <div
          ref={contentRef}
          className={`quick-peek-content ${viewMode === 'rendered' && htmlFile && !data?.truncated ? 'html-preview' : ''}`}
          onScroll={
            virtualized
              ? (event) => {
                  const next = event.currentTarget.scrollTop
                  setScrollTop(next)
                }
              : undefined
          }
        >
          {peek.isPending ? (
            <div className="quick-peek-state" role="status">
              <LoaderCircle size={18} className="spin" />
              正在读取 {target.alt ?? target.path}…
            </div>
          ) : peek.isError ? (
            <div className="quick-peek-state error" role="alert">
              {messageOf(peek.error)}
            </div>
          ) : data?.kind === 'directory' ? (
            <div className="quick-peek-dir">
              {data.truncated && data.reason && (
                <div className="quick-peek-note">{data.reason}</div>
              )}
              {(data.entries ?? []).length === 0 ? (
                <div className="quick-peek-state">空目录</div>
              ) : (
                (data.entries ?? []).map((entry) => (
                  <div className="quick-peek-entry-row" key={entry.path || entry.name}>
                    <button
                      type="button"
                      className="quick-peek-entry"
                      disabled={!entry.accessible || !entry.path}
                      onClick={() =>
                        onNavigate({
                          ...target,
                          path: entry.path,
                          alt: undefined,
                          line: undefined,
                        })
                      }
                    >
                      <span className="quick-peek-entry-name">
                        {entry.directory ? <Folder size={15} /> : <FileCode2 size={15} />}
                        <strong>{entry.name}</strong>
                      </span>
                      <span className="quick-peek-entry-meta">
                        {entry.directory ? '文件夹' : formatBytes(entry.size)} · {entry.mode} ·{' '}
                        {shortDate(entry.modifiedAt)}
                      </span>
                    </button>
                    {!data.local && entry.accessible && entry.path && onInsertPath && (
                      <button
                        type="button"
                        className="icon-button quick-peek-insert"
                        title="写入绝对路径到终端"
                        aria-label={`插入路径 ${entry.name}`}
                        onClick={() => onInsertPath(entry.path)}
                      >
                        <CornerDownLeft size={13} />
                      </button>
                    )}
                  </div>
                ))
              )}
            </div>
          ) : data?.truncated ? (
            <div className="quick-peek-state">
              <p>{data.reason ?? '该文件无法直接预览。'}</p>
              {!data.local && (
                onDownload ? (
                  <button
                    type="button"
                    className="button primary small"
                    onClick={() => onDownload(data.path, data.name, data.size)}
                  >
                    <Download size={14} />
                    下载文件
                  </button>
                ) : (
                  <a
                    className="button primary small"
                    href={api.downloadURL(target.terminalID, data.path)}
                  >
                    <Download size={14} />
                    下载文件
                  </a>
                )
              )}
            </div>
          ) : viewMode === 'rendered' && markdown ? (
            <MarkdownView content={data?.content ?? ''} />
          ) : viewMode === 'rendered' && htmlFile ? (
            <iframe
              sandbox=""
              referrerPolicy="no-referrer"
              title={data?.name ?? 'HTML 预览'}
              className="quick-peek-html-frame"
              srcDoc={data?.content ?? ''}
            />
          ) : (
            <div
              className="quick-peek-code"
              role="region"
              aria-label="文件内容"
              style={
                virtualized
                  ? { paddingTop: `${topSpacer}px`, paddingBottom: `${bottomSpacer}px` }
                  : undefined
              }
            >
              {visibleLines.map((line, index) => {
                const number = visibleStart + index + 1
                const active = target.line === number
                return (
                  <div
                    key={number}
                    ref={active ? highlightedLineRef : undefined}
                    className={`peek-code-line ${active ? 'highlighted' : ''}`}
                  >
                    <span className="peek-line-no">{number}</span>
                    <span className="peek-line-text">{line || ' '}</span>
                  </div>
                )
              })}
            </div>
          )}
        </div>
      </div>
    </Modal>
  )
}
