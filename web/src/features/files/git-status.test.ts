import { describe, expect, it } from 'vitest'
import type { FileEntry, GitStatusResponse } from '../../shared/api/types'
import {
  canExpandEntry,
  filterTreeEntriesForSearch,
  matchesFileSearch,
  splitSearchHighlight,
} from './file-tree'
import {
  bubbleDirectoryStatuses,
  filterEntriesByGitChanges,
  findMatchingRepoRoot,
  forgetRepoRoot,
  formatGitBranchLabel,
  getGitStatusMeta,
  gitStatusPriority,
  higherGitStatus,
  planGitStatusCacheUpdate,
  rememberRepoRoot,
  resolveEntryGitDecoration,
  toRepoRelativePath,
} from './git-status'

function makeEntry(overrides: Partial<FileEntry> & Pick<FileEntry, 'name' | 'path'>): FileEntry {
  return {
    size: 128,
    directory: false,
    symlink: false,
    accessible: true,
    mode: '0644',
    modifiedAt: '2026-01-01T00:00:00Z',
    ...overrides,
  }
}

const sampleGitStatus: GitStatusResponse = {
  isRepo: true,
  repoRoot: '/workspace/app',
  branch: 'main',
  detached: false,
  ahead: 2,
  behind: 1,
  changedCount: 6,
  entries: {
    'src/app.tsx': 'modified',
    'src/new.ts': 'added',
    'src/draft.ts': 'untracked',
    'src/old.ts': 'deleted',
    'src/renamed.ts': 'renamed',
    'src/merge/conflict.ts': 'conflict',
    dist: 'ignored',
    'src/debug.log': 'ignored',
  },
  directories: {
    src: 'conflict',
    'src/merge': 'conflict',
  },
}

describe('toRepoRelativePath', () => {
  it('normalizes both absolute and relative paths cleanly', () => {
    expect(toRepoRelativePath('/workspace/app/src/app.tsx', '/workspace/app')).toBe('src/app.tsx')
    expect(toRepoRelativePath('/workspace/app/src/', '/workspace/app/')).toBe('src')
    expect(toRepoRelativePath('/workspace/app', '/workspace/app')).toBe('')
    expect(toRepoRelativePath('./src/app.tsx', '/workspace/app')).toBe('src/app.tsx')
    expect(toRepoRelativePath('src/app.tsx', '/workspace/app')).toBe('src/app.tsx')
  })

  it('rejects paths outside the repository root without prefix collision', () => {
    expect(toRepoRelativePath('/workspace/app-other/src/a.ts', '/workspace/app')).toBeNull()
    expect(toRepoRelativePath('/etc/hosts', '/workspace/app')).toBeNull()
    expect(toRepoRelativePath('../outside.ts', '/workspace/app')).toBeNull()
  })
})

describe('status priority and directory bubbling', () => {
  it('enforces conflict > modified > added/untracked > deleted > renamed > ignored', () => {
    const ordered = [
      'conflict',
      'modified',
      'added',
      'untracked',
      'deleted',
      'renamed',
      'ignored',
    ] as const
    for (let i = 0; i < ordered.length - 1; i++) {
      expect(gitStatusPriority(ordered[i])).toBeGreaterThan(gitStatusPriority(ordered[i + 1]))
      expect(higherGitStatus(ordered[i + 1], ordered[i])).toBe(ordered[i])
    }
  })

  it('bubbles highest-priority active status to ancestor dirs and ignores ignored entries', () => {
    const bubbled = bubbleDirectoryStatuses({
      'a/b/r.ts': 'renamed',
      'a/b/d.ts': 'deleted',
      'a/u.ts': 'untracked',
      'a/m.ts': 'modified',
      'c/ignored.log': 'ignored',
      'x/y/c.ts': 'conflict',
      'x/m.ts': 'modified',
    })
    expect(bubbled['a/b']).toBe('deleted')
    expect(bubbled.a).toBe('modified')
    expect(bubbled.c).toBeUndefined()
    expect(bubbled['x/y']).toBe('conflict')
    expect(bubbled.x).toBe('conflict')
  })
})

