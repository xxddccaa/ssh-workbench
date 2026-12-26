import { lazy, Suspense, useCallback, useEffect, useMemo, useState } from 'react'
import {
  Columns2,
  ExternalLink,
  Eye,
  FileCode2,
  LoaderCircle,
  Maximize2,
  Pencil,
  RotateCcw,
  Save,
  X,
} from 'lucide-react'
import { api, messageOf } from '../../shared/api/client'
import type { RemoteDocument } from '../../shared/api/types'
import { MarkdownView } from '../peek/markdown-view'
import { isHtmlPath, isMarkdownPath, isRenderablePath } from '../peek/preview-kind'
import {
  convertMixedToLF,
  isEditorContentDirty,
  normalizeLineEndingsForCompare,
} from './editor-utils'
import '../peek/quick-peek.css'

const MonacoEditor = lazy(() => import('./monaco-editor'))

export type DocumentSource =
  { kind: 'remote'; terminalID: string; path: string } | { kind: 'local'; documentID: string }

function loadFrom(source: DocumentSource, signal?: AbortSignal): Promise<RemoteDocument> {
  return source.kind === 'remote'
    ? api.document(source.terminalID, source.path, signal)
    : api.localDocument(source.documentID, signal)
}

function saveTo(source: DocumentSource, document: RemoteDocument): Promise<RemoteDocument> {
  if (source.kind === 'remote') return api.saveDocument(source.terminalID, document)
  const { path, content, version, lineEnding, bom } = document
  return api.saveLocalDocument(source.documentID, { path, content, version, lineEnding, bom })
}

