import { useEffect, useMemo, useRef, useState, type FormEvent, type KeyboardEvent } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Activity,
  ChevronDown,
  ChevronRight,
  CircleAlert,
  CircleStop,
  ClipboardCopy,
  ExternalLink,
  LoaderCircle,
  Pencil,
  Play,
  Plus,
  RefreshCw,
  RotateCw,
  Square,
  Trash2,
} from 'lucide-react'
import { api, ApiError, messageOf } from '../../shared/api/client'
import type {
  AuthState,
  HostProfile,
  LaunchResult,
  SessionForward,
  SessionPorts,
  Tunnel,
} from '../../shared/api/types'
import { formatBytes } from '../../shared/lib/format'
import { matches } from '../../shared/lib/keybindings'
import { Modal } from '../../shared/ui/modal'
import { useNotice } from '../../shared/ui/notices'
import { ConnectionDialog } from '../connect/connection-dialog'
import { TunnelDialog } from './tunnel-dialog'
import { endpoint, listenLocationNote, parsePort } from './tunnel-form'
import './tunnels.css'

const stateLabel = { running: '运行中', stopped: '已停止', failed: '失败' } as const

interface Launch {
  tunnel: Tunnel
  host: HostProfile
  jumpChain: HostProfile[]
}

interface PortEntry {
  port: number
  process?: string
  bindAddr?: string
  localOnly?: boolean
  forwardId?: string
  localPort?: number
  discovered: boolean
}

function holdComposingEnter(event: KeyboardEvent<HTMLFormElement>) {
  if (event.key === 'Enter' && (event.nativeEvent.isComposing || event.keyCode === 229))
    event.preventDefault()
}

function forwardHint(remotePort: number, localPort: number): string {
  if (localPort === remotePort) return ''
  const diff = localPort - remotePort
  if (diff === 1 || diff === 2) return `（原端口不可用，已顺延 +${diff}）`
  if (remotePort >= 65535) return '（原端口不可用，已随机分配）'
  if (remotePort === 65534) return '（原端口与 +1 均不可用，已随机分配）'
  return '（原端口、+1 与 +2 均不可用，已随机分配）'
}