describe('resolveEntryGitDecoration and badge/color mapping', () => {
  it('maps badges and color tokens for every status', () => {
    expect(getGitStatusMeta('modified')).toMatchObject({ badge: 'M', colorVar: '--git-modified' })
    expect(getGitStatusMeta('added')).toMatchObject({ badge: 'A', colorVar: '--git-added' })
    expect(getGitStatusMeta('untracked')).toMatchObject({
      badge: 'U',
      colorVar: '--git-untracked',
    })
    expect(getGitStatusMeta('deleted')).toMatchObject({ badge: 'D', colorVar: '--git-deleted' })
    expect(getGitStatusMeta('renamed')).toMatchObject({ badge: 'R', colorVar: '--git-renamed' })
    expect(getGitStatusMeta('conflict')).toMatchObject({ badge: '!', colorVar: '--git-conflict' })
    expect(getGitStatusMeta('ignored')).toMatchObject({ badge: 'I', colorVar: '--git-ignored' })
  })

  it('decorates changed files, bubbled folders, and children inside ignored folders', () => {
    const mod = resolveEntryGitDecoration(
      makeEntry({ name: 'app.tsx', path: '/workspace/app/src/app.tsx' }),
      sampleGitStatus,
    )
    expect(mod).toMatchObject({ status: 'modified', badge: 'M', isDirectoryBubble: false })

    const relMatch = resolveEntryGitDecoration(
      makeEntry({ name: 'renamed.ts', path: 'src/renamed.ts' }),
      sampleGitStatus,
    )
    expect(relMatch).toMatchObject({ status: 'renamed', badge: 'R', isDirectoryBubble: false })

    const dir = resolveEntryGitDecoration(
      makeEntry({ name: 'src', path: '/workspace/app/src', directory: true }),
      sampleGitStatus,
    )
    expect(dir).toMatchObject({ status: 'conflict', badge: '•', isDirectoryBubble: true })

    const ignoredDir = resolveEntryGitDecoration(
      makeEntry({ name: 'dist', path: '/workspace/app/dist', directory: true }),
      sampleGitStatus,
    )
    expect(ignoredDir).toMatchObject({ status: 'ignored', isDirectoryBubble: false })

    const nestedIgnoredFile = resolveEntryGitDecoration(
      makeEntry({ name: 'bundle.js', path: '/workspace/app/dist/bundle.js' }),
      sampleGitStatus,
    )
    expect(nestedIgnoredFile).toMatchObject({ status: 'ignored', isDirectoryBubble: false })

    const clean = resolveEntryGitDecoration(
      makeEntry({ name: 'README.md', path: '/workspace/app/README.md' }),
      sampleGitStatus,
    )
    expect(clean).toBeNull()
  })

  it('trusts precomputed directories without scanning entries on clean directories', () => {
    let enumeratedEntries = 0
    const trackedEntries = new Proxy<Record<string, GitStatusResponse['entries'][string]>>(
      { 'src/app.tsx': 'modified' },
      {
        ownKeys(target) {
          enumeratedEntries++
          return Reflect.ownKeys(target)
        },
      },
    )
    const statusWithPrecomputedDirs: GitStatusResponse = {
      ...sampleGitStatus,
      entries: trackedEntries,
      directories: { src: 'modified' },
    }

    expect(
      resolveEntryGitDecoration(
        makeEntry({ name: 'docs', path: '/workspace/app/docs', directory: true }),
        statusWithPrecomputedDirs,
      ),
    ).toBeNull()
    expect(enumeratedEntries).toBe(0)

    // Still falls back to scanning entries when precomputed directories is absent.
    const statusWithoutDirs = {
      ...sampleGitStatus,
      entries: { 'pkg/sub/file.ts': 'modified' },
      directories: undefined,
    } as unknown as GitStatusResponse
    expect(
      resolveEntryGitDecoration(
        makeEntry({ name: 'pkg', path: '/workspace/app/pkg', directory: true }),
        statusWithoutDirs,
      ),
    ).toMatchObject({ status: 'modified', badge: '•', isDirectoryBubble: true })
  })

  it('ignores Object.prototype keys and handles own prototype-named entries without crashing or polluting prototypes', () => {
    const protoNames = ['constructor', 'toString', 'valueOf', 'hasOwnProperty', '__proto__'] as const
    const cleanStatus: GitStatusResponse = {
      ...sampleGitStatus,
      entries: { 'src/app.tsx': 'modified' },
      directories: { src: 'modified' },
    }

    for (const name of protoNames) {
      expect(
        resolveEntryGitDecoration(
          makeEntry({ name, path: `/workspace/app/${name}` }),
          cleanStatus,
        ),
      ).toBeNull()
      expect(
        resolveEntryGitDecoration(
          makeEntry({ name, path: `/workspace/app/${name}`, directory: true }),
          cleanStatus,
        ),
      ).toBeNull()
      expect(
        resolveEntryGitDecoration(
          makeEntry({ name: 'child.ts', path: `/workspace/app/${name}/child.ts` }),
          cleanStatus,
        ),
      ).toBeNull()
      expect(gitStatusPriority(name as unknown as GitStatusResponse['entries'][string])).toBe(0)
      expect(getGitStatusMeta(name as unknown as GitStatusResponse['entries'][string])).toBeUndefined()
    }

    const entriesWithOwnProtoKeys: Record<string, GitStatusResponse['entries'][string]> = {}
    for (const name of protoNames) {
      Object.defineProperty(entriesWithOwnProtoKeys, `${name}/file.ts`, {
        value: 'modified',
        writable: true,
        enumerable: true,
        configurable: true,
      })
      Object.defineProperty(entriesWithOwnProtoKeys, name, {
        value: 'untracked',
        writable: true,
        enumerable: true,
        configurable: true,
      })
    }

    const bubbled = bubbleDirectoryStatuses(entriesWithOwnProtoKeys)
    expect(Object.getPrototypeOf(bubbled)).toBe(Object.prototype)
    expect(({} as Record<string, unknown>).polluted).toBeUndefined()
    for (const name of protoNames) {
      expect(Object.hasOwn(bubbled, name)).toBe(true)
      expect(bubbled[name]).toBe('modified')
    }

    const protoStatus: GitStatusResponse = {
      ...sampleGitStatus,
      entries: entriesWithOwnProtoKeys,
      directories: bubbled,
    }
    for (const name of protoNames) {
      expect(
        resolveEntryGitDecoration(
          makeEntry({ name, path: `/workspace/app/${name}`, directory: true }),
          protoStatus,
        ),
      ).toMatchObject({ status: 'modified', badge: '•', isDirectoryBubble: true })
    }
  })

  it('preserves leading and trailing spaces in file and directory paths', () => {
    expect(toRepoRelativePath('/workspace/app/trailing .txt', '/workspace/app')).toBe('trailing .txt')
    expect(toRepoRelativePath('/workspace/app/ notes.md ', '/workspace/app')).toBe(' notes.md ')
    expect(toRepoRelativePath('/workspace/app/dir /file ', '/workspace/app')).toBe('dir /file ')
    expect(toRepoRelativePath('dir /file ', '/workspace/app')).toBe('dir /file ')

    const spacedStatus: GitStatusResponse = {
      ...sampleGitStatus,
      entries: {
        'trailing .txt': 'modified',
        ' notes.md ': 'untracked',
        'dir /file ': 'added',
      },
      directories: bubbleDirectoryStatuses({
        'trailing .txt': 'modified',
        ' notes.md ': 'untracked',
        'dir /file ': 'added',
      }),
    }

    expect(
      resolveEntryGitDecoration(
        makeEntry({ name: 'trailing .txt', path: '/workspace/app/trailing .txt' }),
        spacedStatus,
      ),
    ).toMatchObject({ status: 'modified', badge: 'M', isDirectoryBubble: false })
    expect(
      resolveEntryGitDecoration(
        makeEntry({ name: ' notes.md ', path: '/workspace/app/ notes.md ' }),
        spacedStatus,
      ),
    ).toMatchObject({ status: 'untracked', badge: 'U', isDirectoryBubble: false })
    expect(
      resolveEntryGitDecoration(
        makeEntry({ name: 'file ', path: '/workspace/app/dir /file ' }),
        spacedStatus,
      ),
    ).toMatchObject({ status: 'added', badge: 'A', isDirectoryBubble: false })
    expect(
      resolveEntryGitDecoration(
        makeEntry({ name: 'dir ', path: '/workspace/app/dir ', directory: true }),
        spacedStatus,
      ),
    ).toMatchObject({ status: 'added', badge: '•', isDirectoryBubble: true })
  })
})

