import type { FileEntry, GitFileStatus, GitStatusResponse } from '../../shared/api/types'

export interface GitStatusMeta {
  status: GitFileStatus
  badge: string
  label: string
  colorVar: string
}

export interface EntryGitDecoration {
  status: GitFileStatus
  badge: string
  label: string
  colorVar: string
  isDirectoryBubble: boolean
}

export const GIT_STATUS_PRIORITY: Readonly<Record<GitFileStatus, number>> = {
  conflict: 60,
  modified: 50,
  added: 45,
  untracked: 40,
  deleted: 30,
  renamed: 20,
  ignored: 10,
}

export const GIT_STATUS_META: Readonly<Record<GitFileStatus, GitStatusMeta>> = {
  modified: {
    status: 'modified',
    badge: 'M',
    label: '已修改 (M)',
    colorVar: '--git-modified',
  },
  added: {
    status: 'added',
    badge: 'A',
    label: '已暂存新增 (A)',
    colorVar: '--git-added',
  },
  untracked: {
    status: 'untracked',
    badge: 'U',
    label: '未跟踪 (U)',
    colorVar: '--git-untracked',
  },
  deleted: {
    status: 'deleted',
    badge: 'D',
    label: '已删除 (D)',
    colorVar: '--git-deleted',
  },
  renamed: {
    status: 'renamed',
    badge: 'R',
    label: '已重命名 (R)',
    colorVar: '--git-renamed',
  },
  conflict: {
    status: 'conflict',
    badge: '!',
    label: '合并冲突 (C)',
    colorVar: '--git-conflict',
  },
  ignored: {
    status: 'ignored',
    badge: 'I',
    label: '已忽略 (.gitignore)',
    colorVar: '--git-ignored',
  },
}

function isGitFileStatus(value: unknown): value is GitFileStatus {
  return typeof value === 'string' && Object.hasOwn(GIT_STATUS_META, value)
}

function readGitStatus(
  map: Readonly<Record<string, GitFileStatus>> | null | undefined,
  key: string,
): GitFileStatus | undefined {
  if (map == null || !Object.hasOwn(map, key)) return undefined
  const value = map[key]
  return isGitFileStatus(value) ? value : undefined
}

export function gitStatusPriority(status?: GitFileStatus | null): number {
  return status && Object.hasOwn(GIT_STATUS_PRIORITY, status) ? GIT_STATUS_PRIORITY[status] : 0
}

export function higherGitStatus(
  current?: GitFileStatus | null,
  candidate?: GitFileStatus | null,
): GitFileStatus | undefined {
  if (!current) return candidate ?? undefined
  if (!candidate) return current
  return gitStatusPriority(candidate) > gitStatusPriority(current) ? candidate : current
}

export function getGitStatusMeta(status: GitFileStatus): GitStatusMeta | undefined {
  return isGitFileStatus(status) ? GIT_STATUS_META[status] : undefined
}

export function normalizeGitPath(raw: string): string {
  const unified = raw.replace(/\\/g, '/').replace(/\/+/g, '/')
  if (unified === '/') return '/'
  return unified.replace(/\/+$/, '')
}

/**
 * Converts either an absolute path inside repoRoot or an already repo-relative
 * path into a clean POSIX relative path without leading "./" or trailing "/".
 * Returns null if an absolute path lies outside repoRoot.
 */
