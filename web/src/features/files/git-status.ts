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

export function gitStatusPriority(status?: GitFileStatus | null): number {
  return status ? GIT_STATUS_PRIORITY[status] : 0
}

export function higherGitStatus(
  current?: GitFileStatus | null,
  candidate?: GitFileStatus | null,
): GitFileStatus | undefined {
  if (!current) return candidate ?? undefined
  if (!candidate) return current
  return gitStatusPriority(candidate) > gitStatusPriority(current) ? candidate : current
}

export function getGitStatusMeta(status: GitFileStatus): GitStatusMeta {
  return GIT_STATUS_META[status]
}

export function normalizeGitPath(raw: string): string {
  const unified = raw.trim().replace(/\\/g, '/').replace(/\/+/g, '/')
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
    if (status === 'ignored') continue
    const normalized = normalizeGitPath(rawPath).replace(/^\.\//, '')
    if (!normalized) continue
    let slash = normalized.lastIndexOf('/')
    while (slash > 0) {
      const dir = normalized.slice(0, slash)
      const winner = higherGitStatus(directories[dir], status)
      if (winner) directories[dir] = winner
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
    if (entries[parent] === 'ignored') return true
    slash = parent.lastIndexOf('/')
  }
  return false
}

function directoryBubbleStatus(
  relPath: string,
  gitStatus: GitStatusResponse,
): GitFileStatus | undefined {
  const direct = gitStatus.directories?.[relPath]
  if (direct && direct !== 'ignored') return direct
  // Fallback scan when a caller supplies entries without precomputed directories.
  const prefix = relPath ? `${relPath}/` : ''
  let best: GitFileStatus | undefined
  for (const [key, status] of Object.entries(gitStatus.entries)) {
    if (status === 'ignored') continue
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
  const directStatus = gitStatus.entries[relPath]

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
    if (!decoration || decoration.status === 'ignored') return false
    if (entry.directory && !entry.symlink) return decoration.isDirectoryBubble
    return true
  })
}

export function formatGitBranchLabel(gitStatus: Pick<GitStatusResponse, 'branch' | 'detached'>): string {
  if (gitStatus.detached) return 'HEAD (游离)'
  return gitStatus.branch || 'HEAD'
}
