export const INPUT_LIMIT = 32 * 1024
const OSC52_MAX_BYTES = 1024 * 1024
const OSC52_MAX_BASE64 = Math.ceil((OSC52_MAX_BYTES * 4) / 3) + 4

export type ServerFrame =
  | { kind: 'output'; offset: bigint; bytes: Uint8Array }
  | { kind: 'snapshot'; offset: bigint; bytes: Uint8Array }

export function serverFrame(buffer: ArrayBuffer): ServerFrame {
  if (buffer.byteLength < 9) throw new Error('终端输出帧不完整。')
  const view = new DataView(buffer)
  const kind = view.getUint8(0)
  const offset = view.getBigUint64(1, false)
  const bytes = new Uint8Array(buffer, 9)
  if (kind === 1) {
    if (bytes.length === 0) throw new Error('终端输出帧不完整。')
    return { kind: 'output', offset, bytes }
  }
  if (kind === 3) return { kind: 'snapshot', offset, bytes }
  throw new Error('不支持的终端输出类型。')
}

export function outputFrame(buffer: ArrayBuffer): { offset: bigint; bytes: Uint8Array } {
  const frame = serverFrame(buffer)
  if (frame.kind !== 'output') throw new Error('不支持的终端输出类型。')
  return { offset: frame.offset, bytes: frame.bytes }
}

export function inputFrames(bytes: Uint8Array): Uint8Array<ArrayBuffer>[] {
  const frames: Uint8Array<ArrayBuffer>[] = []
  for (let offset = 0; offset < bytes.length; offset += INPUT_LIMIT) {
    const portion = bytes.subarray(offset, offset + INPUT_LIMIT)
    const frame = new Uint8Array(portion.length + 1)
    frame[0] = 2
    frame.set(portion, 1)
    frames.push(frame)
  }
  return frames
}

export function binaryInput(value: string): Uint8Array {
  return Uint8Array.from(value, (character) => character.charCodeAt(0) & 255)
}

export function reportedDirectory(value: string, hostname: string): string | null {
  if (value.length > 8192) return null
  try {
    const location = new URL(value)
    if (
      location.protocol !== 'file:' ||
      location.username ||
      location.password ||
      location.port ||
      location.search ||
      location.hash
    )
      return null
    if (
      location.hostname.replace(/^\[|\]$/g, '').toLowerCase() !==
      hostname.replace(/^\[|\]$/g, '').toLowerCase()
    )
      return null
    const directory = decodeURIComponent(location.pathname)
    if (!directory.startsWith('/') || directory.length > 4096 || directory.includes('\0'))
      return null
    return directory
  } catch {
    return null
  }
}

export function isComposing(event: KeyboardEvent): boolean {
  return event.isComposing || event.key === 'Process' || event.keyCode === 229
}

/**
 * Decodes write-only OSC 52 clipboard payloads (such as from zellij or tmux).
 * Rejects clipboard read queries ("?"), empty clears, non-clipboard targets,
 * malformed base64, and payloads larger than 1 MiB.
 */
export function parseOsc52(value: string): string | null {
  const separator = value.indexOf(';')
  if (separator < 0) return null
  const target = value.slice(0, separator)
  if (!/^[cp0-7]*$/.test(target)) return null
  if (target !== '' && !target.includes('c') && !target.includes('p')) return null
  const payload = value.slice(separator + 1).replace(/[\r\n\t ]+/g, '')
  if (!payload || payload === '?' || payload.length > OSC52_MAX_BASE64) return null
  if (payload.length % 4 === 1 || !/^[A-Za-z0-9+/]*={0,2}$/.test(payload)) return null
  const padded =
    payload.length % 4 === 0 ? payload : payload + '='.repeat(4 - (payload.length % 4))
  try {
    const raw = atob(padded)
    if (raw.length > OSC52_MAX_BYTES) return null
    const bytes = new Uint8Array(raw.length)
    for (let index = 0; index < raw.length; index++) bytes[index] = raw.charCodeAt(index)
    return new TextDecoder('utf-8', { fatal: false }).decode(bytes)
  } catch {
    return null
  }
}
