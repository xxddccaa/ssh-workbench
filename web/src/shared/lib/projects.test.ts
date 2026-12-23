import { describe, expect, it } from 'vitest'
import {
  isProjectPinned,
  latestProjectPath,
  MAX_RECENT_PER_HOST,
  projectDisplayName,
  projectsForHost,
  recordProjectVisit,
  removeProject,
  shellCdCommand,
  toggleProjectPin,
} from './projects'

describe('workspace project helpers', () => {
  it('records, deduplicates, pins, and trims recents without evicting pinned projects', () => {
    let list = recordProjectVisit([], 'h1', '/mnt/cpfs/proj/', '2026-12-23T01:00:00.000Z')
    expect(list).toHaveLength(1)
    expect(list[0].path).toBe('/mnt/cpfs/proj')

    const toggled = toggleProjectPin(list, 'h1', '/mnt/cpfs/proj', '2026-12-23T01:01:00.000Z')
    list = toggled.projects
    expect(toggled.pinned).toBe(true)
    expect(isProjectPinned(list, 'h1', '/mnt/cpfs/proj')).toBe(true)

    for (let i = 0; i < MAX_RECENT_PER_HOST + 4; i++) {
      list = recordProjectVisit(
        list,
        'h1',
        `/tmp/recent-${i}`,
        `2026-12-23T02:${String(i).padStart(2, '0')}:00.000Z`,
      )
    }
    const grouped = projectsForHost(list, 'h1')
    expect(grouped.pinned).toHaveLength(1)
    expect(grouped.pinned[0].path).toBe('/mnt/cpfs/proj')
    expect(grouped.recent).toHaveLength(MAX_RECENT_PER_HOST)
    expect(latestProjectPath(list, 'h1')).toBe(`/tmp/recent-${MAX_RECENT_PER_HOST + 3}`)

    list = removeProject(list, 'h1', '/mnt/cpfs/proj')
    expect(isProjectPinned(list, 'h1', '/mnt/cpfs/proj')).toBe(false)
  })

  it('derives short display names and safe POSIX cd commands', () => {
    expect(projectDisplayName({ path: '/mnt/cpfs/claim_step' })).toBe('claim_step')
    expect(projectDisplayName({ path: '/' })).toBe('/')
    expect(projectDisplayName({ path: '/a/b', name: '我的项目' })).toBe('我的项目')
    expect(shellCdCommand("/tmp/a'b/dir\x1b[31m")).toBe("cd -- '/tmp/a'\\''b/dir[31m'\r")
  })

  it('orders Go RFC3339 timestamps numerically against JS ISO milliseconds and enforces pin cap', () => {
    const list = [
      { hostId: 'h1', path: '/old-whole-sec', pinned: false, lastUsedAt: '2026-12-23T01:00:00Z' },
      { hostId: 'h1', path: '/newer-ms', pinned: false, lastUsedAt: '2026-12-23T01:00:00.500Z' },
    ]
    expect(latestProjectPath(list, 'h1')).toBe('/newer-ms')

    const fullPinned = Array.from({ length: 200 }, (_, i) => ({
      hostId: 'h1',
      path: `/pin-${i}`,
      pinned: true,
      lastUsedAt: '2026-12-23T01:00:00Z',
    }))
    const blocked = toggleProjectPin(fullPinned, 'h1', '/pin-overflow')
    expect(blocked.limitReached).toBe(true)
    expect(blocked.pinned).toBe(false)
    expect(blocked.projects).toHaveLength(200)
  })
})