describe('filterEntriesByGitChanges and branch label', () => {
  it('keeps only changed files and ancestor directories when enabled', () => {
    const entries: FileEntry[] = [
      makeEntry({ name: 'src', path: '/workspace/app/src', directory: true }),
      makeEntry({ name: 'dist', path: '/workspace/app/dist', directory: true }),
      makeEntry({ name: 'docs', path: '/workspace/app/docs', directory: true }),
      makeEntry({ name: 'app.tsx', path: '/workspace/app/src/app.tsx' }),
      makeEntry({ name: 'debug.log', path: '/workspace/app/src/debug.log' }),
      makeEntry({ name: 'README.md', path: '/workspace/app/README.md' }),
    ]

    expect(filterEntriesByGitChanges(entries, sampleGitStatus, false)).toHaveLength(6)
    const filtered = filterEntriesByGitChanges(entries, sampleGitStatus, true)
    expect(filtered.map((item) => item.name)).toEqual(['src', 'app.tsx'])
  })

  it('keeps directly changed directories such as dirty or untracked submodules', () => {
    const submoduleStatus: GitStatusResponse = {
      isRepo: true,
      repoRoot: '/workspace/app',
      branch: 'main',
      detached: false,
      ahead: 0,
      behind: 0,
      changedCount: 2,
      entries: {
        'vendor/submod': 'modified',
        'vendor/nested': 'untracked',
        'vendor/ignored-dir': 'ignored',
      },
      directories: {
        vendor: 'modified',
      },
    }

    const parentEntries: FileEntry[] = [
      makeEntry({ name: 'vendor', path: '/workspace/app/vendor', directory: true }),
      makeEntry({ name: 'clean-dir', path: '/workspace/app/clean-dir', directory: true }),
    ]
    expect(
      filterEntriesByGitChanges(parentEntries, submoduleStatus, true).map((item) => item.name),
    ).toEqual(['vendor'])

    const vendorChildren: FileEntry[] = [
      makeEntry({ name: 'submod', path: '/workspace/app/vendor/submod', directory: true }),
      makeEntry({ name: 'nested', path: '/workspace/app/vendor/nested', directory: true }),
      makeEntry({ name: 'ignored-dir', path: '/workspace/app/vendor/ignored-dir', directory: true }),
      makeEntry({ name: 'clean-sub', path: '/workspace/app/vendor/clean-sub', directory: true }),
    ]
    expect(
      resolveEntryGitDecoration(vendorChildren[0], submoduleStatus),
    ).toMatchObject({ status: 'modified', badge: 'M', isDirectoryBubble: false })
    expect(
      filterEntriesByGitChanges(vendorChildren, submoduleStatus, true).map((item) => item.name),
    ).toEqual(['submod', 'nested'])
  })

  it('formats detached and normal branch labels', () => {
    expect(formatGitBranchLabel({ branch: 'feature/ui', detached: false })).toBe('feature/ui')
    expect(formatGitBranchLabel({ branch: 'HEAD', detached: true })).toBe('HEAD (游离)')
  })
})