export function EditorPanel({
  source,
  theme,
  standalone = false,
  layoutMode = 'split',
  onToggleLayout,
  onClose,
  onDirtyChange,
  onSaved,
}: {
  source: DocumentSource
  theme: 'dark' | 'light'
  standalone?: boolean
  layoutMode?: 'split' | 'full'
  onToggleLayout?: () => void
  onClose?: () => void
  onDirtyChange?: (dirty: boolean) => void
  onSaved?: (document: RemoteDocument) => void
}) {
  const [document, setDocument] = useState<RemoteDocument | null>(null)
  const [content, setContent] = useState('')
  const [convertedToLF, setConvertedToLF] = useState(false)
  const [error, setError] = useState('')
  const [saving, setSaving] = useState(false)
  const [loading, setLoading] = useState(true)
  const [saved, setSaved] = useState(false)
  const [previewing, setPreviewing] = useState(false)
  const sourceKind = source.kind
  const remoteTerminalID = source.kind === 'remote' ? source.terminalID : ''
  const remotePath = source.kind === 'remote' ? source.path : ''
  const localDocumentID = source.kind === 'local' ? source.documentID : ''
  const sourceKey =
    sourceKind === 'remote' ? `${remoteTerminalID}:${remotePath}` : `local:${localDocumentID}`
  const path = sourceKind === 'remote' ? remotePath : (document?.path ?? '本机文件')
  const markdown = isMarkdownPath(path)
  const htmlFile = isHtmlPath(path)
  const renderable = isRenderablePath(path)
  const baselineContent = useMemo(
    () => (document ? normalizeLineEndingsForCompare(document.content) : ''),
    [document],
  )
  const isMixedLocked = document?.lineEnding === 'mixed' && !convertedToLF
  const effectiveLineEnding = convertedToLF ? 'lf' : document?.lineEnding
  const dirty =
    document !== null &&
    !isMixedLocked &&
    isEditorContentDirty(content, baselineContent, convertedToLF, isMixedLocked)
  useEffect(() => {
    setPreviewing(false)
    setConvertedToLF(false)
  }, [sourceKey])
  useEffect(() => {
    onDirtyChange?.(dirty)
  }, [dirty, onDirtyChange])
  const load = useCallback(
    async (signal?: AbortSignal) => {
      setLoading(true)
      setError('')
      try {
        const target: DocumentSource =
          sourceKind === 'remote'
            ? { kind: 'remote', terminalID: remoteTerminalID, path: remotePath }
            : { kind: 'local', documentID: localDocumentID }
        const loaded = await loadFrom(target, signal)
        setDocument(loaded)
        setContent(loaded.content)
        setConvertedToLF(false)
        setSaved(false)
      } catch (problem) {
        if (!signal?.aborted) setError(messageOf(problem))
      } finally {
        if (!signal?.aborted) setLoading(false)
      }
    },
    [sourceKind, remoteTerminalID, remotePath, localDocumentID],
  )
  useEffect(() => {
    const abort = new AbortController()
    void load(abort.signal)
    return () => abort.abort()
  }, [load])
  useEffect(() => {
    const preventLoss = (event: BeforeUnloadEvent) => {
      if (dirty) {
        event.preventDefault()
        event.returnValue = ''
      }
    }
    window.addEventListener('beforeunload', preventLoss)
    return () => window.removeEventListener('beforeunload', preventLoss)
  }, [dirty])
  function convertToLF() {
    if (!document || document.lineEnding !== 'mixed' || convertedToLF) return
    setContent((current) => convertMixedToLF(current))
    setConvertedToLF(true)
    setSaved(false)
    setError('')
  }
  async function save() {
    if (!document || saving || !dirty || isMixedLocked) return
    setSaving(true)
    setError('')
    setSaved(false)
    try {
      const payload = convertedToLF
        ? { ...document, content, lineEnding: 'lf' as const }
        : { ...document, content }
      const next = await saveTo(source, payload)
      setDocument(next)
      setContent(next.content)
      setConvertedToLF(false)
      setSaved(true)
      onSaved?.(next)
    } catch (problem) {
      setError(messageOf(problem))
    } finally {
      setSaving(false)
    }
  }
  function close() {
    if (!dirty || window.confirm('文件有未保存的修改，确认放弃？')) onClose?.()
  }
  function newWindow() {
    if (source.kind !== 'remote') return
    const target = new URL('/editor', location.href)
    target.searchParams.set('terminal', source.terminalID)
    target.searchParams.set('path', source.path)
    window.open(target, '_blank', 'noopener,noreferrer')
  }
  return (
    <section
      className={`editor-panel ${standalone ? 'standalone-editor' : ''}`}
      aria-label="远端文本编辑器"
    >
      <header className="editor-heading">
        <FileCode2 size={16} />
        <div>
          <strong>
            {path.split('/').pop()}
            {dirty && <span className="dirty-dot" />}
          </strong>
          <span title={path}>{path}</span>
        </div>
        {renderable && document && (
          <>
            {htmlFile && previewing && (
              <span
                className="subtle-badge"
                title="在隔离沙箱中渲染 HTML/CSS/SVG，禁用脚本且无法访问工作台或会话凭据"
              >
                沙箱预览
              </span>
            )}
            <button
              type="button"
              className="button secondary small"
              aria-pressed={previewing}
              title={previewing ? '返回代码编辑' : '预览 Markdown / HTML 渲染效果'}
              onClick={() => setPreviewing((current) => !current)}
            >
              {previewing ? <Pencil size={14} /> : <Eye size={14} />}
              {previewing ? '编辑' : '预览'}
            </button>
          </>
        )}
        {!standalone && onToggleLayout && (
          <button
            type="button"
            className="icon-button"
            title={layoutMode === 'full' ? '切换为同屏分栏' : '切换为全屏编辑'}
            aria-label={layoutMode === 'full' ? '切换为同屏分栏' : '切换为全屏编辑'}
            aria-pressed={layoutMode === 'full'}
            onClick={onToggleLayout}
          >
            {layoutMode === 'full' ? <Columns2 size={15} /> : <Maximize2 size={14} />}
          </button>
        )}
        <button
          className="icon-button"
          title="重新读取"
          aria-label="重新读取文件"
          disabled={loading || saving}
          onClick={() => {
            if (!dirty || window.confirm('放弃未保存的修改并重新读取？')) void load()
          }}
        >
          <RotateCcw size={15} />
        </button>
        {!standalone && source.kind === 'remote' && (
          <button
            className="icon-button"
            title="新窗口编辑"
            aria-label="新窗口编辑"
            onClick={newWindow}
          >
            <ExternalLink size={15} />
          </button>
        )}
        <button
          className="button primary small"
          disabled={!dirty || saving || isMixedLocked}
          onClick={() => void save()}
        >
          {saving ? <LoaderCircle size={14} className="spin" /> : <Save size={14} />}保存
        </button>
        {onClose && (
          <button className="icon-button" aria-label="关闭编辑器" onClick={close}>
            <X size={16} />
          </button>
        )}
      </header>
      {error && (
        <div className="editor-error" role="alert">
          {error}
        </div>
      )}
      {!loading && document && isMixedLocked && (
        <div className="editor-banner warning" role="status">
          <span>此文件混用了换行符（LF / CRLF / CR），已启用只读保护以避免静默改写格式。</span>
          <button type="button" className="button secondary small" onClick={convertToLF}>
            统一转换为 LF 后编辑
          </button>
        </div>
      )}
      {!loading && document && convertedToLF && (
        <div className="editor-banner info" role="status">
          <span>已将换行符统一为 LF，点击保存后写入文件；重新读取可放弃转换。</span>
        </div>
      )}
      {loading ? (
        <div className="editor-loading">
          <LoaderCircle size={25} className="spin" />
          <p>读取文本…</p>
        </div>
      ) : document ? (
        previewing && markdown ? (
          <div className="editor-preview" role="region" aria-label="Markdown 预览">
            <MarkdownView content={content} />
          </div>
        ) : previewing && htmlFile ? (
          <div className="editor-preview html-preview" role="region" aria-label="HTML 沙箱预览">
            <iframe
              sandbox=""
              referrerPolicy="no-referrer"
              title={path.split('/').pop() ?? 'HTML 预览'}
              className="quick-peek-html-frame"
              srcDoc={content}
            />
          </div>
        ) : (
          <Suspense fallback={<div className="editor-loading">加载本地编辑器资源…</div>}>
            <MonacoEditor
              path={path}
              value={content}
              theme={theme}
              readOnly={saving || isMixedLocked}
              onChange={(value) => {
                if (isMixedLocked) return
                setContent(value)
                setSaved(false)
              }}
              onSave={() => void save()}
            />
          </Suspense>
        )
      ) : (
        <div className="editor-loading">
          <FileCode2 size={32} />
          <p>文件未加载，不会进行任何写入。</p>
        </div>
      )}
      <footer className="editor-footer">
        <span>
          {saved
            ? source.kind === 'local'
              ? '已保存到本机文件'
              : '已保存到远端'
            : isMixedLocked
              ? '混合换行 · 只读保护'
              : convertedToLF
                ? '待保存为 LF'
                : dirty
                  ? '有未保存的修改'
                  : '先检测冲突，再原子替换'}
        </span>
        <span>
          UTF-8{document?.bom ? ' BOM' : ''} · {effectiveLineEnding?.toUpperCase() ?? '—'} · ≤ 2
          MiB
        </span>
      </footer>
    </section>
  )
}
