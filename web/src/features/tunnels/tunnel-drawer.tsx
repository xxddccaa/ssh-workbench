import { useRef, useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Activity,
  CircleAlert,
  CircleStop,
  ClipboardCopy,
  ExternalLink,
  LoaderCircle,
  MapPin,
  Pencil,
  Play,
  Plus,
  RefreshCw,
  Square,
  Trash2,
  Waypoints,
  X,
} from 'lucide-react'
import { api, messageOf } from '../../shared/api/client'
import type {
  AuthState,
  HostProfile,
  LaunchResult,
  ListeningPort,
  Tunnel,
} from '../../shared/api/types'
import { formatBytes } from '../../shared/lib/format'
import { useNotice } from '../../shared/ui/notices'
import { ConnectionDialog } from '../connect/connection-dialog'
import { TunnelDialog } from './tunnel-dialog'
import { endpoint, listenLocationNote } from './tunnel-form'
import './tunnels.css'

const stateLabel = { running: '运行中', stopped: '已停止', failed: '失败' } as const

interface Launch {
  tunnel: Tunnel
  host: HostProfile
  jumpChain: HostProfile[]
}

function resolveHosts(tunnel: Tunnel, hosts: readonly HostProfile[]) {
  const host = hosts.find((item) => item.id === tunnel.hostId)
  const jumpChain: HostProfile[] = []
  let problem: string | undefined
  if (!host) {
    problem = '找不到此隧道使用的 SSH 主机，请编辑隧道重新选择。'
  } else if (host.jumpHostId) {
    const seen = new Set<string>([host.id])
    let currentID: string | undefined = host.jumpHostId
    while (currentID && jumpChain.length < 4) {
      if (seen.has(currentID)) {
        problem = `主机 ${host.name} 的跳板链路存在循环，请先修正主机设置。`
        break
      }
      seen.add(currentID)
      const hop = hosts.find((item) => item.id === currentID)
      if (!hop) {
        problem = `找不到 ${host.name} 配置的跳板机，请先修正主机设置。`
        break
      }
      jumpChain.unshift(hop)
      currentID = hop.jumpHostId
    }
  }
  return { host, jumpChain, problem }
}

