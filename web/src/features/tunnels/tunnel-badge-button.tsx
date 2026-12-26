import { useQuery } from '@tanstack/react-query'
import { Network } from 'lucide-react'
import { api } from '../../shared/api/client'

export const TUNNEL_POLL_QUERY_OPTIONS = {
  refetchInterval: 15000,
  refetchIntervalInBackground: false,
} as const

/**
 * Isolated tunnel/forward status button so 15s background polling does not
 * re-render the entire Workbench tree.
 */
export function TunnelBadgeButton({
  active,
  onClick,
}: {
  active: boolean
  onClick: () => void
}) {
  const tunnelsQuery = useQuery({
    queryKey: ['tunnels'],
    queryFn: api.tunnels,
    ...TUNNEL_POLL_QUERY_OPTIONS,
  })
  const forwardsQuery = useQuery({
    queryKey: ['forwards'],
    queryFn: api.forwards,
    ...TUNNEL_POLL_QUERY_OPTIONS,
  })
  const runningTunnels =
    (tunnelsQuery.data ?? []).filter((tunnel) => tunnel.status.state === 'running').length +
    (forwardsQuery.data?.length ?? 0)
  return (
    <button
      className={`icon-button tool-badge-btn ${active ? 'active' : ''}`}
      title="端口转发隧道"
      aria-label="显示端口转发隧道"
      onClick={onClick}
    >
      <Network size={15} />
      {runningTunnels > 0 && <i>{runningTunnels}</i>}
    </button>
  )
}
