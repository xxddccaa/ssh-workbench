import { afterEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
  vi.stubGlobal('self', { MonacoEnvironment: undefined })
})

vi.mock('monaco-editor/editor/editor.api.js', () => ({
  editor: {
    create: vi.fn(),
    setModelLanguage: vi.fn(),
    setTheme: vi.fn(),
  },
  languages: {
    register: vi.fn(),
    setMonarchTokensProvider: vi.fn(),
  },
  KeyMod: { CtrlCmd: 1 },
  KeyCode: { KeyS: 1 },
}))
vi.mock('monaco-editor/editor/editor.worker.js?worker', () => ({
  default: class MockWorker {},
}))
vi.mock('monaco-editor/editor/browser/coreCommands.js', () => ({}))
vi.mock('monaco-editor/editor/contrib/bracketMatching/browser/bracketMatching.js', () => ({}))
vi.mock('monaco-editor/editor/contrib/clipboard/browser/clipboard.js', () => ({}))
vi.mock('monaco-editor/editor/contrib/comment/browser/comment.js', () => ({}))
vi.mock('monaco-editor/editor/contrib/contextmenu/browser/contextmenu.js', () => ({}))
vi.mock('monaco-editor/editor/contrib/find/browser/findController.js', () => ({}))
vi.mock('monaco-editor/editor/contrib/folding/browser/folding.js', () => ({}))
vi.mock('monaco-editor/editor/contrib/indentation/browser/indentation.js', () => ({}))
vi.mock('monaco-editor/editor/contrib/lineSelection/browser/lineSelection.js', () => ({}))
vi.mock('monaco-editor/editor/contrib/linesOperations/browser/linesOperations.js', () => ({}))
vi.mock('monaco-editor/editor/contrib/multicursor/browser/multicursor.js', () => ({}))
vi.mock('monaco-editor/editor/contrib/wordOperations/browser/wordOperations.js', () => ({}))
vi.mock('monaco-editor/features/codicon/register.js', () => ({}))

import {
  computeMinimalTextChange,
  languageOf,
  lazyLanguageLoaders,
  loadedLanguages,
  replaceEditorValuePreservingView,
} from './monaco-editor'

type RealEditor = Parameters<typeof replaceEditorValuePreservingView>[0]

interface RealTextModel {
  getValue(): string
  getEOL(): string
  onDidChangeContent(listener: () => void): { dispose(): void }
  pushEditOperations(...args: unknown[]): unknown
  pushStackElement(): void
  undo(): void | Promise<void>
  redo(): void | Promise<void>
  dispose(): void
}

interface ServiceCollectionLike {
  set(service: unknown, instance: unknown): void
}

interface RealMonacoModules {
  TextModel: new (...args: unknown[]) => unknown
  InstantiationService: new (collection: ServiceCollectionLike) => {
    createInstance<T>(ctor: unknown, ...args: unknown[]): T
  }
  ServiceCollection: new () => ServiceCollectionLike
  UndoRedoService: new () => unknown
  IUndoRedoService: unknown
  ILanguageService: unknown
  ILanguageConfigurationService: unknown
  ITreeSitterLibraryService: unknown
  URI: { parse(value: string): unknown }
}

let realMonacoModules: Promise<RealMonacoModules> | null = null
let realModelIndex = 0
const createdModels: RealTextModel[] = []

async function importInternal<T>(specifier: string): Promise<T> {
  return (await import(/* @vite-ignore */ specifier)) as T
}

function loadRealMonacoModules(): Promise<RealMonacoModules> {
  if (realMonacoModules) return realMonacoModules
  const loading = (async () => {
    const textModel = await importInternal<{ TextModel: RealMonacoModules['TextModel'] }>(
      'monaco-editor/editor/common/model/textModel.js',
    )
    const instantiation = await importInternal<{
      InstantiationService: RealMonacoModules['InstantiationService']
    }>('monaco-editor/platform/instantiation/common/instantiationService.js')
    const collection = await importInternal<{
      ServiceCollection: RealMonacoModules['ServiceCollection']
    }>('monaco-editor/platform/instantiation/common/serviceCollection.js')
    const undoRedoService = await importInternal<{
      UndoRedoService: RealMonacoModules['UndoRedoService']
    }>('monaco-editor/platform/undoRedo/common/undoRedoService.js')
    const undoRedo = await importInternal<{ IUndoRedoService: unknown }>(
      'monaco-editor/platform/undoRedo/common/undoRedo.js',
    )
    const language = await importInternal<{ ILanguageService: unknown }>(
      'monaco-editor/editor/common/languages/language.js',
    )
    const languageConfiguration = await importInternal<{ ILanguageConfigurationService: unknown }>(
      'monaco-editor/editor/common/languages/languageConfigurationRegistry.js',
    )
    const treeSitter = await importInternal<{ ITreeSitterLibraryService: unknown }>(
      'monaco-editor/editor/common/services/treeSitter/treeSitterLibraryService.js',
    )
    const uri = await importInternal<{ URI: RealMonacoModules['URI'] }>(
      'monaco-editor/base/common/uri.js',
    )
    return {
      TextModel: textModel.TextModel,
      InstantiationService: instantiation.InstantiationService,
      ServiceCollection: collection.ServiceCollection,
      UndoRedoService: undoRedoService.UndoRedoService,
      IUndoRedoService: undoRedo.IUndoRedoService,
      ILanguageService: language.ILanguageService,
      ILanguageConfigurationService: languageConfiguration.ILanguageConfigurationService,
      ITreeSitterLibraryService: treeSitter.ITreeSitterLibraryService,
      URI: uri.URI,
    }
  })()
  realMonacoModules = loading
  return loading
}