describe('repoRoot cache matching and nested repository precedence', () => {
  it('matches repo root and subdirectories while rejecting sibling prefix collisions', () => {
    const roots = ['/workspace/app']
    expect(findMatchingRepoRoot('/workspace/app', roots)).toBe('/workspace/app')
    expect(findMatchingRepoRoot('/workspace/app/src/components', roots)).toBe('/workspace/app')
    expect(findMatchingRepoRoot('/workspace/app/', roots)).toBe('/workspace/app')
    expect(findMatchingRepoRoot('/workspace/app-other', roots)).toBeNull()
    expect(findMatchingRepoRoot('/workspace/app-other/src', roots)).toBeNull()
    expect(findMatchingRepoRoot('/etc/hosts', roots)).toBeNull()
    expect(findMatchingRepoRoot('src/app', roots)).toBeNull()
  })

  it('prefers the longest matching root for nested repositories regardless of order', () => {
    const roots = rememberRepoRoot(
      rememberRepoRoot(['/'], '/workspace/monorepo'),
      '/workspace/monorepo/packages/web',
    )
    expect(roots).toEqual(['/workspace/monorepo/packages/web', '/workspace/monorepo', '/'])
    expect(findMatchingRepoRoot('/workspace/monorepo/packages/web/src', roots)).toBe(
      '/workspace/monorepo/packages/web',
    )
    expect(findMatchingRepoRoot('/workspace/monorepo/packages/api', roots)).toBe(
      '/workspace/monorepo',
    )
    expect(findMatchingRepoRoot('/var/log', roots)).toBe('/')

    // Re-adding an existing normalized root returns the exact same reference.
    expect(rememberRepoRoot(roots, '/workspace/monorepo/')).toBe(roots)
    expect(forgetRepoRoot(roots, '/nonexistent')).toBe(roots)
    expect(forgetRepoRoot(roots, '/workspace/monorepo/packages/web/')).toEqual([
      '/workspace/monorepo',
      '/',
    ])
  })
})