function shiftedBadgeLabel(remotePort: number, localPort: number): string {
  const diff = localPort - remotePort
  if (diff === 1 || diff === 2) return `已顺延 +${diff}`
  return '随机端口'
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
  toggleKeys,
  onForwardStarted,
  onForwardStopped,
  onClose,
}: {
  auth: AuthState
  hosts: HostProfile[]
  activeTerminalID?: string
  activeHostName?: string
  toggleKeys?: string
  onForwardStarted?: (terminalID: string, remotePort: number) => void
  onForwardStopped?: (terminalID: string, remotePort: number) => void
  onClose: () => void
}) {
  const tunnels = useQuery({ queryKey: ['tunnels'], queryFn: api.tunnels, refetchInterval: 3000 })
  const allForwardsQuery = useQuery({
    queryKey: ['forwards'],
    queryFn: api.forwards,
    refetchInterval: 3000,
  })
  const sessionPorts = useQuery({
    queryKey: ['sessionPorts', activeTerminalID],
    queryFn: ({ signal }) => api.sessionPorts(activeTerminalID!, signal),
    enabled: !!activeTerminalID,
    refetchInterval: (query) =>
      query.state.error || query.state.data?.supported === false ? false : 8000,
    retry: false,
  })
  const queries = useQueryClient()
  const notice = useNotice()
  const [editing, setEditing] = useState<Tunnel | 'new' | null>(null)
  const [launch, setLaunch] = useState<Launch | null>(null)
  const [pending, setPending] = useState<ReadonlySet<string>>(new Set())
  const [pendingPorts, setPendingPorts] = useState<ReadonlySet<number>>(new Set())
  const [pendingOtherForwards, setPendingOtherForwards] = useState<ReadonlySet<string>>(new Set())
  const [quickSubmitting, setQuickSubmitting] = useState(false)
  const [restartingAll, setRestartingAll] = useState(false)
  const [quickPort, setQuickPort] = useState('')
  const [quickError, setQuickError] = useState('')
  const [showSystemPorts, setShowSystemPorts] = useState(false)
  const [advancedOpen, setAdvancedOpen] = useState<boolean | null>(null)
  const inflight = useRef(new Set<string>())
  const inflightPorts = useRef(new Set<number>())
  const inflightOther = useRef(new Set<string>())
  const list = tunnels.data ?? []
  const side = auth.remote ? '服务器' : '本地'
  const activeForwards = sessionPorts.data?.forwards ?? []
  const otherForwards = (allForwardsQuery.data ?? []).filter(
    (fwd) => fwd.terminalId !== activeTerminalID,
  )
  const showAdvanced = advancedOpen ?? (!activeTerminalID || list.length > 0)

  // Re-pressing tunnels.toggle closes the floating overlay cleanly when no
  // child modal is stacked on top of it.
  useEffect(() => {
    if (!toggleKeys || editing || launch) return
    const listener = (event: globalThis.KeyboardEvent) => {
      if (event.isComposing || event.key === 'Process' || event.keyCode === 229) return
      if (matches(event, toggleKeys)) {
        event.preventDefault()
        onClose()
      }
    }
    window.addEventListener('keydown', listener)
    return () => window.removeEventListener('keydown', listener)
  }, [toggleKeys, editing, launch, onClose])

  const portEntries = useMemo<PortEntry[]>(() => {
    const byPort = new Map<number, PortEntry>()
    const forwardsByRemote = new Map<number, SessionForward>()
    for (const fwd of activeForwards) forwardsByRemote.set(fwd.remotePort, fwd)

    for (const item of sessionPorts.data?.ports ?? []) {
      const fwd = forwardsByRemote.get(item.port)
      if (!showSystemPorts && item.port === 22 && !item.forwardId && !fwd) continue
      byPort.set(item.port, {
        port: item.port,
        process: item.process,
        bindAddr: item.bindAddr,
        localOnly: item.localOnly,
        forwardId: item.forwardId ?? fwd?.id,
        localPort: item.localPort ?? fwd?.listenPort,
        discovered: true,
      })
    }
    for (const fwd of activeForwards) {
      if (!byPort.has(fwd.remotePort)) {
        byPort.set(fwd.remotePort, {
          port: fwd.remotePort,
          forwardId: fwd.id,
          localPort: fwd.listenPort,
          discovered: false,
        })
      }
    }
    return [...byPort.values()].sort((a, b) => {
      const aActive = a.forwardId ? 0 : 1
      const bActive = b.forwardId ? 0 : 1
      if (aActive !== bActive) return aActive - bActive
      return a.port - b.port
    })
  }, [activeForwards, sessionPorts.data?.ports, showSystemPorts])

  function applyForwardToCache(terminalID: string, created: SessionForward) {
    queries.setQueryData<SessionPorts>(['sessionPorts', terminalID], (previous) => {
      const base: SessionPorts = previous ?? { supported: true, ports: [], forwards: [] }
      const forwards = [
        ...base.forwards.filter((item) => item.id !== created.id && item.remotePort !== created.remotePort),
        created,
      ].sort((a, b) => a.remotePort - b.remotePort)
      const ports = base.ports.map((item) =>
        item.port === created.remotePort
          ? { ...item, forwardId: created.id, localPort: created.listenPort }
          : item,
      )
      return { ...base, forwards, ports }
    })
    queries.setQueryData<SessionForward[]>(['forwards'], (previous) => {
      const list = previous ?? []
      return [...list.filter((item) => item.id !== created.id), created]
    })
  }

  function removeForwardFromCache(terminalID: string, forwardID: string) {
    queries.setQueryData<SessionPorts>(['sessionPorts', terminalID], (previous) => {
      if (!previous) return previous
      const forwards = previous.forwards.filter((item) => item.id !== forwardID)
      const ports = previous.ports.map((item) =>
        item.forwardId === forwardID ? { ...item, forwardId: undefined, localPort: undefined } : item,
      )
      return { ...previous, forwards, ports }
    })
    queries.setQueryData<SessionForward[]>(['forwards'], (previous) =>
      previous ? previous.filter((item) => item.id !== forwardID) : previous,
    )
  }

  async function forwardPortNumber(port: number, fromQuickForm = false) {
    if (!activeTerminalID || inflightPorts.current.has(port)) return
    const existing = activeForwards.find((item) => item.remotePort === port)
    if (existing) {
      if (fromQuickForm) setQuickPort('')
      setQuickError('')
      notice(`端口 :${port} 已在转发至 ${existing.listenHost}:${existing.listenPort}`)
      return
    }
    inflightPorts.current.add(port)
    setPendingPorts(new Set(inflightPorts.current))
    if (fromQuickForm) {
      setQuickSubmitting(true)
      setQuickError('')
    }
    try {
      const created = await api.createSessionForward(activeTerminalID, port)
      applyForwardToCache(activeTerminalID, created)
      onForwardStarted?.(activeTerminalID, port)
      void queries.invalidateQueries({ queryKey: ['forwards'] })
      if (fromQuickForm) setQuickPort('')
      notice(
        `已转发 :${port} → ${created.listenHost}:${created.listenPort}${forwardHint(port, created.listenPort)}`,
      )
    } catch (problem) {
      const text = messageOf(problem)
      if (fromQuickForm) setQuickError(text)
      else notice(text)
    } finally {
      inflightPorts.current.delete(port)
      setPendingPorts(new Set(inflightPorts.current))
      if (fromQuickForm) setQuickSubmitting(false)
    }
  }

  function submitQuickForward(event: FormEvent) {
    event.preventDefault()
    if (!activeTerminalID || quickSubmitting) return
    const parsed = parsePort(quickPort)
    if (parsed === undefined) {
      setQuickError('请输入 1–65535 的服务器端口号。')
      return
    }
    void forwardPortNumber(parsed, true)
  }

  async function stopForward(forwardID: string, remotePort: number) {
    if (!activeTerminalID || inflightPorts.current.has(remotePort)) return
    inflightPorts.current.add(remotePort)
    setPendingPorts(new Set(inflightPorts.current))
    try {
      await api.stopSessionForward(activeTerminalID, forwardID)
      removeForwardFromCache(activeTerminalID, forwardID)
      onForwardStopped?.(activeTerminalID, remotePort)
      void queries.invalidateQueries({ queryKey: ['forwards'] })
    } catch (problem) {
      notice(messageOf(problem))
    } finally {
      inflightPorts.current.delete(remotePort)
      setPendingPorts(new Set(inflightPorts.current))
    }
  }

  async function restartForward(forwardID: string, remotePort: number) {
    if (!activeTerminalID || inflightPorts.current.has(remotePort)) return
    inflightPorts.current.add(remotePort)
    setPendingPorts(new Set(inflightPorts.current))
    try {
      try {
        await api.stopSessionForward(activeTerminalID, forwardID)
      } catch (problem) {
        if (!(problem instanceof ApiError && problem.code === 'forward_not_found')) throw problem
      }
      removeForwardFromCache(activeTerminalID, forwardID)
      const created = await api.createSessionForward(activeTerminalID, remotePort)
      applyForwardToCache(activeTerminalID, created)
      onForwardStarted?.(activeTerminalID, remotePort)
      notice(
        `已重启转发 :${remotePort} → ${created.listenHost}:${created.listenPort}${forwardHint(remotePort, created.listenPort)}`,
      )
    } catch (problem) {
      notice(`重启 :${remotePort} 失败：${messageOf(problem)}`)
    } finally {
      void queries.invalidateQueries({ queryKey: ['forwards'] })
      void queries.invalidateQueries({ queryKey: ['sessionPorts', activeTerminalID] })
      inflightPorts.current.delete(remotePort)
      setPendingPorts(new Set(inflightPorts.current))
    }
  }

  async function restartAllForwards() {
    if (!activeTerminalID || activeForwards.length === 0 || restartingAll) return
    const targets = [...activeForwards].sort((a, b) => a.remotePort - b.remotePort)
    if (targets.some((item) => inflightPorts.current.has(item.remotePort))) return
    for (const item of targets) inflightPorts.current.add(item.remotePort)
    setPendingPorts(new Set(inflightPorts.current))
    setRestartingAll(true)
    try {
      const stopOutcomes = await Promise.allSettled(
        targets.map((item) => api.stopSessionForward(activeTerminalID, item.id)),
      )
      const toRecreate: SessionForward[] = []
      const failedPorts: number[] = []
      stopOutcomes.forEach((outcome, index) => {
        const target = targets[index]
        if (
          outcome.status === 'fulfilled' ||
          (outcome.reason instanceof ApiError && outcome.reason.code === 'forward_not_found')
        ) {
          removeForwardFromCache(activeTerminalID, target.id)
          toRecreate.push(target)
        } else {
          failedPorts.push(target.remotePort)
        }
      })

      const restartedSummary: string[] = []
      for (const target of toRecreate) {
        try {
          const created = await api.createSessionForward(activeTerminalID, target.remotePort)
          applyForwardToCache(activeTerminalID, created)
          onForwardStarted?.(activeTerminalID, target.remotePort)
          restartedSummary.push(`${target.remotePort} → :${created.listenPort}`)
        } catch {
          failedPorts.push(target.remotePort)
        }
      }

      if (restartedSummary.length > 0 && failedPorts.length === 0) {
        notice(`已重启 ${restartedSummary.length} 个端口转发：${restartedSummary.join('，')}`)
      } else if (restartedSummary.length > 0) {
        notice(
          `已重启 ${restartedSummary.length} 个端口转发：${restartedSummary.join('，')}；失败：${failedPorts.join('、')}`,
        )
      } else if (failedPorts.length > 0) {
        notice(`重启端口转发失败：${failedPorts.join('、')}`)
      }
    } finally {
      void queries.invalidateQueries({ queryKey: ['forwards'] })
      void queries.invalidateQueries({ queryKey: ['sessionPorts', activeTerminalID] })
      for (const item of targets) inflightPorts.current.delete(item.remotePort)
      setPendingPorts(new Set(inflightPorts.current))
      setRestartingAll(false)
    }
  }

  async function stopOtherForward(forward: SessionForward) {
    if (inflightOther.current.has(forward.id)) return
    inflightOther.current.add(forward.id)
    setPendingOtherForwards(new Set(inflightOther.current))
    try {
      await api.stopSessionForward(forward.terminalId, forward.id)
      removeForwardFromCache(forward.terminalId, forward.id)
      onForwardStopped?.(forward.terminalId, forward.remotePort)
      void queries.invalidateQueries({ queryKey: ['forwards'] })
    } catch (problem) {
      notice(messageOf(problem))
    } finally {
      inflightOther.current.delete(forward.id)
      setPendingOtherForwards(new Set(inflightOther.current))
    }
  }

  async function restartOtherForward(forward: SessionForward) {
    if (inflightOther.current.has(forward.id)) return
    inflightOther.current.add(forward.id)
    setPendingOtherForwards(new Set(inflightOther.current))
    try {
      try {
        await api.stopSessionForward(forward.terminalId, forward.id)
      } catch (problem) {
        if (!(problem instanceof ApiError && problem.code === 'forward_not_found')) throw problem
      }
      removeForwardFromCache(forward.terminalId, forward.id)
      const created = await api.createSessionForward(forward.terminalId, forward.remotePort)
      applyForwardToCache(forward.terminalId, created)
      onForwardStarted?.(forward.terminalId, forward.remotePort)
      notice(
        `已重启转发 :${forward.remotePort} → ${created.listenHost}:${created.listenPort}${forwardHint(forward.remotePort, created.listenPort)}`,
      )
    } catch (problem) {
      notice(`重启 :${forward.remotePort} 失败：${messageOf(problem)}`)
    } finally {
      void queries.invalidateQueries({ queryKey: ['forwards'] })
      inflightOther.current.delete(forward.id)
      setPendingOtherForwards(new Set(inflightOther.current))
    }
  }

  async function copyAddress(value: string) {
    try {
      await navigator.clipboard.writeText(value)
      notice(`已复制 ${value}`)
    } catch {
      notice(`地址：${value}`)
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

  function renderEndpoint(port: number) {
    const address = `127.0.0.1:${port}`
    const url = `http://${address}`
    if (auth.remote) {
      return <span className="discovered-endpoint">{address}</span>
    }
    return (
      <a className="discovered-link" href={url} target="_blank" rel="noopener noreferrer">
        {url}
        <ExternalLink size={11} />
      </a>
    )
  }

  return (
    <>
      <Modal
        className="tunnel-modal"
        title="端口转发隧道"
        description={listenLocationNote(auth.remote)}
        onClose={onClose}
      >
        <div className="tunnel-modal-body">
          {activeTerminalID ? (
            <section className="discovered-section" aria-label="自动嗅探与一键转发">
              <form
                className="quick-forward-form"
                noValidate
                onKeyDown={holdComposingEnter}
                onSubmit={submitQuickForward}
              >
                <input
                  autoFocus
                  type="text"
                  inputMode="numeric"
                  autoComplete="off"
                  spellCheck={false}
                  maxLength={5}
                  aria-label="服务器端口"
                  placeholder="输入服务器端口（如 3000），回车即转发"
                  value={quickPort}
                  onChange={(event) => {
                    setQuickPort(event.target.value)
                    if (quickError) setQuickError('')
                  }}
                />
                <button
                  type="submit"
                  className="button primary small"
                  disabled={quickSubmitting}
                >
                  {quickSubmitting ? <LoaderCircle size={13} className="spin" /> : <Play size={13} />}
                  转发
                </button>
              </form>
              <p className="quick-forward-hint">
                只需填写服务器端口：默认映射同端口，不可用依次尝试 +1、+2，均不可用自动随机；已记住的端口在重连时会自动恢复，点「停止」会取消自动恢复。
              </p>
              {quickError && (
                <div className="quick-forward-error" role="alert">
                  {quickError}
                </div>
              )}

              <div className="discovered-heading">
                <div className="discovered-heading-left">
                  <strong title={activeHostName ?? 'SSH'}>
                    自动嗅探 · {activeHostName ?? 'SSH'}
                  </strong>
                  <span className="subtle-badge">{portEntries.length}</span>
                  {activeForwards.length > 0 && (
                    <span className="config-badge">{activeForwards.length} 已转发</span>
                  )}
                </div>
                <div className="discovered-heading-right">
                  {activeForwards.length > 0 && (
                    <button
                      type="button"
                      className="text-button tunnel-restart-all"
                      disabled={
                        restartingAll ||
                        activeForwards.some((item) => pendingPorts.has(item.remotePort))
                      }
                      title="关闭当前会话所有旧转发监听并重建"
                      aria-label="重启全部转发"
                      onClick={() => void restartAllForwards()}
                    >
                      <RotateCw size={12} className={restartingAll ? 'spin' : ''} />
                      全部重启
                    </button>
                  )}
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

              {portEntries.length > 0 && (
                <div className="discovered-list">
                  {portEntries.map((item) => {
                    const copyValue = item.localPort
                      ? auth.remote
                        ? `127.0.0.1:${item.localPort}`
                        : `http://127.0.0.1:${item.localPort}`
                      : ''
                    const copyLabel = auth.remote ? '复制服务器监听地址' : '复制本地地址'
                    const busyPort = pendingPorts.has(item.port)
                    const shifted = item.localPort !== undefined && item.localPort !== item.port
                    return (
                      <div className="discovered-row" key={item.port}>
                        <div className="discovered-main">
                          <span className="discovered-port">:{item.port}</span>
                          {item.process && <span className="config-badge">{item.process}</span>}
                          {item.bindAddr ? (
                            <span className="discovered-meta">
                              {item.bindAddr}
                              {item.localOnly ? ' · 仅远端回环' : ''}
                            </span>
                          ) : (
                            <span className="discovered-meta">手动转发</span>
                          )}
                          {item.localPort && (
                            <>
                              {renderEndpoint(item.localPort)}
                              {shifted && (
                                <span className="subtle-badge">
                                  {shiftedBadgeLabel(item.port, item.localPort)}
                                </span>
                              )}
                            </>
                          )}
                        </div>
                        <div className="tunnel-actions">
                          {item.forwardId && item.localPort ? (
                            <>
                              <button
                                type="button"
                                className="icon-button"
                                title={copyLabel}
                                aria-label={`复制 ${copyValue}`}
                                onClick={() => void copyAddress(copyValue)}
                              >
                                <ClipboardCopy size={13} />
                              </button>
                              <button
                                type="button"
                                className="icon-button"
                                disabled={busyPort}
                                title="重启此转发（关闭旧监听并重建）"
                                aria-label={`重启转发端口 ${item.port}`}
                                onClick={() => void restartForward(item.forwardId!, item.port)}
                              >
                                <RotateCw size={13} className={busyPort ? 'spin' : ''} />
                              </button>
                              <button
                                type="button"
                                className="button small secondary"
                                disabled={busyPort}
                                aria-label={`停止转发端口 ${item.port}`}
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
                              aria-label={`转发端口 ${item.port}`}
                              onClick={() => void forwardPortNumber(item.port)}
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

              {sessionPorts.isPending ? (
                <div className="discovered-empty">
                  <LoaderCircle size={13} className="spin" />
                  <span>正在探测远端监听端口…</span>
                </div>
              ) : sessionPorts.isError ? (
                <div className="discovered-empty">{messageOf(sessionPorts.error)}</div>
              ) : !sessionPorts.data?.supported ? (
                <div className="discovered-empty">
                  {sessionPorts.data?.reason ??
                    '暂不支持自动探测远端监听端口，可直接上方输入端口转发。'}
                </div>
              ) : portEntries.length === 0 ? (
                <div className="discovered-empty">
                  未发现其他监听端口。启动服务后点刷新即可一键转发，或直接上方输入端口号。
                </div>
              ) : null}
            </section>
          ) : (
            <div className="tunnel-no-session">
              打开 SSH 会话后，可自动嗅探远端端口或输入单个端口号一键转发。
            </div>
          )}

          {otherForwards.length > 0 && (
            <section className="discovered-section tunnel-other-section" aria-label="其他会话的转发">
              <div className="discovered-heading">
                <div className="discovered-heading-left">
                  <strong>其他会话中的转发</strong>
                  <span className="subtle-badge">{otherForwards.length}</span>
                </div>
              </div>
              <div className="discovered-list">
                {otherForwards.map((fwd) => {
                  const busy = pendingOtherForwards.has(fwd.id)
                  const copyValue = auth.remote
                    ? `127.0.0.1:${fwd.listenPort}`
                    : `http://127.0.0.1:${fwd.listenPort}`
                  return (
                    <div className="discovered-row" key={fwd.id}>
                      <div className="discovered-main">
                        <span className="discovered-port">:{fwd.remotePort}</span>
                        {renderEndpoint(fwd.listenPort)}
                        {fwd.listenPort !== fwd.remotePort && (
                          <span className="subtle-badge">
                            {shiftedBadgeLabel(fwd.remotePort, fwd.listenPort)}
                          </span>
                        )}
                      </div>
                      <div className="tunnel-actions">
                        <button
                          type="button"
                          className="icon-button"
                          title={auth.remote ? '复制服务器监听地址' : '复制本地地址'}
                          aria-label={`复制 ${copyValue}`}
                          onClick={() => void copyAddress(copyValue)}
                        >
                          <ClipboardCopy size={13} />
                        </button>
                        <button
                          type="button"
                          className="icon-button"
                          disabled={busy}
                          title="重启此转发（关闭旧监听并重建）"
                          aria-label={`重启转发端口 ${fwd.remotePort}`}
                          onClick={() => void restartOtherForward(fwd)}
                        >
                          <RotateCw size={13} className={busy ? 'spin' : ''} />
                        </button>
                        <button
                          type="button"
                          className="button small secondary"
                          disabled={busy}
                          aria-label={`停止转发端口 ${fwd.remotePort}`}
                          onClick={() => void stopOtherForward(fwd)}
                        >
                          {busy ? (
                            <LoaderCircle size={13} className="spin" />
                          ) : (
                            <Square size={13} />
                          )}
                          停止
                        </button>
                      </div>
                    </div>
                  )
                })}
              </div>
            </section>
          )}

          <section className="tunnel-advanced" aria-label="已保存的独立隧道">
            <div className="tunnel-advanced-header">
              <button
                type="button"
                className="tunnel-advanced-toggle"
                aria-expanded={showAdvanced}
                onClick={() => setAdvancedOpen(!showAdvanced)}
              >
                {showAdvanced ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
                <span>高级：已保存的独立隧道 (-L)</span>
                <span className="subtle-badge">{list.length}</span>
              </button>
              <button
                type="button"
                className="text-button tunnel-new"
                disabled={hosts.length === 0}
                title={hosts.length === 0 ? '请先添加 SSH 主机' : undefined}
                onClick={() => {
                  setAdvancedOpen(true)
                  setEditing('new')
                }}
              >
                <Plus size={14} />
                新建隧道
              </button>
            </div>

            {showAdvanced && (
              <div className="tunnel-saved-list">
                {tunnels.isPending ? (
                  <div className="discovered-empty" role="status">
                    <LoaderCircle size={14} className="spin" />
                    <span>正在读取隧道…</span>
                  </div>
                ) : tunnels.isError && list.length === 0 ? (
                  <div className="discovered-empty" role="alert">
                    <span>{messageOf(tunnels.error)}</span>
                    <button className="text-button" onClick={() => void tunnels.refetch()}>
                      重试
                    </button>
                  </div>
                ) : list.length === 0 ? (
                  <div className="discovered-empty">
                    暂无保存的隧道。仅在需要长期保存、指定内网目标域名或跨会话运行 -L 隧道时使用。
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
                              连接 {status.activeConnections} 活动 / {status.totalConnections} 累计 ·
                              发送 {formatBytes(status.bytesSent)} · 接收{' '}
                              {formatBytes(status.bytesReceived)}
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
                              {busy ? (
                                <LoaderCircle size={13} className="spin" />
                              ) : (
                                <Square size={13} />
                              )}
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
            )}
          </section>
        </div>
      </Modal>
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
    </>
  )
}
