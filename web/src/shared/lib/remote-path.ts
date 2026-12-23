import type { HostProfile } from '../api/types'
import { isSSHConfigHost } from '../../features/hosts/host-helpers'

export const REMOTE_PATH_MIME = 'application/x-sshw-remote-path'
export const VSCODE_DOWNLOAD_URL = 'https://code.visualstudio.com/download'

export interface NoticeAction {
  label: string
  href: string
}

export type NotifyFn = (message: string, action?: NoticeAction) => void

function stripTerminalControls(value: string): string {
  let out = ''
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i)
    if (code >= 0x20 && code !== 0x7f) out += value[i]
  }
  return out
}

/**
 * Formats a remote absolute path for direct insertion into a terminal prompt
 * bound for AI CLIs: plain path with one leading and one trailing space, no
 * `@` prefix, no quotes, and all ASCII control characters stripped.
 */
export function formatInsertedPath(rawPath: string): string {
  const cleaned = stripTerminalControls(rawPath)
  if (!cleaned.trim()) return ''
  return ` ${cleaned} `
}

function encodePosixPathSegments(absPath: string): string {
  const cleaned = stripTerminalControls(absPath).trim()
  if (!cleaned || cleaned === '/') return '/'
  const withLeading = cleaned.startsWith('/') ? cleaned : `/${cleaned}`
  return withLeading
    .split('/')
    .map((segment) => encodeURIComponent(segment))
    .join('/')
}

/**
 * Builds a `vscode://vscode-remote/ssh-remote+...` URI that opens a remote
 * directory in a new local VS Code window (`?windowId=_blank`).
 */
export function vscodeRemoteSSHURL(
  host: HostProfile,
  absPath: string,
): { url: string; warning?: string } {
  let authority: string
  let warning: string | undefined
  if (isSSHConfigHost(host)) {
    authority = host.name.trim()
  } else {
    const hostText = host.hostname.trim().replace(/^\[(.*)\]$/, '$1')
    if (!hostText) return { url: '', warning: '主机地址为空，无法生成 VS Code 链接。' }
    const rawHost = hostText.includes(':') ? `[${hostText}]` : hostText
    const userPart = host.username.trim() ? `${host.username.trim()}@` : ''
    const portPart = host.port && host.port !== 22 ? `:${host.port}` : ''
    authority = `${userPart}${rawHost}${portPart}`
    warning = '如主机未写入本机 ~/.ssh/config，VS Code 可能需要重新认证或配置跳板。'
  }
  if (!authority) return { url: '', warning: '主机地址为空，无法生成 VS Code 链接。' }
  const encodedAuthority = encodeURIComponent(authority)
  const encodedPath = encodePosixPathSegments(absPath)
  // `ssh-remote+<authority>` followed by encoded POSIX path (e.g. `/workspace`)
  // yields `vscode://vscode-remote/ssh-remote+<authority>/workspace?windowId=_blank`.
  const url = `vscode://vscode-remote/ssh-remote+${encodedAuthority}${encodedPath}?windowId=_blank`
  return { url, warning }
}

/**
 * Launches the `vscode://` protocol via a hidden anchor click so the active
 * WebSocket terminal stays intact. Because browsers cannot query protocol
 * handlers directly, falls back to a toast with the official download link if
 * the page remains focused and visible after 1.5s.
 */
export function openInVSCode(host: HostProfile, absPath: string, notify: NotifyFn): string {
  const { url, warning } = vscodeRemoteSSHURL(host, absPath)
  if (!url) {
    if (warning) notify(warning)
    return ''
  }
  const anchor = document.createElement('a')
  anchor.href = url
  anchor.style.display = 'none'
  document.body.append(anchor)
  anchor.click()
  anchor.remove()

  let handedOff = false
  let warned = false
  const cleanup = () => {
    window.clearTimeout(timer)
    window.removeEventListener('blur', onBlur)
    document.removeEventListener('visibilitychange', onVisibility)
  }
  const notifyWarningOnce = () => {
    if (warning && !warned) {
      warned = true
      notify(warning)
    }
  }
  const onBlur = () => {
    handedOff = true
    cleanup()
    notifyWarningOnce()
  }
  const onVisibility = () => {
    if (document.visibilityState === 'hidden') {
      handedOff = true
      cleanup()
      notifyWarningOnce()
    }
  }
  const timer = window.setTimeout(() => {
    cleanup()
    if (!handedOff && document.hasFocus()) {
      notify(
        warning
          ? `未检测到 VS Code 唤起（如未安装可前往官网下载；${warning}）`
          : '未检测到 VS Code 唤起，如本机尚未安装可前往官网下载。',
        { label: '下载 VS Code', href: VSCODE_DOWNLOAD_URL },
      )
    } else {
      notifyWarningOnce()
    }
  }, 1500)
  window.addEventListener('blur', onBlur)
  document.addEventListener('visibilitychange', onVisibility)
  return url
}
