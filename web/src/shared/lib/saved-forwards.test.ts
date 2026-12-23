import { describe, expect, it } from 'vitest'
import {
  MAX_SAVED_FORWARDS_PER_HOST,
  MAX_TOTAL_SAVED_FORWARDS,
  recordSavedForward,
  removeSavedForward,
  savedForwardsForHost,
} from './saved-forwards'

describe('saved session forward helpers', () => {
  it('records, deduplicates, sorts by port, and removes forwards per host', () => {
    let list = recordSavedForward([], 'h1', 8125, '2026-12-23T01:00:00Z')
    list = recordSavedForward(list, 'h1', 3000, '2026-12-23T01:01:00Z')
    list = recordSavedForward(list, 'h1', 8125, '2026-12-23T01:02:00.500Z')
    list = recordSavedForward(list, 'h2', 9000, '2026-12-23T01:03:00Z')

    const h1 = savedForwardsForHost(list, 'h1')
    expect(h1.map((item) => item.remotePort)).toEqual([3000, 8125])
    expect(h1[1].lastUsedAt).toBe('2026-12-23T01:02:00.500Z')

    list = removeSavedForward(list, 'h1', 8125)
    expect(savedForwardsForHost(list, 'h1').map((item) => item.remotePort)).toEqual([3000])
    expect(savedForwardsForHost(list, 'h2').map((item) => item.remotePort)).toEqual([9000])
  })

  it('ignores local, quick-connect, empty hosts, and invalid ports', () => {
    let list = recordSavedForward([], 'local:shell', 3000)
    list = recordSavedForward(list, 'quick:127.0.0.1:22', 3000)
    list = recordSavedForward(list, '', 3000)
    list = recordSavedForward(list, 'h1', 0)
    list = recordSavedForward(list, 'h1', 65536)
    list = recordSavedForward(list, 'h1', 80.5)
    expect(list).toEqual([])
    expect(savedForwardsForHost([{ hostId: 'local:shell', remotePort: 3000, lastUsedAt: '2026-12-23T01:00:00Z' }], 'local:shell')).toEqual([])
  })

  it('prunes oldest entries using numeric timestamp ordering across per-host and total caps', () => {
    let list = recordSavedForward([], 'h1', 1000, '2026-12-23T01:00:00Z')
    list = recordSavedForward(list, 'h1', 1001, '2026-12-23T01:00:00.500Z')
    for (let i = 0; i < MAX_SAVED_FORWARDS_PER_HOST - 1; i++) {
      list = recordSavedForward(
        list,
        'h1',
        2000 + i,
        `2026-12-23T02:${String(i).padStart(2, '0')}:00.000Z`,
      )
    }
    const h1Ports = savedForwardsForHost(list, 'h1').map((item) => item.remotePort)
    expect(h1Ports).toHaveLength(MAX_SAVED_FORWARDS_PER_HOST)
    expect(h1Ports).not.toContain(1000)
    expect(h1Ports).toContain(1001)

    let many = list
    for (let h = 0; h < 6; h++) {
      for (let p = 0; p < 40; p++) {
        many = recordSavedForward(
          many,
          `host-${h}`,
          3000 + p,
          `2026-12-23T03:${String(h).padStart(2, '0')}:${String(p).padStart(2, '0')}.000Z`,
        )
      }
    }
    expect(many).toHaveLength(MAX_TOTAL_SAVED_FORWARDS)
  })
})
