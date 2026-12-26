import { useEffect, useRef } from 'react'
import * as monaco from 'monaco-editor/editor/editor.api.js'
import EditorWorker from 'monaco-editor/editor/editor.worker.js?worker'
import 'monaco-editor/editor/browser/coreCommands.js'
import 'monaco-editor/editor/contrib/bracketMatching/browser/bracketMatching.js'
import 'monaco-editor/editor/contrib/clipboard/browser/clipboard.js'
import 'monaco-editor/editor/contrib/comment/browser/comment.js'
import 'monaco-editor/editor/contrib/contextmenu/browser/contextmenu.js'
import 'monaco-editor/editor/contrib/find/browser/findController.js'
import 'monaco-editor/editor/contrib/folding/browser/folding.js'
import 'monaco-editor/editor/contrib/indentation/browser/indentation.js'
import 'monaco-editor/editor/contrib/lineSelection/browser/lineSelection.js'
import 'monaco-editor/editor/contrib/linesOperations/browser/linesOperations.js'
import 'monaco-editor/editor/contrib/multicursor/browser/multicursor.js'
import 'monaco-editor/editor/contrib/wordOperations/browser/wordOperations.js'
import 'monaco-editor/features/codicon/register.js'

self.MonacoEnvironment = { getWorker: () => new EditorWorker() }

let jsonRegistered = false