async function createRealModel(value: string, defaultEOL: 1 | 2 = 1) {
  const modules = await loadRealMonacoModules()
  const undoRedoService = new modules.UndoRedoService()
  const languageService = {
    onDidChange: () => ({ dispose() {} }),
    requestRichLanguageFeatures: () => undefined,
    createById: (id: string) => ({ languageId: id, onDidChange: () => ({ dispose() {} }) }),
    getLanguageIdByMimeType: () => undefined,
    languageIdCodec: { encodeLanguageId: () => 0, decodeLanguageId: () => 'plaintext' },
  }
  const languageConfigurationService = {
    onDidChange: () => ({ dispose() {} }),
    getLanguageConfiguration: () => ({ brackets: [], surroundingPairs: [], autoClosingPairs: [] }),
    getLanguageConfigurationForLanguageId: () => ({
      brackets: [],
      surroundingPairs: [],
      autoClosingPairs: [],
    }),
  }
  const collection = new modules.ServiceCollection()
  collection.set(modules.IUndoRedoService, undoRedoService)
  collection.set(modules.ILanguageService, languageService)
  collection.set(modules.ILanguageConfigurationService, languageConfigurationService)
  collection.set(modules.ITreeSitterLibraryService, { supportsLanguage: () => false })
  const instantiation = new modules.InstantiationService(collection)
  const model = instantiation.createInstance<RealTextModel>(
    modules.TextModel,
    value,
    'plaintext',
    {
      isForSimpleWidget: false,
      tabSize: 2,
      indentSize: 2,
      insertSpaces: true,
      detectIndentation: false,
      defaultEOL,
      trimAutoWhitespace: false,
      largeFileOptimizations: false,
      bracketPairColorizationOptions: {},
    },
    modules.URI.parse(`inmemory://model/${realModelIndex}`),
  )
  realModelIndex += 1
  createdModels.push(model)
  const restoreViewState = vi.fn()
  const editor = {
    getModel: () => model,
    saveViewState: () => ({ cursorState: [] }),
    restoreViewState,
  }
  return { model, editor: editor as unknown as RealEditor, restoreViewState }
}

function hasUnpairedSurrogate(value: string): boolean {
  for (let index = 0; index < value.length; index += 1) {
    const code = value.charCodeAt(index)
    if (code >= 0xd800 && code <= 0xdbff) {
      const next = value.charCodeAt(index + 1)
      if (!(next >= 0xdc00 && next <= 0xdfff)) return true
      index += 1
    } else if (code >= 0xdc00 && code <= 0xdfff) {
      return true
    }
  }
  return false
}

afterEach(() => {
  while (createdModels.length > 0) createdModels.pop()?.dispose()
})

describe('monaco-editor lazy loading', () => {
  const migrated = ['go', 'shell', 'yaml', 'markdown', 'javascript', 'python']

  it('starts with only plaintext preloaded', () => {
    expect([...loadedLanguages]).toEqual(['plaintext'])
    for (const lang of migrated) {
      expect(loadedLanguages.has(lang)).toBe(false)
    }
  })

  it('moves all six previously eager languages into lazyLanguageLoaders', () => {
    for (const lang of migrated) {
      expect(typeof lazyLanguageLoaders[lang]).toBe('function')
    }
  })

  it('maps extensions and special filenames to expected language ids', () => {
    expect(languageOf('/app/main.go')).toBe('go')
    expect(languageOf('/etc/profile.sh')).toBe('shell')
    expect(languageOf('/repo/Makefile')).toBe('shell')
    expect(languageOf('/repo/compose.yml')).toBe('yaml')
    expect(languageOf('/repo/README.md')).toBe('markdown')
    expect(languageOf('/repo/index.mjs')).toBe('javascript')
    expect(languageOf('/repo/script.py')).toBe('python')
    expect(languageOf('/repo/app.tsx')).toBe('typescript')
    expect(languageOf('/repo/Dockerfile.prod')).toBe('dockerfile')
    expect(languageOf('/repo/.env.local')).toBe('ini')
    expect(languageOf('/repo/config.jsonc')).toBe('json')
    expect(languageOf('/repo/unknown')).toBe('plaintext')
  })
})

