import type { WorkspaceProject } from '../api/types'

export const MAX_RECENT_PER_HOST = 10
export const MAX_TOTAL_PROJECTS = 200

function stripControlChars(raw: string): string {
  let out = ''
  for (let i = 0; i < raw.length; i++) {
    const code = raw.charCodeAt(i)
    if (code >= 0x20 && code !== 0x7f) out += raw[i]
  }
  return out
}

function timestampOf(value: string): number {
  const parsed = Date.parse(value)
  return Number.isNaN(parsed) ? 0 : parsed
}

function compareByTimeDesc(a: WorkspaceProject, b: WorkspaceProject): number {
  return timestampOf(b.lastUsedAt) - timestampOf(a.lastUsedAt)
}

export function normalizeProjectPath(raw: string): string {
  const cleaned = stripControlChars(raw).trim()
  if (!cleaned || !cleaned.startsWith('/')) return ''
  if (cleaned === '/') return '/'
  return cleaned.replace(/\/+$/, '') || '/'
}

export function projectDisplayName(project: Pick<WorkspaceProject, 'path' | 'name'>): string {
  if (project.name?.trim()) return project.name.trim()
  const normalized = normalizeProjectPath(project.path)
  if (!normalized || normalized === '/') return '/'
  const parts = normalized.split('/').filter(Boolean)
  return parts.at(-1) ?? normalized
}

export function projectsForHost(
  projects: readonly WorkspaceProject[],
  hostID: string,
): { pinned: WorkspaceProject[]; recent: WorkspaceProject[] } {
  const mine = projects.filter((item) => item.hostId === hostID)
  return {
    pinned: mine.filter((item) => item.pinned).sort(compareByTimeDesc),
    recent: mine.filter((item) => !item.pinned).sort(compareByTimeDesc),
  }
}

export function latestProjectPath(
  projects: readonly WorkspaceProject[],
  hostID: string,
): string | undefined {
  const { pinned, recent } = projectsForHost(projects, hostID)
  return [...pinned, ...recent].sort(compareByTimeDesc)[0]?.path
}

export function isProjectPinned(
  projects: readonly WorkspaceProject[],
  hostID: string,
  rawPath: string,
): boolean {
  const target = normalizeProjectPath(rawPath)
  if (!target) return false
  return projects.some((item) => item.hostId === hostID && item.path === target && item.pinned)
}

function pruneProjects(list: WorkspaceProject[]): WorkspaceProject[] {
  const deduped = new Map<string, WorkspaceProject>()
  for (const item of list) {
    const path = normalizeProjectPath(item.path)
    if (!item.hostId || !path) continue
    const key = `${item.hostId}\0${path}`
    const existing = deduped.get(key)
    if (!existing) {
      deduped.set(key, { ...item, path })
      continue
    }
    const mergedPinned = existing.pinned || item.pinned
    const newer = timestampOf(item.lastUsedAt) > timestampOf(existing.lastUsedAt) ? item : existing
    deduped.set(key, { ...newer, path, pinned: mergedPinned })
  }
  const unique = [...deduped.values()]
  const pinned = unique.filter((item) => item.pinned).sort(compareByTimeDesc)
  const unpinnedByHost = new Map<string, WorkspaceProject[]>()
  for (const item of unique) {
    if (item.pinned) continue
    const bucket = unpinnedByHost.get(item.hostId) ?? []
    bucket.push(item)
    unpinnedByHost.set(item.hostId, bucket)
  }
  const keptRecent: WorkspaceProject[] = []
  for (const bucket of unpinnedByHost.values()) {
    keptRecent.push(...bucket.sort(compareByTimeDesc).slice(0, MAX_RECENT_PER_HOST))
  }
  keptRecent.sort(compareByTimeDesc)
  const recentQuota = Math.max(0, MAX_TOTAL_PROJECTS - pinned.length)
  return [...pinned.slice(0, MAX_TOTAL_PROJECTS), ...keptRecent.slice(0, recentQuota)]
}

export function recordProjectVisit(
  projects: readonly WorkspaceProject[],
  hostID: string,
  rawPath: string,
  now = new Date().toISOString(),
): WorkspaceProject[] {
  const path = normalizeProjectPath(rawPath)
  if (!hostID || !path) return [...projects]
  const existing = projects.find((item) => item.hostId === hostID && item.path === path)
  const updated: WorkspaceProject = existing
    ? { ...existing, lastUsedAt: now }
    : { hostId: hostID, path, pinned: false, lastUsedAt: now }
  const next = projects.filter((item) => !(item.hostId === hostID && item.path === path))
  next.unshift(updated)
  return pruneProjects(next)
}

export function toggleProjectPin(
  projects: readonly WorkspaceProject[],
  hostID: string,
  rawPath: string,
  now = new Date().toISOString(),
): { projects: WorkspaceProject[]; pinned: boolean; limitReached?: boolean } {
  const path = normalizeProjectPath(rawPath)
  if (!hostID || !path) return { projects: [...projects], pinned: false }
  const existing = projects.find((item) => item.hostId === hostID && item.path === path)
  const nextPinned = !(existing?.pinned ?? false)
  if (nextPinned && !existing?.pinned) {
    const pinnedCount = projects.filter((item) => item.pinned).length
    if (pinnedCount >= MAX_TOTAL_PROJECTS) {
      return { projects: [...projects], pinned: false, limitReached: true }
    }
  }
  const updated: WorkspaceProject = existing
    ? { ...existing, pinned: nextPinned, lastUsedAt: now }
    : { hostId: hostID, path, pinned: nextPinned, lastUsedAt: now }
  const next = projects.filter((item) => !(item.hostId === hostID && item.path === path))
  next.unshift(updated)
  return { projects: pruneProjects(next), pinned: nextPinned }
}

export function removeProject(
  projects: readonly WorkspaceProject[],
  hostID: string,
  rawPath: string,
): WorkspaceProject[] {
  const path = normalizeProjectPath(rawPath)
  return projects.filter((item) => !(item.hostId === hostID && item.path === path))
}

/** Formats a safe POSIX `cd` command for the explicit "终端 cd" button. */
export function shellCdCommand(rawPath: string): string {
  const path = normalizeProjectPath(rawPath)
  if (!path) return ''
  return `cd -- '${path.replace(/'/g, "'\\''")}'\r`
}