function ensureJsonLanguage() {
  if (jsonRegistered) return
  jsonRegistered = true
  monaco.languages.register({ id: 'json' })
  monaco.languages.setMonarchTokensProvider('json', {
    tokenizer: {
      root: [
        [/\/\/.*$/, 'comment'],
        [/\/\*/, 'comment', '@comment'],
        [/"([^"\\]|\\.)*"(?=\s*:)/, 'type.identifier'],
        [/"([^"\\]|\\.)*"/, 'string'],
        [/-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?/, 'number'],
        [/\b(?:true|false|null)\b/, 'keyword'],
        [/[{}[\],:]/, 'delimiter'],
      ],
      comment: [
        [/[^/*]+/, 'comment'],
        [/\*\//, 'comment', '@pop'],
        [/[/*]/, 'comment'],
      ],
    },
  })
}

export const lazyLanguageLoaders: Record<string, () => Promise<unknown>> = {
  go: () => import('monaco-editor/languages/definitions/go/register.js'),
  shell: () => import('monaco-editor/languages/definitions/shell/register.js'),
  yaml: () => import('monaco-editor/languages/definitions/yaml/register.js'),
  markdown: () => import('monaco-editor/languages/definitions/markdown/register.js'),
  javascript: () => import('monaco-editor/languages/definitions/javascript/register.js'),
  python: () => import('monaco-editor/languages/definitions/python/register.js'),
  typescript: () => import('monaco-editor/languages/definitions/typescript/register.js'),
  dockerfile: () => import('monaco-editor/languages/definitions/dockerfile/register.js'),
  ini: () => import('monaco-editor/languages/definitions/ini/register.js'),
  sql: () => import('monaco-editor/languages/definitions/sql/register.js'),
  html: () => import('monaco-editor/languages/definitions/html/register.js'),
  css: () => import('monaco-editor/languages/definitions/css/register.js'),
  scss: () => import('monaco-editor/languages/definitions/scss/register.js'),
  xml: () => import('monaco-editor/languages/definitions/xml/register.js'),
  rust: () => import('monaco-editor/languages/definitions/rust/register.js'),
  cpp: () => import('monaco-editor/languages/definitions/cpp/register.js'),
  java: () => import('monaco-editor/languages/definitions/java/register.js'),
  kotlin: () => import('monaco-editor/languages/definitions/kotlin/register.js'),
  ruby: () => import('monaco-editor/languages/definitions/ruby/register.js'),
  php: () => import('monaco-editor/languages/definitions/php/register.js'),
  lua: () => import('monaco-editor/languages/definitions/lua/register.js'),
  perl: () => import('monaco-editor/languages/definitions/perl/register.js'),
  powershell: () => import('monaco-editor/languages/definitions/powershell/register.js'),
  bat: () => import('monaco-editor/languages/definitions/bat/register.js'),
  hcl: () => import('monaco-editor/languages/definitions/hcl/register.js'),
  protobuf: () => import('monaco-editor/languages/definitions/protobuf/register.js'),
  graphql: () => import('monaco-editor/languages/definitions/graphql/register.js'),
}

export const loadedLanguages = new Set<string>(['plaintext'])

const pendingLanguageLoads = new Map<string, Promise<void>>()

function ensureLanguageLoaded(languageId: string): Promise<void> {
  if (loadedLanguages.has(languageId)) return Promise.resolve()
  const loader = lazyLanguageLoaders[languageId]
  if (!loader) return Promise.resolve()
  const pending = pendingLanguageLoads.get(languageId)
  if (pending) return pending
  const task = loader()
    .then(() => {
      loadedLanguages.add(languageId)
    })
    .catch(() => undefined)
    .finally(() => {
      pendingLanguageLoads.delete(languageId)
    })
  pendingLanguageLoads.set(languageId, task)
  return task
}

const basenameLanguages: Record<string, string> = {
  dockerfile: 'dockerfile',
  containerfile: 'dockerfile',
  makefile: 'shell',
  gnumakefile: 'shell',
  vagrantfile: 'ruby',
  gemfile: 'ruby',
  rakefile: 'ruby',
  '.bashrc': 'shell',
  '.bash_profile': 'shell',
  '.zshrc': 'shell',
  '.zprofile': 'shell',
  '.profile': 'shell',
  '.env': 'ini',
  '.gitconfig': 'ini',
  '.npmrc': 'ini',
  '.editorconfig': 'ini',
  '.gitignore': 'ini',
  '.dockerignore': 'ini',
}

const extensionLanguages: Record<string, string> = {
  go: 'go',
  sh: 'shell',
  bash: 'shell',
  zsh: 'shell',
  ksh: 'shell',
  fish: 'shell',
  yaml: 'yaml',
  yml: 'yaml',
  md: 'markdown',
  markdown: 'markdown',
  js: 'javascript',
  mjs: 'javascript',
  cjs: 'javascript',
  jsx: 'javascript',
  ts: 'typescript',
  mts: 'typescript',
  cts: 'typescript',
  tsx: 'typescript',
  py: 'python',
  pyw: 'python',
  json: 'json',
  jsonc: 'json',
  toml: 'ini',
  ini: 'ini',
  cfg: 'ini',
  conf: 'ini',
  properties: 'ini',
  service: 'ini',
  socket: 'ini',
  timer: 'ini',
  env: 'ini',
  dockerfile: 'dockerfile',
  sql: 'sql',
  html: 'html',
  htm: 'html',
  svg: 'xml',
  xml: 'xml',
  plist: 'xml',
  css: 'css',
  scss: 'scss',
  rs: 'rust',
  c: 'cpp',
  h: 'cpp',
  cc: 'cpp',
  cpp: 'cpp',
  cxx: 'cpp',
  hpp: 'cpp',
  java: 'java',
  kt: 'kotlin',
  kts: 'kotlin',
  rb: 'ruby',
  php: 'php',
  lua: 'lua',
  pl: 'perl',
  pm: 'perl',
  ps1: 'powershell',
  psm1: 'powershell',
  bat: 'bat',
  cmd: 'bat',
  tf: 'hcl',
  tfvars: 'hcl',
  hcl: 'hcl',
  proto: 'protobuf',
  graphql: 'graphql',
  gql: 'graphql',
}

export function languageOf(path: string): string {
  const filename = (path.split(/[\\/]/).pop() ?? '').toLowerCase()
  if (filename in basenameLanguages) return basenameLanguages[filename]
  if (filename.startsWith('dockerfile.')) return 'dockerfile'
  if (filename.startsWith('.env.')) return 'ini'
  const dot = filename.lastIndexOf('.')
  if (dot <= 0) return 'plaintext'
  const extension = filename.slice(dot + 1)
  return extensionLanguages[extension] ?? 'plaintext'
}

export interface MinimalTextChange {
  startOffset: number
  endOffset: number
  text: string
}

type LineEnding = '\n' | '\r\n'

const EOL_LF = 0 as monaco.editor.EndOfLineSequence
const EOL_CRLF = 1 as monaco.editor.EndOfLineSequence

interface LineEndingCounts {
  cr: number
  lf: number
  crlf: number
}

function isHighSurrogate(code: number): boolean {
  return code >= 0xd800 && code <= 0xdbff
}

function isLowSurrogate(code: number): boolean {
  return code >= 0xdc00 && code <= 0xdfff
}

function splitsSurrogatePair(text: string, offset: number): boolean {
  if (offset <= 0 || offset >= text.length) return false
  return isHighSurrogate(text.charCodeAt(offset - 1)) && isLowSurrogate(text.charCodeAt(offset))
}

function splitsLineEnding(text: string, offset: number): boolean {
  if (offset <= 0 || offset >= text.length) return false
  return text.charCodeAt(offset - 1) === 13 && text.charCodeAt(offset) === 10
}

function countLineEndings(value: string): LineEndingCounts {
  const counts: LineEndingCounts = { cr: 0, lf: 0, crlf: 0 }
  for (let index = 0; index < value.length; index += 1) {
    const code = value.charCodeAt(index)
    if (code === 13) {
      if (value.charCodeAt(index + 1) === 10) {
        counts.crlf += 1
        index += 1
      } else {
        counts.cr += 1
      }
    } else if (code === 10) {
      counts.lf += 1
    }
  }
  return counts
}

function targetLineEnding(counts: LineEndingCounts, fallback: string): LineEnding {
  if (counts.crlf > 0 && counts.lf === 0 && counts.cr === 0) return '\r\n'
  if (counts.lf > 0 && counts.crlf === 0 && counts.cr === 0) return '\n'
  return fallback === '\r\n' ? '\r\n' : '\n'
}

function normalizeLineEndings(value: string, eol: LineEnding, counts: LineEndingCounts): string {
  if (eol === '\n') {
    return counts.crlf > 0 || counts.cr > 0 ? value.replace(/\r\n|\r/g, '\n') : value
  }
  return counts.lf > 0 || counts.cr > 0 ? value.replace(/\r\n|\r|\n/g, '\r\n') : value
}

export function computeMinimalTextChange(current: string, next: string): MinimalTextChange | null {
  if (current === next) return null
  const sharedLength = Math.min(current.length, next.length)
  let prefixLength = 0
  while (
    prefixLength < sharedLength &&
    current.charCodeAt(prefixLength) === next.charCodeAt(prefixLength)
  ) {
    prefixLength += 1
  }
  while (
    prefixLength > 0 &&
    (splitsSurrogatePair(current, prefixLength) ||
      splitsSurrogatePair(next, prefixLength) ||
      splitsLineEnding(current, prefixLength) ||
      splitsLineEnding(next, prefixLength))
  ) {
    prefixLength -= 1
  }
  let suffixLength = 0
  while (
    suffixLength < sharedLength - prefixLength &&
    current.charCodeAt(current.length - 1 - suffixLength) ===
      next.charCodeAt(next.length - 1 - suffixLength)
  ) {
    suffixLength += 1
  }
  while (
    suffixLength > 0 &&
    (splitsSurrogatePair(current, current.length - suffixLength) ||
      splitsSurrogatePair(next, next.length - suffixLength) ||
      splitsLineEnding(current, current.length - suffixLength) ||
      splitsLineEnding(next, next.length - suffixLength))
  ) {
    suffixLength -= 1
  }
  return {
    startOffset: prefixLength,
    endOffset: current.length - suffixLength,
    text: next.slice(prefixLength, next.length - suffixLength),
  }
}

export function replaceEditorValuePreservingView(
  editor: monaco.editor.IStandaloneCodeEditor,
  value: string,
): boolean {
  const model = editor.getModel()
  if (!model) return false
  const currentValue = model.getValue()
  if (currentValue === value) return false
  const counts = countLineEndings(value)
  const currentEOL = model.getEOL()
  const nextEOL = targetLineEnding(counts, currentEOL)
  const normalizedValue = normalizeLineEndings(value, nextEOL, counts)
  if (currentEOL === nextEOL && currentValue === normalizedValue) return false

  const viewState = editor.saveViewState()
  model.pushStackElement()
  let changed = false
  let modelValue = currentValue
  if (currentEOL !== nextEOL) {
    model.pushEOL(nextEOL === '\r\n' ? EOL_CRLF : EOL_LF)
    model.pushStackElement()
    modelValue = model.getValue()
    changed = true
  }
  const change = computeMinimalTextChange(modelValue, normalizedValue)
  if (change) {
    const start = model.getPositionAt(change.startOffset)
    const end = model.getPositionAt(change.endOffset)
    model.pushEditOperations(
      [],
      [
        {
          range: {
            startLineNumber: start.lineNumber,
            startColumn: start.column,
            endLineNumber: end.lineNumber,
            endColumn: end.column,
          },
          text: change.text,
          forceMoveMarkers: true,
        },
      ],
      () => null,
    )
    model.pushStackElement()
    changed = true
  }
  if (changed && viewState) editor.restoreViewState(viewState)
  return changed
}

export default function MonacoEditor({
  path,
  value,
  theme,
  readOnly,
  onChange,
  onSave,
}: {
  path: string
  value: string
  theme: 'dark' | 'light'
  readOnly: boolean
  onChange: (value: string) => void
  onSave: () => void
}) {
  const container = useRef<HTMLDivElement>(null)
  const editor = useRef<monaco.editor.IStandaloneCodeEditor | null>(null)
  const callbacks = useRef({ onChange, onSave })
  callbacks.current = { onChange, onSave }
  useEffect(() => {
    if (!container.current) return
    const targetLanguage = languageOf(path)
    if (targetLanguage === 'json') {
      ensureJsonLanguage()
      loadedLanguages.add('json')
    }
    const initialLanguage = loadedLanguages.has(targetLanguage) ? targetLanguage : 'plaintext'
    const instance = monaco.editor.create(container.current, {
      value,
      language: initialLanguage,
      theme: theme === 'dark' ? 'vs-dark' : 'vs',
      readOnly,
      automaticLayout: true,
      fontSize: 13,
      fontFamily: '"SFMono-Regular", Consolas, monospace',
      minimap: { enabled: false },
      scrollBeyondLastLine: false,
      padding: { top: 18 },
      renderLineHighlight: 'gutter',
      tabSize: 2,
      fixedOverflowWidgets: true,
    })
    editor.current = instance
    let cancelled = false
    if (initialLanguage === 'plaintext' && targetLanguage in lazyLanguageLoaders) {
      void ensureLanguageLoaded(targetLanguage).then(() => {
        const model = instance.getModel()
        if (!cancelled && model && loadedLanguages.has(targetLanguage)) {
          monaco.editor.setModelLanguage(model, targetLanguage)
        }
      })
    }
    const subscription = instance.onDidChangeModelContent(() =>
      callbacks.current.onChange(instance.getValue()),
    )
    instance.addCommand(monaco.KeyMod.CtrlCmd | monaco.KeyCode.KeyS, () =>
      callbacks.current.onSave(),
    )
    return () => {
      cancelled = true
      subscription.dispose()
      instance.getModel()?.dispose()
      instance.dispose()
      editor.current = null
    }
  }, [path])
  useEffect(() => {
    if (editor.current) replaceEditorValuePreservingView(editor.current, value)
  }, [value])
  useEffect(() => {
    monaco.editor.setTheme(theme === 'dark' ? 'vs-dark' : 'vs')
    editor.current?.updateOptions({ readOnly })
  }, [theme, readOnly])
  return <div ref={container} className="monaco-container" aria-label="文本编辑器" />
}