describe('monaco-editor external value updates', () => {
  it('computes minimal text changes from the common prefix and suffix', () => {
    expect(computeMinimalTextChange('same', 'same')).toBeNull()
    expect(computeMinimalTextChange('hello world', 'hello brave world')).toEqual({
      startOffset: 6,
      endOffset: 6,
      text: 'brave ',
    })
    expect(computeMinimalTextChange('line1\nline2\nline3', 'line1\nchanged\nline3')).toEqual({
      startOffset: 6,
      endOffset: 11,
      text: 'changed',
    })
    expect(computeMinimalTextChange('abc', '')).toEqual({ startOffset: 0, endOffset: 3, text: '' })
    expect(computeMinimalTextChange('', 'abc')).toEqual({ startOffset: 0, endOffset: 0, text: 'abc' })
  })

  it('keeps surrogate pairs whole in both replacement ranges and text', () => {
    expect(computeMinimalTextChange('A😀Z', 'A😃Z')).toEqual({
      startOffset: 1,
      endOffset: 3,
      text: '😃',
    })
    expect(computeMinimalTextChange('A😀Z', 'A😁😀Z')).toEqual({
      startOffset: 1,
      endOffset: 1,
      text: '😁',
    })
    expect(computeMinimalTextChange('A😀Z', 'A😀😁Z')).toEqual({
      startOffset: 3,
      endOffset: 3,
      text: '😁',
    })
  })

  it('keeps CRLF sequences whole when a text change touches line endings', () => {
    expect(computeMinimalTextChange('a\nb', 'a\r\nb')).toEqual({
      startOffset: 1,
      endOffset: 2,
      text: '\r\n',
    })
    expect(computeMinimalTextChange('a\r\nb', 'a\nb')).toEqual({
      startOffset: 1,
      endOffset: 3,
      text: '\n',
    })
  })

  it('applies external values through pushEditOperations and restores the saved view state', () => {
    const model = {
      getValue: vi.fn(() => 'const a = 1\nconst b = 2'),
      getEOL: vi.fn(() => '\n'),
      getPositionAt: vi.fn((offset: number) => {
        if (offset <= 11) return { lineNumber: 1, column: offset + 1 }
        return { lineNumber: 2, column: offset - 11 }
      }),
      pushStackElement: vi.fn(),
      pushEOL: vi.fn(),
      pushEditOperations: vi.fn(),
    }
    const viewState = { cursorState: [{ position: { lineNumber: 2, column: 5 } }] }
    const editor = {
      getModel: vi.fn(() => model),
      saveViewState: vi.fn(() => viewState),
      restoreViewState: vi.fn(),
      setValue: vi.fn(),
    }

    const changed = replaceEditorValuePreservingView(
      editor as unknown as Parameters<typeof replaceEditorValuePreservingView>[0],
      'const a = 1\nconst b = 42',
    )

    expect(changed).toBe(true)
    expect(editor.setValue).not.toHaveBeenCalled()
    expect(editor.saveViewState).toHaveBeenCalledTimes(1)
    expect(model.getValue).toHaveBeenCalledTimes(1)
    expect(model.getEOL).toHaveBeenCalledTimes(1)
    expect(model.pushStackElement).toHaveBeenCalledTimes(2)
    expect(model.pushEOL).not.toHaveBeenCalled()
    expect(model.pushEditOperations).toHaveBeenCalledWith(
      [],
      [
        {
          range: { startLineNumber: 2, startColumn: 11, endLineNumber: 2, endColumn: 11 },
          text: '4',
          forceMoveMarkers: true,
        },
      ],
      expect.any(Function),
    )
    expect(editor.restoreViewState).toHaveBeenCalledWith(viewState)
  })

  it('returns before EOL parsing when typing feeds back the model value', () => {
    const model = {
      getValue: vi.fn(() => 'unchanged'),
      getEOL: vi.fn(() => '\n'),
      getPositionAt: vi.fn(),
      pushStackElement: vi.fn(),
      pushEOL: vi.fn(),
      pushEditOperations: vi.fn(),
    }
    const editor = {
      getModel: vi.fn(() => model),
      saveViewState: vi.fn(),
      restoreViewState: vi.fn(),
      setValue: vi.fn(),
    }

    const changed = replaceEditorValuePreservingView(
      editor as unknown as Parameters<typeof replaceEditorValuePreservingView>[0],
      'unchanged',
    )

    expect(changed).toBe(false)
    expect(model.getValue).toHaveBeenCalledTimes(1)
    expect(model.getEOL).not.toHaveBeenCalled()
    expect(model.pushStackElement).not.toHaveBeenCalled()
    expect(model.pushEOL).not.toHaveBeenCalled()
    expect(model.pushEditOperations).not.toHaveBeenCalled()
    expect(editor.saveViewState).not.toHaveBeenCalled()
    expect(editor.restoreViewState).not.toHaveBeenCalled()
    expect(editor.setValue).not.toHaveBeenCalled()
  })
})

