import { defineConfig, type Plugin } from 'vite'
import react from '@vitejs/plugin-react'
import tailwindcss from '@tailwindcss/vite'

const MONACO_STUB_PREFIX = '\0monaco-stub:'
const MONACO_VS_MARKER = '/node_modules/monaco-editor/esm/vs/'

const MONACO_UNUSED_STUBS: Record<string, string> = {
  // Single-file editor only: drop diff & multi-diff widgets pulled in by standaloneEditor.js.
  'editor/browser/widget/diffEditor/diffEditorWidget.js': 'export class DiffEditorWidget {}',
  'editor/browser/widget/multiDiffEditor/multiDiffEditorWidget.js': 'export class MultiDiffEditorWidget {}',
  // No semantic tokens provider is registered in this workbench.
  'editor/common/services/semanticTokensStylingService.js': 'export {}',
  // StandaloneTreeSitterLibraryService.supportsLanguage() always returns false.
  'editor/common/model/tokens/treeSitter/treeSitterSyntaxTokenBackend.js':
    'export class TreeSitterSyntaxTokenBackend {}',
  // Only invoked for diff computations; drops default/legacy diff computers and @vscode/diff.
  'editor/common/diff/linesDiffComputers.js':
    "const disabled = () => { throw new Error('Diff editor is disabled') }\nexport const linesDiffComputers = { getLegacy: disabled, getDefault: disabled, getAdvancedExternal: disabled, getAdvancedWasm: disabled }",
  // Inline completion snooze service is only used by the unused inlineCompletions contrib.
  'editor/browser/services/inlineCompletionsService.js': 'export {}',
  // Smart drop-or-paste widget drags in actionWidget/actionList/listWidget; native clipboard remains active.
  'editor/contrib/dropOrPasteInto/browser/copyPasteController.js':
    'export const CopyPasteController = { get: () => undefined }',
  // Command palette / quick pick UI is not used in this workbench; avoids bundling tree + quickInput.
  'editor/standalone/browser/quickInput/standaloneQuickInputService.js': [
    'const noopDisposable = { dispose() {} }',
    'export class StandaloneQuickInputService {',
    '  pick() { return Promise.resolve(undefined) }',
    '  input() { return Promise.resolve(undefined) }',
    '  createInputBox() {',
    '    return { onDidAccept: () => noopDisposable, onDidChangeValue: () => noopDisposable, onDidHide: () => noopDisposable, show() {}, hide() {}, dispose() {} }',
    '  }',
    '}',
  ].join('\n'),
  // List service is only registered eagerly by standaloneServices.js; avoids bundling tree + list widgets.
  'platform/list/browser/listService.js': [
    "import { createDecorator } from 'monaco-editor/platform/instantiation/common/instantiation.js'",
    "export const IListService = createDecorator('listService')",
    'export class ListService { get lastFocusedList() { return undefined } }',
  ].join('\n'),
}

function pruneMonacoUnused(): Plugin {
  return {
    name: 'prune-monaco-unused',
    enforce: 'pre',
    async resolveId(source, importer) {
      if (!importer || !importer.replace(/\\/g, '/').includes('monaco-editor')) return null
      if (!source.startsWith('.')) return null
      const resolved = await this.resolve(source, importer, { skipSelf: true })
      if (!resolved) return null
      const normalized = resolved.id.replace(/\\/g, '/').split('?', 1)[0]
      const index = normalized.indexOf(MONACO_VS_MARKER)
      if (index === -1) return null
      const relative = normalized.slice(index + MONACO_VS_MARKER.length)
      if (relative in MONACO_UNUSED_STUBS) return MONACO_STUB_PREFIX + relative
      return null
    },
    load(id) {
      if (!id.startsWith(MONACO_STUB_PREFIX)) return null
      return MONACO_UNUSED_STUBS[id.slice(MONACO_STUB_PREFIX.length)] ?? null
    },
  }
}

export default defineConfig({
  plugins: [pruneMonacoUnused(), react(), tailwindcss()],
  worker: {
    plugins: () => [pruneMonacoUnused()],
  },
  build: {
    outDir: 'dist/app',
    emptyOutDir: true,
    sourcemap: false,
    rolldownOptions: {
      output: {
        codeSplitting: {
          groups: [
            { name: 'vendor-react', test: /node_modules[\\/](react|react-dom|scheduler)[\\/]/, priority: 30 },
            { name: 'vendor-xterm', test: /node_modules[\\/]@xterm[\\/]/, priority: 25 },
            { name: 'vendor-query', test: /node_modules[\\/]@tanstack[\\/]/, priority: 23 },
            { name: 'vendor-icons', test: /node_modules[\\/]lucide-react[\\/]/, priority: 22 },
            { name: 'vendor-workbench-ui', test: /node_modules[\\/](@dnd-kit|react-resizable-panels)[\\/]/, priority: 20 },
            { name: 'monaco-base', test: /node_modules[\\/]monaco-editor[\\/]esm[\\/]vs[\\/](base|platform|nls)[\\/]/, priority: 15 },
            { name: 'monaco-editor-core', test: /node_modules[\\/]monaco-editor[\\/]esm[\\/]vs[\\/]editor[\\/]/, priority: 14 },
          ],
        },
      },
    },
  },
  server: {
    host: '127.0.0.1',
    port: 5173,
    strictPort: true,
    proxy: {
      '/api': { target: 'http://127.0.0.1:8622', changeOrigin: true },
      '/ws': { target: 'ws://127.0.0.1:8622', changeOrigin: true, ws: true },
    },
  },
})