describe('subtree search filtering and highlight splitting', () => {
  it('filters names case-insensitively and ignores whitespace-only queries', () => {
    expect(matchesFileSearch('AppPanel.tsx', '')).toBe(true)
    expect(matchesFileSearch('AppPanel.tsx', '   ')).toBe(true)
    expect(matchesFileSearch('AppPanel.tsx', 'panel')).toBe(true)
    expect(matchesFileSearch('AppPanel.tsx', 'PANEL')).toBe(true)
    expect(matchesFileSearch('AppPanel.tsx', 'editor')).toBe(false)
  })

  it('splits matched fragments while preserving original casing', () => {
    expect(splitSearchHighlight('AppPanel.tsx', '')).toEqual([
      { text: 'AppPanel.tsx', match: false },
    ])
    expect(splitSearchHighlight('AppPanel.tsx', 'xyz')).toEqual([
      { text: 'AppPanel.tsx', match: false },
    ])
    expect(splitSearchHighlight('AppPanel.tsx', 'p')).toEqual([
      { text: 'A', match: false },
      { text: 'p', match: true },
      { text: 'p', match: true },
      { text: 'P', match: true },
      { text: 'anel.tsx', match: false },
    ])
    expect(splitSearchHighlight('file-panel.tsx', 'PANEL')).toEqual([
      { text: 'file-', match: false },
      { text: 'panel', match: true },
      { text: '.tsx', match: false },
    ])
  })

  it('keeps expanded non-symlink subdirectories visible when searching deeper levels', () => {
    const expanded = new Set([
      '/workspace/src',
      '/workspace/src/features',
      '/workspace/src/features/editor',
      '/workspace/src/linked-dir',
    ])
    const entries: FileEntry[] = [
      makeEntry({ name: 'features', path: '/workspace/src/features', directory: true }),
      makeEntry({ name: 'collapsed', path: '/workspace/src/collapsed', directory: true }),
      makeEntry({
        name: 'linked-dir',
        path: '/workspace/src/linked-dir',
        directory: true,
        symlink: true,
      }),
      makeEntry({ name: '.hidden-dir', path: '/workspace/src/.hidden-dir', directory: true }),
      makeEntry({ name: 'editor-panel.tsx', path: '/workspace/src/editor-panel.tsx' }),
      makeEntry({ name: 'other.ts', path: '/workspace/src/other.ts' }),
    ]

    expect(filterTreeEntriesForSearch(entries, true, 'panel', expanded).map((e) => e.name)).toEqual(
      ['features', 'editor-panel.tsx'],
    )
    expect(
      filterTreeEntriesForSearch(entries, false, '', new Set()).map((e) => e.name),
    ).toEqual(['features', 'collapsed', 'linked-dir', 'editor-panel.tsx', 'other.ts'])
    // Hidden expanded dirs stay hidden when hidden=false.
    const hiddenExpanded = new Set(['/workspace/src/.hidden-dir'])
    expect(
      filterTreeEntriesForSearch(entries, false, 'panel', hiddenExpanded).map((e) => e.name),
    ).toEqual(['editor-panel.tsx'])
  })

  it('never treats inaccessible or empty-path directories as expandable', () => {
    const entries: FileEntry[] = [
      makeEntry({
        name: '[非 UTF-8 或不支持的文件名]',
        path: '',
        directory: true,
        accessible: false,
      }),
      makeEntry({ name: 'empty-path-dir', path: '', directory: true }),
      makeEntry({ name: 'normal-dir', path: '/workspace/src/normal', directory: true }),
    ]
    const expanded = new Set(['', '/workspace/src/normal'])

    expect(canExpandEntry(entries[0])).toBe(false)
    expect(canExpandEntry(entries[1])).toBe(false)
    expect(canExpandEntry(entries[2])).toBe(true)
    expect(
      filterTreeEntriesForSearch(entries, true, 'nomatch', expanded).map((e) => e.name),
    ).toEqual(['normal-dir'])
  })
})

