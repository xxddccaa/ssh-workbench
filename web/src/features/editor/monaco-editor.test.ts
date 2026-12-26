import { describe, expect, it, vi } from 'vitest'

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

  it('applies external values through pushEditOperations and restores the saved view state', () => {
    const model = {
      getValue: vi.fn(() => 'const a = 1\nconst b = 2'),
      getPositionAt: vi.fn((offset: number) => {
        if (offset <= 11) return { lineNumber: 1, column: offset + 1 }
        return { lineNumber: 2, column: offset - 11 }
      }),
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

  it('skips edit operations and view restoration when the model already matches', () => {
    const model = {
      getValue: vi.fn(() => 'unchanged'),
      getPositionAt: vi.fn(),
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
    expect(model.pushEditOperations).not.toHaveBeenCalled()
    expect(editor.saveViewState).not.toHaveBeenCalled()
    expect(editor.restoreViewState).not.toHaveBeenCalled()
    expect(editor.setValue).not.toHaveBeenCalled()
  })
})