export function toRepoRelativePath(entryPath: string, repoRoot: string): string | null {
  const normalizedEntry = normalizeGitPath(entryPath)
  const normalizedRoot = normalizeGitPath(repoRoot)
  if (!normalizedEntry) return null

  if (!normalizedEntry.startsWith('/')) {
    const trimmed = normalizedEntry.replace(/^\.\//, '')
    if (!trimmed || trimmed === '.') return ''
    if (trimmed === '..' || trimmed.startsWith('../')) return null
    return trimmed
  }

  if (!normalizedRoot) return null
  if (normalizedEntry === normalizedRoot) return ''
  const prefix = normalizedRoot === '/' ? '/' : `${normalizedRoot}/`
  if (!normalizedEntry.startsWith(prefix)) return null
  return normalizedEntry.slice(prefix.length)
}

/**
 * Computes bubbled parent directory statuses from file entries.
 * Ignored entries do not bubble to parent directories.
 */
export function bubbleDirectoryStatuses(
  entries: Readonly<Record<string, GitFileStatus>>,
): Record<string, GitFileStatus> {
  const directories: Record<string, GitFileStatus> = {}
  for (const [rawPath, status] of Object.entries(entries)) {
    if (!isGitFileStatus(status) || status === 'ignored') continue
    const normalized = normalizeGitPath(rawPath).replace(/^\.\//, '')
    if (!normalized) continue
    let slash = normalized.lastIndexOf('/')
    while (slash > 0) {
      const dir = normalized.slice(0, slash)
      const winner = higherGitStatus(readGitStatus(directories, dir), status)
      if (winner) {
        Object.defineProperty(directories, dir, {
          value: winner,
          writable: true,
          enumerable: true,
          configurable: true,
        })
      }
      slash = dir.lastIndexOf('/')
    }
  }
  return directories
}

function hasIgnoredAncestor(
  relPath: string,
  entries: Readonly<Record<string, GitFileStatus>>,
): boolean {
  let slash = relPath.lastIndexOf('/')
  while (slash > 0) {
    const parent = relPath.slice(0, slash)
    if (readGitStatus(entries, parent) === 'ignored') return true
    slash = parent.lastIndexOf('/')
  }
  return false
}

function directoryBubbleStatus(
  relPath: string,
  gitStatus: GitStatusResponse,
): GitFileStatus | undefined {
  if (gitStatus.directories != null) {
    const direct = readGitStatus(gitStatus.directories, relPath)
    return direct && direct !== 'ignored' ? direct : undefined
  }
  // Fallback scan only when a caller omits precomputed directories.
  const prefix = relPath ? `${relPath}/` : ''
  let best: GitFileStatus | undefined
  for (const [key, status] of Object.entries(gitStatus.entries)) {
    if (!isGitFileStatus(status) || status === 'ignored') continue
    if (prefix ? key.startsWith(prefix) : true) {
      best = higherGitStatus(best, status)
    }
  }
  return best
}

export function resolveEntryGitDecoration(
  entry: Pick<FileEntry, 'path' | 'directory' | 'symlink' | 'accessible'>,
  gitStatus?: GitStatusResponse | null,
): EntryGitDecoration | null {
  if (!gitStatus?.isRepo || !entry.accessible || !entry.path) return null
  const relPath = toRepoRelativePath(entry.path, gitStatus.repoRoot)
  if (relPath === null || relPath === '') return null

  const isDir = entry.directory && !entry.symlink
  const directStatus = readGitStatus(gitStatus.entries, relPath)

  if (isDir) {
    const bubbled = directoryBubbleStatus(relPath, gitStatus)
    const winner = higherGitStatus(directStatus, bubbled)
    if (!winner) {
      if (hasIgnoredAncestor(relPath, gitStatus.entries)) {
        const meta = GIT_STATUS_META.ignored
        return { ...meta, isDirectoryBubble: false }
      }
      return null
    }
    if (bubbled && winner === bubbled) {
      const meta = GIT_STATUS_META[bubbled]
      return {
        status: bubbled,
        badge: '•',
        label: `目录包含变更：${meta.label}`,
        colorVar: meta.colorVar,
        isDirectoryBubble: true,
      }
    }
    const meta = GIT_STATUS_META[winner]
    return { ...meta, isDirectoryBubble: false }
  }

  if (directStatus) {
    const meta = GIT_STATUS_META[directStatus]
    return { ...meta, isDirectoryBubble: false }
  }

  if (hasIgnoredAncestor(relPath, gitStatus.entries)) {
    const meta = GIT_STATUS_META.ignored
    return { ...meta, isDirectoryBubble: false }
  }

  return null
}

/**
 * Filters file tree entries to only Git-changed files and their ancestor
 * directories when `onlyChanged` is active. Ignored entries are excluded.
 */
export function filterEntriesByGitChanges<T extends Pick<FileEntry, 'path' | 'directory' | 'symlink' | 'accessible'>>(
  entries: T[],
  gitStatus: GitStatusResponse | null | undefined,
  onlyChanged: boolean,
): T[] {
  if (!onlyChanged || !gitStatus?.isRepo) return entries
  return entries.filter((entry) => {
    const decoration = resolveEntryGitDecoration(entry, gitStatus)
    return Boolean(decoration && decoration.status !== 'ignored')
  })
}

/**
 * Matches directory against cached repository roots, preferring the longest
 * matching root so nested Git repositories take precedence over outer ones.
 */
export function findMatchingRepoRoot(
  directory: string,
  knownRoots: readonly string[],
): string | null {
  const normalizedDir = normalizeGitPath(directory)
  if (!normalizedDir.startsWith('/')) return null
  let best: string | null = null
  for (const rawRoot of knownRoots) {
    const root = normalizeGitPath(rawRoot)
    if (!root.startsWith('/')) continue
    const matches =
      normalizedDir === root ||
      (root === '/' ? normalizedDir.startsWith('/') : normalizedDir.startsWith(`${root}/`))
    if (matches && (!best || root.length > best.length)) {
      best = root
    }
  }
  return best
}

/**
 * Adds a normalized repository root to the cached list, sorted longest-first
 * for nested-repo precedence. Returns the input array unchanged if already present.
 */
export function rememberRepoRoot(knownRoots: readonly string[], repoRoot: string): readonly string[] {
  const normalizedRoot = normalizeGitPath(repoRoot)
  if (!normalizedRoot.startsWith('/')) return knownRoots
  if (knownRoots.includes(normalizedRoot)) return knownRoots
  const next = new Set<string>()
  for (const item of knownRoots) {
    const normalized = normalizeGitPath(item)
    if (normalized.startsWith('/')) next.add(normalized)
  }
  next.add(normalizedRoot)
  return Array.from(next).sort((first, second) => second.length - first.length || first.localeCompare(second))
}

/**
 * Removes a repository root from the cached list when a directory is no longer
 * inside a Git repository. Returns the input array unchanged if absent.
 */
export function forgetRepoRoot(knownRoots: readonly string[], repoRoot: string): readonly string[] {
  const normalizedRoot = normalizeGitPath(repoRoot)
  if (!knownRoots.includes(normalizedRoot)) return knownRoots
  return knownRoots.filter((item) => normalizeGitPath(item) !== normalizedRoot)
}

export interface GitStatusCacheUpdate {
  nestedRootToWrite: string | null
  valueForActiveKey: GitStatusResponse
  outerAction: 'none' | 'invalidate' | 'remove'
}

const EMPTY_NON_REPO_STATUS: GitStatusResponse = {
  isRepo: false,
  repoRoot: '',
  branch: '',
  detached: false,
  ahead: 0,
  behind: 0,
  changedCount: 0,
  entries: {},
  directories: {},
}

/**
 * Decides how to store a fetched git-status response without allowing a nested
 * repository probe to overwrite and pollute an outer repoRoot cache entry.
 */
export function planGitStatusCacheUpdate(
  result: GitStatusResponse,
  activeCacheKey: string,
  matchedRepoRoot: string | null,
  previousOuterData?: GitStatusResponse,
): GitStatusCacheUpdate {
  if (!result.isRepo || !result.repoRoot) {
    return {
      nestedRootToWrite: null,
      valueForActiveKey: result,
      outerAction: 'none',
    }
  }
  const normalizedRoot = normalizeGitPath(result.repoRoot)
  const nestedInsideOuter = Boolean(matchedRepoRoot && normalizedRoot !== matchedRepoRoot)
  if (nestedInsideOuter) {
    const hasValidOuterData = Boolean(
      previousOuterData?.isRepo &&
        normalizeGitPath(previousOuterData.repoRoot) === matchedRepoRoot,
    )
    return {
      nestedRootToWrite: normalizedRoot,
      valueForActiveKey: hasValidOuterData ? previousOuterData! : EMPTY_NON_REPO_STATUS,
      outerAction: hasValidOuterData ? 'invalidate' : 'remove',
    }
  }
  return {
    nestedRootToWrite: normalizedRoot && normalizedRoot !== activeCacheKey ? normalizedRoot : null,
    valueForActiveKey: result,
    outerAction: 'none',
  }
}

export function formatGitBranchLabel(gitStatus: Pick<GitStatusResponse, 'branch' | 'detached'>): string {
  if (gitStatus.detached) return 'HEAD (游离)'
  return gitStatus.branch || 'HEAD'
}
