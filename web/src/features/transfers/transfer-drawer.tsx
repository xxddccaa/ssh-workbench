import {
  Check,
  CircleAlert,
  ExternalLink,
  FileArchive,
  FileDown,
  FileUp,
  LoaderCircle,
  RotateCcw,
  X,
} from 'lucide-react'
import { formatBytes } from '../../shared/lib/format'
import type { DownloadTask } from './use-downloads'
import type { Transfer } from './use-transfers'

export function TransferDrawer({
  transfers,
  downloads = [],
  onCancel,
  onCancelDownload,
  onRetry,
  onClear,
  onClearDownloads,
  onClose,
}: {
  transfers: Transfer[]
  downloads?: DownloadTask[]
  onCancel: (id: string) => void
  onCancelDownload?: (id: string) => void
  onRetry: (id: string) => void
  onClear: () => void
  onClearDownloads?: () => void
  onClose: () => void
}) {
  const totalCount = transfers.length + downloads.length
  return (
    <section className="transfer-drawer" aria-label="传输任务">
      <header className="panel-heading">
        <div>
          <FileUp size={16} />
          <h2>传输任务</h2>
          <span className="subtle-badge">{totalCount}</span>
        </div>
        <div>
          <button
            className="text-button"
            onClick={() => {
              onClear()
              onClearDownloads?.()
            }}
          >
            清理已结束
          </button>
          <button className="icon-button" aria-label="收起传输任务" onClick={onClose}>
            <X size={16} />
          </button>
        </div>
      </header>
      <div className="transfer-list">
        {totalCount === 0 ? (
          <div className="transfer-empty">
            暂无传输任务。将文件拖进终端或文件面板上传，或在文件树与预览中下载 / ZIP 打包。
          </div>
        ) : (
          <>
            {transfers.map((transfer) => (
            <div className="transfer-row" key={transfer.id}>
              <div className={`transfer-state ${transfer.status}`}>
                {transfer.status === 'done' ? (
                  <Check size={17} />
                ) : transfer.status === 'uploading' ? (
                  <LoaderCircle size={17} className="spin" />
                ) : transfer.status === 'error' ? (
                  <CircleAlert size={17} />
                ) : (
                  <FileUp size={17} />
                )}
              </div>
              <div className="transfer-description">
                <strong>
                  {transfer.name}
                  <span>{formatBytes(transfer.size)}</span>
                </strong>
                <small title={`${transfer.host}:${transfer.directory}`}>
                  {transfer.error ?? `${transfer.host} → ${transfer.directory}`}
                </small>
                {transfer.status === 'uploading' && (
                  <div className="progress-track">
                    <span style={{ width: `${transfer.percent}%` }} />
                  </div>
                )}
              </div>
              <span className="transfer-label">
                {transfer.status === 'uploading'
                  ? transfer.percent === 100
                    ? '等待远端完成'
                    : `${transfer.percent}%`
                  : { queued: '等待上传', done: '已完成', error: '失败', cancelled: '已取消' }[
                      transfer.status
                    ]}
              </span>
              {['queued', 'uploading'].includes(transfer.status) ? (
                <button
                  className="icon-button"
                  aria-label={`取消上传 ${transfer.name}`}
                  onClick={() => onCancel(transfer.id)}
                >
                  <X size={15} />
                </button>
              ) : transfer.status === 'error' ? (
                <button
                  className="icon-button"
                  aria-label={`重试上传 ${transfer.name}`}
                  title="从头重试，不覆盖同名文件"
                  onClick={() => onRetry(transfer.id)}
                >
                  <RotateCcw size={15} />
                </button>
              ) : (
                <span className="button-spacer" />
              )}
            </div>
            ))}
            {downloads.map((download) => (
              <div className="transfer-row" key={`download:${download.id}`}>
                <div
                  className={`transfer-state ${download.status}`}
                  style={download.status === 'handoff' ? { color: 'var(--accent)' } : undefined}
                >
                  {download.status === 'done' ? (
                    <Check size={17} />
                  ) : download.status === 'handoff' ? (
                    <ExternalLink size={17} />
                  ) : download.status === 'downloading' ? (
                    <LoaderCircle size={17} className="spin" />
                  ) : download.status === 'error' ? (
                    <CircleAlert size={17} />
                  ) : download.kind === 'archive' ? (
                    <FileArchive size={17} />
                  ) : (
                    <FileDown size={17} />
                  )}
                </div>
                <div className="transfer-description">
                  <strong>
                    <span
                      className="subtle-badge"
                      style={{ flexShrink: 0, color: 'var(--muted)' }}
                    >
                      {download.kind === 'archive' ? 'ZIP 打包' : '下载'}
                    </span>
                    <span
                      style={{
                        minWidth: 0,
                        overflow: 'hidden',
                        textOverflow: 'ellipsis',
                        whiteSpace: 'nowrap',
                        color: 'inherit',
                        fontSize: 'inherit',
                      }}
                      title={download.name}
                    >
                      {download.name}
                    </span>
                    <span style={{ flexShrink: 0 }}>
                      {download.totalBytes !== null
                        ? `${formatBytes(download.loadedBytes)} / ${formatBytes(download.totalBytes)}`
                        : formatBytes(download.loadedBytes)}
                    </span>
                  </strong>
                  <small
                    title={download.error ?? `${download.host}:${download.path}`}
                    style={download.status === 'error' ? { color: 'var(--danger)' } : undefined}
                  >
                    {download.error ?? `${download.host} ← ${download.path}`}
                  </small>
                  {download.status === 'downloading' && download.percent !== null && (
                    <div className="progress-track">
                      <span style={{ width: `${download.percent}%` }} />
                    </div>
                  )}
                </div>
                <span
                  className="transfer-label"
                  style={{ width: 'auto', minWidth: 95, whiteSpace: 'nowrap' }}
                >
                  {download.status === 'downloading'
                    ? download.percent !== null
                      ? `${download.percent}%`
                      : `已接收 ${formatBytes(download.loadedBytes)}`
                    : {
                        done: '已完成',
                        handoff: '已交给浏览器下载',
                        error: '失败',
                        cancelled: '已取消',
                      }[download.status]}
                </span>
                {download.status === 'downloading' && onCancelDownload ? (
                  <button
                    type="button"
                    className="icon-button"
                    aria-label={`取消${download.kind === 'archive' ? '打包下载' : '下载'} ${download.name}`}
                    onClick={() => onCancelDownload(download.id)}
                  >
                    <X size={15} />
                  </button>
                ) : (
                  <span className="button-spacer" />
                )}
              </div>
            ))}
          </>
        )}
      </div>
    </section>
  )
}