describe('planGitStatusCacheUpdate', () => {
  const outerStatus: GitStatusResponse = {
    isRepo: true,
    repoRoot: '/workspace/monorepo',
    branch: 'main',
    detached: false,
    ahead: 0,
    behind: 0,
    changedCount: 1,
    entries: { 'README.md': 'modified' },
    directories: {},
  }
  const nestedStatus: GitStatusResponse = {
    isRepo: true,
    repoRoot: '/workspace/monorepo/packages/subrepo',
    branch: 'feat/sub',
    detached: false,
    ahead: 1,
    behind: 0,
    changedCount: 1,
    entries: { 'index.ts': 'modified' },
    directories: {},
  }

  it('prevents nested repository results from overwriting the outer repoRoot cache entry', () => {
    const withOuter = planGitStatusCacheUpdate(
      nestedStatus,
      '/workspace/monorepo',
      '/workspace/monorepo',
      outerStatus,
    )
    expect(withOuter.nestedRootToWrite).toBe('/workspace/monorepo/packages/subrepo')
    expect(withOuter.valueForActiveKey).toBe(outerStatus)
    expect(withOuter.outerAction).toBe('invalidate')

    const withoutOuter = planGitStatusCacheUpdate(
      nestedStatus,
      '/workspace/monorepo',
      '/workspace/monorepo',
      undefined,
    )
    expect(withoutOuter.nestedRootToWrite).toBe('/workspace/monorepo/packages/subrepo')
    expect(withoutOuter.valueForActiveKey.isRepo).toBe(false)
    expect(withoutOuter.valueForActiveKey.repoRoot).toBe('')
    expect(withoutOuter.outerAction).toBe('remove')
  })

  it('writes normal repo discoveries without touching unrelated outer keys', () => {
    const initial = planGitStatusCacheUpdate(
      outerStatus,
      '/workspace/monorepo/src',
      null,
      undefined,
    )
    expect(initial.nestedRootToWrite).toBe('/workspace/monorepo')
    expect(initial.valueForActiveKey).toBe(outerStatus)
    expect(initial.outerAction).toBe('none')

    const sameRoot = planGitStatusCacheUpdate(
      outerStatus,
      '/workspace/monorepo',
      '/workspace/monorepo',
      outerStatus,
    )
    expect(sameRoot.nestedRootToWrite).toBeNull()
    expect(sameRoot.valueForActiveKey).toBe(outerStatus)
    expect(sameRoot.outerAction).toBe('none')
  })
})
