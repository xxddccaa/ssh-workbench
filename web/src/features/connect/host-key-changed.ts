export interface HostKeyChangedInfo {
  code: 'host_key_changed'
  message: string
  address: string
  fingerprint: string
  previousFingerprint: string
}

export interface ConnectionErrorInput {
  code?: string
  message?: string
  details?: unknown
}

function stringField(record: Record<string, unknown>, key: string): string {
  const value = record[key]
  return typeof value === 'string' ? value.trim() : ''
}

export function parseHostKeyChanged(
  error: ConnectionErrorInput | null | undefined,
): HostKeyChangedInfo | null {
  if (!error || error.code !== 'host_key_changed') return null
  const details =
    typeof error.details === 'object' && error.details !== null
      ? (error.details as Record<string, unknown>)
      : null
  if (!details) return null
  const address = stringField(details, 'address')
  if (!address) return null
  return {
    code: 'host_key_changed',
    message:
      error.message?.trim() ||
      '主机密钥与已保存记录不同，已阻止连接。请先通过可信渠道核对服务器身份。',
    address,
    fingerprint: stringField(details, 'fingerprint'),
    previousFingerprint: stringField(details, 'previousFingerprint'),
  }
}