describe('monaco-editor real model synchronization', () => {
  it('updates non-BMP characters without splitting surrogate pairs or emitting corruption', async () => {
    const { model, editor } = await createRealModel('A😀Z')
    const emitted: string[] = []
    const subscription = model.onDidChangeContent(() => emitted.push(model.getValue()))

    const changed = replaceEditorValuePreservingView(editor, 'A😃Z')
    subscription.dispose()

    expect(changed).toBe(true)
    expect(model.getValue()).toBe('A😃Z')
    expect(hasUnpairedSurrogate(model.getValue())).toBe(false)
    expect(emitted.length).toBeGreaterThan(0)
    expect(emitted.every((value) => !hasUnpairedSurrogate(value))).toBe(true)
    expect(emitted.at(-1)).toBe('A😃Z')
  })

  it('switches a CRLF-major mixed model to LF without leaving CRLF in the model', async () => {
    const { model, editor } = await createRealModel('a\r\nb\nc\r\n')
    expect(model.getEOL()).toBe('\r\n')

    const changed = replaceEditorValuePreservingView(editor, 'a\nb\nc\n')

    expect(changed).toBe(true)
    expect(model.getEOL()).toBe('\n')
    expect(model.getValue()).toBe('a\nb\nc\n')
  })

  it('switches an LF model to CRLF without inserting an extra blank line', async () => {
    const { model, editor } = await createRealModel('a\nb')
    expect(model.getEOL()).toBe('\n')

    const changed = replaceEditorValuePreservingView(editor, 'a\r\nb')

    expect(changed).toBe(true)
    expect(model.getEOL()).toBe('\r\n')
    expect(model.getValue()).toBe('a\r\nb')
  })

  it('isolates external synchronization from local typing in Undo and Redo', async () => {
    const { model, editor } = await createRealModel('start')
    model.pushEditOperations(
      [],
      [
        {
          range: { startLineNumber: 1, startColumn: 6, endLineNumber: 1, endColumn: 6 },
          text: ' + local',
          forceMoveMarkers: true,
        },
      ],
      () => null,
    )
    expect(model.getValue()).toBe('start + local')

    const changed = replaceEditorValuePreservingView(editor, 'start + local + external')

    expect(changed).toBe(true)
    expect(model.getValue()).toBe('start + local + external')
    await model.undo()
    expect(model.getValue()).toBe('start + local')
    await model.undo()
    expect(model.getValue()).toBe('start')
    await model.redo()
    expect(model.getValue()).toBe('start + local')
    await model.redo()
    expect(model.getValue()).toBe('start + local + external')
  })

  it('undoes and redoes a combined EOL and text sync without corrupting positions', async () => {
    const { model, editor } = await createRealModel('a\r\nb')
    model.pushEditOperations(
      [],
      [
        {
          range: { startLineNumber: 2, startColumn: 2, endLineNumber: 2, endColumn: 2 },
          text: ' + local',
          forceMoveMarkers: true,
        },
      ],
      () => null,
    )
    expect(model.getValue()).toBe('a\r\nb + local')

    const changed = replaceEditorValuePreservingView(editor, 'a\nb\nexternal')

    expect(changed).toBe(true)
    expect(model.getEOL()).toBe('\n')
    expect(model.getValue()).toBe('a\nb\nexternal')
    await model.undo()
    expect(model.getEOL()).toBe('\n')
    expect(model.getValue()).toBe('a\nb + local')
    await model.undo()
    expect(model.getEOL()).toBe('\r\n')
    expect(model.getValue()).toBe('a\r\nb + local')
    await model.undo()
    expect(model.getEOL()).toBe('\r\n')
    expect(model.getValue()).toBe('a\r\nb')
    await model.redo()
    expect(model.getEOL()).toBe('\r\n')
    expect(model.getValue()).toBe('a\r\nb + local')
    await model.redo()
    expect(model.getEOL()).toBe('\n')
    expect(model.getValue()).toBe('a\nb + local')
    await model.redo()
    expect(model.getEOL()).toBe('\n')
    expect(model.getValue()).toBe('a\nb\nexternal')
  })
})
