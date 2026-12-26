import { memo, useEffect, useRef, useState, useSyncExternalStore } from 'react'
import { ArrowDown, ArrowUp, Maximize2, Minimize2, PlugZap, RotateCcw, Search, X } from 'lucide-react'
import '@xterm/xterm/css/xterm.css'
import type { TerminalController } from '../controller/terminal-controller'
import { useNotice } from '../../../shared/ui/notices'
import { fromDataTransfer, type UploadItem } from '../../../shared/lib/upload-items'
import { REMOTE_PATH_MIME } from '../../../shared/lib/remote-path'

const states = {
  connecting: '正在建立通道',
  connected: '已连接',
  reconnecting: '正在重连 · 输入已暂停',
  exited: 'Shell 已结束',
  disconnected: '连接已断开',
}

export const TerminalPane = memo(function TerminalPane({
  slot,
  tabKey,
  sessionID,
  controller,
  title,
  protocol = 'SSH',
  production,
  focused,
  suspended = false,
  canZoom = false,
  zoomed = false,
  allowDrop = false,
  onToggleZoom,
  searchRequest,
  onFocus,
  onDrop,
  onInsertPath,
  onReconnect,
}: {
  slot: number
  tabKey: string
  sessionID: string
  controller: TerminalController
  title: string
  protocol?: string
  production: boolean
  focused: boolean
  suspended?: boolean
  canZoom?: boolean
  zoomed?: boolean
  allowDrop?: boolean
  onToggleZoom?: (slot: number) => void
  searchRequest: number
  onFocus: (slot: number) => void
  onDrop?: (tabKey: string, items: UploadItem[]) => void
  onInsertPath?: (sessionID: string, path: string) => void
  onReconnect: (tabKey: string) => void
}) {
  const container = useRef<HTMLDivElement>(null)
  const [find, setFind] = useState(false)
  const [query, setQuery] = useState('')
  const [dropKind, setDropKind] = useState<null | 'upload' | 'path'>(null)
  const notice = useNotice()
  const status = useSyncExternalStore(controller.subscribe, controller.snapshot)
  const exit = controller.exitState()
  const suspendedRef = useRef(suspended)
  suspendedRef.current = suspended
  useEffect(() => {
    if (!container.current) return
    if (suspendedRef.current) controller.suspendRendering()
    controller.mount(container.current)
    return () => controller.unmount()
  }, [controller])
  useEffect(() => {
    if (suspended) controller.suspendRendering()
    else controller.resumeRendering()
  }, [suspended, controller])
  useEffect(() => {
    if (focused && !suspended) {
      controller.touchWebgl()
      controller.resize()
      controller.focus()
    }
  }, [focused, suspended, controller])
  useEffect(() => {
    if (searchRequest > 0 && focused) setFind(true)
  }, [searchRequest, focused])
  const ended = status === 'exited' || status === 'disconnected'
  let label: string = states[status]
  if (status === 'exited' && exit.code !== undefined) label = `Shell 已结束（退出码 ${exit.code}）`
  if (status === 'exited' && exit.signal) label = `Shell 被信号 ${exit.signal} 终止`
  return (
    <section
      className={`terminal-pane ${focused ? 'active focused' : ''} ${production ? 'production' : ''}`}
      aria-label={`终端 ${title}`}
      onMouseDown={() => onFocus(slot)}
      onDragOver={(event) => {
        if (onInsertPath && event.dataTransfer.types.includes(REMOTE_PATH_MIME)) {
          event.preventDefault()
          event.dataTransfer.dropEffect = 'copy'
          setDropKind('path')
          return
        }
        if (allowDrop && onDrop && event.dataTransfer.types.includes('Files')) {
          event.preventDefault()
          setDropKind('upload')
        }
      }}
      onDragLeave={(event) => {
        if (!dropKind) return
        if (!event.currentTarget.contains(event.relatedTarget as Node)) setDropKind(null)
      }}
      onDrop={(event) => {
        if (onInsertPath && event.dataTransfer.types.includes(REMOTE_PATH_MIME)) {
          event.preventDefault()
          setDropKind(null)
          const rawPath =
            event.dataTransfer.getData(REMOTE_PATH_MIME) ||
            event.dataTransfer.getData('text/plain')
          if (rawPath) onInsertPath(sessionID, rawPath)
          return
        }
        if (!event.dataTransfer.types.includes('Files')) return
        event.preventDefault()
        setDropKind(null)
        if (!allowDrop || !onDrop) return
        fromDataTransfer(event.dataTransfer)
          .then((items) => onDrop(tabKey, items))
          .catch((problem: unknown) =>
            notice(problem instanceof Error ? problem.message : '无法读取拖入的文件。'),
          )
      }}
    >
      <div className="terminal-toolbar">
        <span className={`status-dot ${status === 'connected' ? 'online' : 'waiting'}`} />
        <strong className="terminal-title">{title}</strong>
        {production && <span className="production-badge">生产</span>}
        <span>{label}</span>
        <span className="terminal-protocol">{protocol} / UTF-8</span>
        {status === 'disconnected' && !controller.isRemoteEnded() && (
          <button
            className="icon-button"
            title="尝试恢复原后台会话（不新建 Shell）"
            aria-label={`恢复原会话 ${title}`}
            onClick={() => controller.reattach(true)}
          >
            <PlugZap size={14} />
          </button>
        )}
        {ended && (
          <button
            className="icon-button"
            title="重新连接此主机（新的 Shell，不会恢复原会话）"
            aria-label={`重新连接 ${title}`}
            onClick={() => onReconnect(tabKey)}
          >
            <RotateCcw size={14} />
          </button>
        )}
        {canZoom && onToggleZoom && (
          <button
            className="icon-button"
            title={zoomed ? '还原分屏' : '放大此分屏'}
            aria-label={zoomed ? `还原分屏 ${title}` : `放大分屏 ${title}`}
            aria-pressed={zoomed}
            onClick={() => onToggleZoom(slot)}
          >
            {zoomed ? <Minimize2 size={14} /> : <Maximize2 size={14} />}
          </button>
        )}
        <button
          className="icon-button"
          title="搜索终端输出"
          aria-label="搜索终端输出"
          onClick={() => setFind(!find)}
        >
          <Search size={14} />
        </button>
      </div>
      {find && (
        <div className="terminal-find">
          <Search size={14} />
          <input
            aria-label="搜索终端"
            placeholder="搜索终端输出…"
            value={query}
            autoFocus
            onChange={(event) => {
              setQuery(event.target.value)
              controller.searchText(event.target.value)
            }}
            onKeyDown={(event) => {
              if (event.key === 'Enter' && !event.nativeEvent.isComposing)
                controller.searchText(query, event.shiftKey)
              if (event.key === 'Escape') {
                setFind(false)
                controller.focus()
              }
            }}
          />
          <button
            className="icon-button"
            aria-label="上一处"
            onClick={() => controller.searchText(query, true)}
          >
            <ArrowUp size={14} />
          </button>
          <button
            className="icon-button"
            aria-label="下一处"
            onClick={() => controller.searchText(query)}
          >
            <ArrowDown size={14} />
          </button>
          <button
            className="icon-button"
            aria-label="关闭搜索"
            onClick={() => {
              setFind(false)
              controller.searchText('')
              controller.focus()
            }}
          >
            <X size={14} />
          </button>
        </div>
      )}
      <div ref={container} className="terminal-container" />
      {status !== 'connected' && status !== 'connecting' && (
        <div className="terminal-connection-note">
          {status === 'reconnecting'
            ? '保留现有画面，尝试恢复输出。不会重发命令。'
            : '此终端已停止接收输入。需要新 Shell 时请点击重新连接。'}
        </div>
      )}
      {dropKind === 'path' && (
        <div className="drop-overlay path-drop">
          <strong>写入绝对路径到终端</strong>
          <span>松开插入到当前光标处（前后留空，不自动回车）</span>
        </div>
      )}
      {dropKind === 'upload' && (
        <div className="drop-overlay">
          <strong>上传到这台主机</strong>
          <span>松开后确认远端目录，支持文件夹，不会执行文件</span>
        </div>
      )}
    </section>
  )
})