export function TunnelDrawer({
  auth,
  hosts,
  activeTerminalID,
  activeHostName,
  onClose,
}: {
  auth: AuthState
  hosts: HostProfile[]
  activeTerminalID?: string
  activeHostName?: string
  onClose: () => void
}) {
  const tunnels = useQuery({ queryKey: ['tunnels'], queryFn: api.tunnels, refetchInterval: 3000 })
  const sessionPorts = useQuery({
    queryKey: ['sessionPorts', activeTerminalID],
    queryFn: ({ signal }) => api.sessionPorts(activeTerminalID!, signal),
    enabled: !!activeTerminalID,
    refetchInterval: 8000,
    retry: false,
  })
  const queries = useQueryClient()
  const notice = useNotice()
  const [editing, setEditing] = useState<Tunnel | 'new' | null>(null)
  const [launch, setLaunch] = useState<Launch | null>(null)
  const [pending, setPending] = useState<ReadonlySet<string>>(new Set())
  const [forwardingPort, setForwardingPort] = useState<number | null>(null)
  const [showSystemPorts, setShowSystemPorts] = useState(false)
  const inflight = useRef(new Set<string>())
  const list = tunnels.data ?? []
  const side = auth.remote ? '服务器' : '本地'
  const discoveredPorts = (sessionPorts.data?.ports ?? []).filter(
    (item) => showSystemPorts || item.port !== 22 || !!item.forwardId,
  )
  const activeForwards = sessionPorts.data?.forwards ?? []

  async function forwardPort(port: ListeningPort) {
    if (!activeTerminalID || forwardingPort !== null) return
    setForwardingPort(port.port)
    try {
      const created = await api.createSessionForward(activeTerminalID, port.port)
      await queries.invalidateQueries({ queryKey: ['sessionPorts', activeTerminalID] })
      notice(
        `已转发远端端口 ${port.port} → ${created.listenHost}:${created.listenPort}${
          created.listenPort !== port.port ? '（原端口已占用，已自动顺延）' : ''
        }`,
      )
    } catch (problem) {
      notice(messageOf(problem))
    } finally {
      setForwardingPort(null)
    }
  }

  async function stopForward(forwardID: string, remotePort: number) {
    if (!activeTerminalID || forwardingPort !== null) return
    setForwardingPort(remotePort)
    try {
      await api.stopSessionForward(activeTerminalID, forwardID)
      await queries.invalidateQueries({ queryKey: ['sessionPorts', activeTerminalID] })
    } catch (problem) {
      notice(messageOf(problem))
    } finally {
      setForwardingPort(null)
    }
  }

  async function copyURL(url: string) {
    try {
      await navigator.clipboard.writeText(url)
      notice(`已复制 ${url}`)
    } catch {
      notice(`地址：${url}`)
    }
  }

  // The ref blocks a second request from a fast double click before React re-renders.
  async function act(tunnel: Tunnel, action: () => Promise<void>) {
    if (inflight.current.has(tunnel.id)) return
    inflight.current.add(tunnel.id)
    setPending(new Set(inflight.current))
    try {
      await action()
    } catch (problem) {
      notice(`${tunnel.name}：${messageOf(problem)}`)
    } finally {
      inflight.current.delete(tunnel.id)
      setPending(new Set(inflight.current))
      void queries.invalidateQueries({ queryKey: ['tunnels'] })
    }
  }

  function stop(tunnel: Tunnel) {
    const active = tunnel.status.activeConnections
    if (
      active > 0 &&
      !window.confirm(`隧道「${tunnel.name}」还有 ${active} 个活动连接，停止会立即断开它们。继续？`)
    )
      return
    void act(tunnel, () => api.stopTunnel(tunnel.id))
  }

  function remove(tunnel: Tunnel) {
    if (
      !window.confirm(
        `删除隧道「${tunnel.name}」（${endpoint(tunnel.listenHost, tunnel.listenPort)} → ${endpoint(tunnel.targetHost, tunnel.targetPort)}）？此操作不可撤销。`,
      )
    )
      return
    void act(tunnel, () => api.deleteTunnel(tunnel.id))
  }

  function started(target: Launch, result: LaunchResult) {
    setLaunch(null)
    void queries.invalidateQueries({ queryKey: ['tunnels'] })
    const listen =
      result.tunnel?.status.listen ?? endpoint(target.tunnel.listenHost, target.tunnel.listenPort)
    notice(`隧道「${target.tunnel.name}」已启动，监听 ${listen}。`)
  }

  return (
    <section className="transfer-drawer tunnel-drawer" aria-label="端口转发隧道">
      <header className="panel-heading">
        <div>
          <Waypoints size={16} />
          <h2>端口转发隧道</h2>
          <span className="subtle-badge">{list.length}</span>
        </div>
        <div>
          <button
            className="text-button tunnel-new"
            disabled={hosts.length === 0}
            title={hosts.length === 0 ? '请先添加 SSH 主机' : undefined}
            onClick={() => setEditing('new')}
          >
            <Plus size={14} />
            新建隧道
          </button>
          <button className="icon-button" aria-label="收起端口转发隧道" onClick={onClose}>
            <X size={16} />
          </button>
        </div>
      </header>
      <p className="tunnel-location">
        <MapPin size={13} />
        {listenLocationNote(auth.remote)}
      </p>
      <div className="transfer-list">
        {activeTerminalID && (
          <div className="discovered-section" aria-label="自动发现的远端端口">
            <div className="discovered-heading">
              <div className="discovered-heading-left">
                <strong>当前会话端口 · {activeHostName ?? 'SSH'}</strong>
                <span className="subtle-badge">{discoveredPorts.length}</span>
                {activeForwards.length > 0 && (
                  <span className="config-badge">{activeForwards.length} 已转发</span>
                )}
              </div>
              <div className="discovered-heading-right">
                <label className="checkbox-label">
                  <input
                    type="checkbox"
                    checked={showSystemPorts}
                    onChange={(event) => setShowSystemPorts(event.target.checked)}
                  />
                  显示 22
                </label>
                <button
                  type="button"
                  className="icon-button"
                  title="重新探测远端监听端口"
                  aria-label="重新探测远端监听端口"
                  onClick={() => void sessionPorts.refetch()}
                >
                  <RefreshCw size={13} className={sessionPorts.isFetching ? 'spin' : ''} />
                </button>
              </div>
            </div>
            {sessionPorts.isPending ? (
              <div className="discovered-empty">正在探测远端监听端口…</div>
            ) : sessionPorts.isError ? (
              <div className="discovered-empty">{messageOf(sessionPorts.error)}</div>
            ) : !sessionPorts.data?.supported ? (
              <div className="discovered-empty">
                {sessionPorts.data?.reason ?? '暂不支持自动探测远端监听端口。'}
              </div>
            ) : discoveredPorts.length === 0 ? (
              <div className="discovered-empty">
                未发现其他监听端口。启动服务（如 dev server）后点刷新即可一键映射到本地。
              </div>
            ) : (
              <div className="discovered-list">
                {discoveredPorts.map((item) => {
                  const localURL = item.localPort ? `http://127.0.0.1:${item.localPort}` : ''
                  const busyPort = forwardingPort === item.port
                  return (
                    <div className="discovered-row" key={item.port}>
                      <div className="discovered-main">
                        <span className="discovered-port">:{item.port}</span>
                        {item.process && <span className="config-badge">{item.process}</span>}
                        <span className="discovered-meta">
                          {item.bindAddr}
                          {item.localOnly ? ' · 仅远端回环' : ''}
                        </span>
                        {item.localPort && (
                          <a
                            className="discovered-link"
                            href={localURL}
                            target="_blank"
                            rel="noopener noreferrer"
                          >
                            {localURL}
                            <ExternalLink size={11} />
                          </a>
                        )}
                      </div>
                      <div className="tunnel-actions">
                        {item.forwardId && item.localPort ? (
                          <>
                            <button
                              type="button"
                              className="icon-button"
                              title="复制本地地址"
                              aria-label={`复制 ${localURL}`}
                              onClick={() => void copyURL(localURL)}
                            >
                              <ClipboardCopy size={13} />
                            </button>
                            <button
                              type="button"
                              className="button small secondary"
                              disabled={busyPort}
                              onClick={() => void stopForward(item.forwardId!, item.port)}
                            >
                              {busyPort ? (
                                <LoaderCircle size={13} className="spin" />
                              ) : (
                                <Square size={13} />
                              )}
                              停止
                            </button>
                          </>
                        ) : (
                          <button
                            type="button"
                            className="button small primary"
                            disabled={busyPort}
                            onClick={() => void forwardPort(item)}
                          >
                            {busyPort ? (
                              <LoaderCircle size={13} className="spin" />
                            ) : (
                              <Play size={13} />
                            )}
                            转发
                          </button>
                        )}
                      </div>
                    </div>
                  )
                })}
              </div>
            )}
          </div>
        )}
        {list.length > 0 && <div className="saved-tunnels-heading">已保存的隧道 (-L)</div>}
        {tunnels.isPending ? (
          <div className="transfer-empty" role="status">
            <LoaderCircle size={15} className="spin" />
            正在读取隧道…
          </div>
        ) : tunnels.isError && list.length === 0 ? (
          <div className="transfer-empty" role="alert">
            {messageOf(tunnels.error)}
            <button className="text-button" onClick={() => void tunnels.refetch()}>
              重试
            </button>
          </div>
        ) : list.length === 0 ? (
          <div className="transfer-empty">
            暂无隧道。本地转发（ssh -L）把服务所在机器回环地址上的一个端口，经 SSH
            主机转发到从该主机可达的目标地址。
          </div>
        ) : (
          list.map((tunnel) => {
            const { host, jumpChain, problem } = resolveHosts(tunnel, hosts)
            const { status } = tunnel
            const running = status.state === 'running'
            const busy = pending.has(tunnel.id)
            const via = host
              ? `${host.name}${jumpChain.length > 0 ? `（跳板 ${jumpChain.map((item) => item.name).join(' → ')}）` : ''}`
              : '未知主机'
            const route = `${side} ${endpoint(tunnel.listenHost, tunnel.listenPort)} → 经 ${via} → 目标 ${endpoint(tunnel.targetHost, tunnel.targetPort)}`
            return (
              <div className="transfer-row tunnel-row" key={tunnel.id}>
                <div
                  className={`transfer-state ${running ? 'done' : status.state === 'failed' ? 'error' : ''}`}
                >
                  {running ? (
                    <Activity size={17} />
                  ) : status.state === 'failed' ? (
                    <CircleAlert size={17} />
                  ) : (
                    <CircleStop size={17} />
                  )}
                </div>
                <div className="transfer-description">
                  <strong>{tunnel.name}</strong>
                  <small title={route}>{route}</small>
                  {running ? (
                    <small className="tunnel-stats">
                      连接 {status.activeConnections} 活动 / {status.totalConnections} 累计 · 发送{' '}
                      {formatBytes(status.bytesSent)} · 接收 {formatBytes(status.bytesReceived)}
                    </small>
                  ) : status.state === 'failed' && status.error ? (
                    <small className="tunnel-error" title={status.error.message}>
                      {status.error.message}
                    </small>
                  ) : null}
                </div>
                <span className={`transfer-label tunnel-state-label ${status.state}`}>
                  {stateLabel[status.state]}
                </span>
                <div className="tunnel-actions">
                  {running ? (
                    <button
                      className="button small secondary"
                      disabled={busy}
                      aria-label={`停止隧道 ${tunnel.name}`}
                      onClick={() => stop(tunnel)}
                    >
                      {busy ? <LoaderCircle size={13} className="spin" /> : <Square size={13} />}
                      停止
                    </button>
                  ) : (
                    <button
                      className="button small primary"
                      disabled={busy || !host || !!problem}
                      title={problem}
                      aria-label={`启动隧道 ${tunnel.name}`}
                      onClick={() => {
                        if (host) setLaunch({ tunnel, host, jumpChain })
                      }}
                    >
                      <Play size={13} />
                      启动
                    </button>
                  )}
                  <button
                    className="icon-button"
                    disabled={running || busy}
                    title={running ? '运行中的隧道不能修改，请先停止' : '编辑隧道'}
                    aria-label={`编辑隧道 ${tunnel.name}`}
                    onClick={() => setEditing(tunnel)}
                  >
                    <Pencil size={14} />
                  </button>
                  <button
                    className="icon-button danger-hover"
                    disabled={running || busy}
                    title={running ? '运行中的隧道不能删除，请先停止' : '删除隧道'}
                    aria-label={`删除隧道 ${tunnel.name}`}
                    onClick={() => remove(tunnel)}
                  >
                    <Trash2 size={14} />
                  </button>
                </div>
              </div>
            )
          })
        )}
      </div>
      {editing && (
        <TunnelDialog
          remote={auth.remote}
          hosts={hosts}
          tunnel={editing === 'new' ? undefined : editing}
          onClose={() => setEditing(null)}
        />
      )}
      {launch && (
        <ConnectionDialog
          auth={auth}
          host={launch.host}
          jumpChain={launch.jumpChain}
          purpose={{ kind: 'tunnel', tunnelID: launch.tunnel.id, label: launch.tunnel.name }}
          onClose={() => setLaunch(null)}
          onConnected={(result) => started(launch, result)}
        />
      )}
    </section>
  )
}
