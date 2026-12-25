import { beforeEach, describe, expect, it, vi } from 'vitest'

const useQueryMock = vi.fn()

vi.mock('@tanstack/react-query', () => ({
  useQuery: (options: unknown) => useQueryMock(options),
}))

import { TUNNEL_POLL_QUERY_OPTIONS, TunnelBadgeButton } from './tunnel-badge-button'

describe('TunnelBadgeButton polling options', () => {
  beforeEach(() => {
    useQueryMock.mockReset()
    useQueryMock.mockReturnValue({ data: [] })
  })

  it('disables background polling for both tunnels and forwards queries', () => {
    expect(TUNNEL_POLL_QUERY_OPTIONS).toEqual({
      refetchInterval: 15000,
      refetchIntervalInBackground: false,
    })

    TunnelBadgeButton({ active: false, onClick: vi.fn() })

    expect(useQueryMock).toHaveBeenCalledTimes(2)
    expect(useQueryMock).toHaveBeenNthCalledWith(
      1,
      expect.objectContaining({
        queryKey: ['tunnels'],
        refetchInterval: 15000,
        refetchIntervalInBackground: false,
      }),
    )
    expect(useQueryMock).toHaveBeenNthCalledWith(
      2,
      expect.objectContaining({
        queryKey: ['forwards'],
        refetchInterval: 15000,
        refetchIntervalInBackground: false,
      }),
    )
  })
})
