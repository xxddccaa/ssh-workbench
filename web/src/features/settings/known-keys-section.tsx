import { useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { LoaderCircle, RotateCcw, ShieldCheck, Trash2 } from 'lucide-react'
import { api, messageOf } from '../../shared/api/client'
import type { KnownKey } from '../../shared/api/types'
import { useNotice } from '../../shared/ui/notices'

function formatTrustedAt(value: string): string {
  const date = new Date(value)
  if (Number.isNaN(date.getTime())) return value
  return date.toLocaleString('zh-CN', {
    year: 'numeric',
    month: '2-digit',
    day: '2-digit',
    hour: '2-digit',
    minute: '2-digit',
    hour12: false,
  })
}

export function KnownKeysSection() {
  const knownKeys = useQuery({ queryKey: ['known-keys'], queryFn: api.knownKeys })
  const queries = useQueryClient()
  const notify = useNotice()
  const [deleting, setDeleting] = useState<string | null>(null)
  const [error, setError] = useState('')

  async function remove(item: KnownKey) {
    if (
      !window.confirm(
        `移除主机 ${item.address} 的已信任密钥？\n\n指纹：${item.fingerprint}\n\n移除后，下次连接该主机时会重新验证并要求确认服务器指纹；此操作不会修改本机 ~/.ssh/known_hosts。`,
      )
    )
      return
    setDeleting(item.address)
    setError('')
    try {
      await api.deleteKnownKey(item.address)
      queries.setQueryData<KnownKey[]>(['known-keys'], (list) =>
        list?.filter((entry) => entry.address !== item.address),
      )
      await queries.invalidateQueries({ queryKey: ['known-keys'] })
      notify(`已移除 ${item.address} 的主机密钥记录。`)
    } catch (problem) {
      setError(messageOf(problem))
    } finally {
      setDeleting(null)
    }
  }

  return (
    <section className="settings-block form-stack" aria-labelledby="known-keys-title">
      <div className="settings-block-header">
        <h4 id="known-keys-title">已信任主机密钥（Known Hosts）</h4>
        <button
          type="button"
          className="button secondary small"
          disabled={knownKeys.isFetching || deleting !== null}
          onClick={() => {
            setError('')
            void knownKeys.refetch()
          }}
        >
          <RotateCcw size={14} />
          刷新
        </button>
      </div>
      {knownKeys.isPending ? (
        <p className="muted-copy settings-loading">
          <LoaderCircle className="spin" size={16} />
          正在读取已信任主机密钥…
        </p>
      ) : knownKeys.isError ? (
        <div className="inline-error" role="alert">
          {messageOf(knownKeys.error)}
        </div>
      ) : knownKeys.data.length === 0 ? (
        <p className="muted-copy">尚未保存任何已信任的主机密钥。</p>
      ) : (
        <ul className="settings-known-keys">
          {knownKeys.data.map((item) => (
            <li key={item.address}>
              <ShieldCheck size={17} />
              <div className="settings-known-key-body">
                <strong>{item.address}</strong>
                <span>
                  {item.algorithm} · 信任于 {formatTrustedAt(item.trustedAt)}
                </span>
                <code>{item.fingerprint}</code>
              </div>
              <button
                type="button"
                className="icon-button danger-hover"
                aria-label={`移除主机密钥 ${item.address}`}
                title="移除主机密钥"
                disabled={deleting !== null}
                onClick={() => void remove(item)}
              >
                {deleting === item.address ? (
                  <LoaderCircle className="spin" size={15} />
                ) : (
                  <Trash2 size={15} />
                )}
              </button>
            </li>
          ))}
        </ul>
      )}
      {error && (
        <div className="inline-error" role="alert">
          {error}
        </div>
      )}
      <p className="form-hint">
        仅管理本工作台 SQLite 信任库中的记录，不会读取或修改本机 ~/.ssh/known_hosts。云服务器或容器重建导致主机密钥变更时，可在此移除旧记录后重新连接并核对新指纹。
      </p>
    </section>
  )
}
