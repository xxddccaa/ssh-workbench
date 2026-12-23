import type { WorkspaceForward } from '../api/types'

export const MAX_SAVED_FORWARDS_PER_HOST = 50
export const MAX_TOTAL_SAVED_FORWARDS = 200

function timestampOf(value: string): number {
  const parsed = Date.parse(value)
  return Number.isNaN(parsed) ? 0 : parsed
}

function compareByTimeDesc(a: WorkspaceForward, b: WorkspaceForward): number {
  return timestampOf(b.lastUsedAt) - timestampOf(a.lastUsedAt)
}

function isValidPort(port: number): boolean {
  return Number.isInteger(port) && port >= 1 && port <= 65535
}

export function isPersistableForwardHost(hostID: string): boolean {
  return (
    !!hostID &&
    hostID.length <= 260 &&
    hostID !== 'local:shell' &&
    !hostID.startsWith('quick:')
  )
}

export function savedForwardsForHost(
  list: readonly WorkspaceForward[],
  hostID: string,
): WorkspaceForward[] {
  if (!isPersistableForwardHost(hostID)) return []
  return list
    .filter((item) => item.hostId === hostID && isValidPort(item.remotePort))
    .sort((a, b) => a.remotePort - b.remotePort)
}

function pruneSavedForwards(list: readonly WorkspaceForward[]): WorkspaceForward[] {
  const deduped = new Map<string, WorkspaceForward>()
  for (const item of list) {
    if (!isPersistableForwardHost(item.hostId) || !isValidPort(item.remotePort)) continue
    const key = `${item.hostId}\0${item.remotePort}`
    const existing = deduped.get(key)
    if (!existing || timestampOf(item.lastUsedAt) > timestampOf(existing.lastUsedAt)) {
      deduped.set(key, item)
    }
  }

  const byHost = new Map<string, WorkspaceForward[]>()
  for (const item of deduped.values()) {
    const bucket = byHost.get(item.hostId) ?? []
    bucket.push(item)
    byHost.set(item.hostId, bucket)
  }

  const kept: WorkspaceForward[] = []
  for (const bucket of byHost.values()) {
    kept.push(...bucket.sort(compareByTimeDesc).slice(0, MAX_SAVED_FORWARDS_PER_HOST))
  }
  return kept.sort(compareByTimeDesc).slice(0, MAX_TOTAL_SAVED_FORWARDS)
}

export function recordSavedForward(
  list: readonly WorkspaceForward[],
  hostID: string,
  remotePort: number,
  now = new Date().toISOString(),
): WorkspaceForward[] {
  if (!isPersistableForwardHost(hostID) || !isValidPort(remotePort)) return [...list]
  const next = list.filter((item) => !(item.hostId === hostID && item.remotePort === remotePort))
  next.unshift({ hostId: hostID, remotePort, lastUsedAt: now })
  return pruneSavedForwards(next)
}

export function removeSavedForward(
  list: readonly WorkspaceForward[],
  hostID: string,
  remotePort: number,
): WorkspaceForward[] {
  return list.filter((item) => !(item.hostId === hostID && item.remotePort === remotePort))
}
