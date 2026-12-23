import { describe, expect, it } from 'vitest'
import type { HostProfile } from '../api/types'
import { formatInsertedPath, VSCODE_DOWNLOAD_URL, vscodeRemoteSSHURL } from './remote-path'

function makeHost(overrides: Partial<HostProfile>): HostProfile {
  const now = new Date(0).toISOString()
  return {
    id: 'h1',
    name: 'dev',
    hostname: '10.0.0.2',
    port: 22,
    username: 'ops',
    authMode: 'auto',
    group: '默认',
    color: 'teal',
    favorite: false,
    production: false,
    createdAt: now,
    updatedAt: now,
    ...overrides,
  }
}

describe('remote path helpers', () => {
  it('formats plain absolute paths with one leading and one trailing space', () => {
    expect(formatInsertedPath('/mnt/cpfs/proj/SKILL.md')).toBe(' /mnt/cpfs/proj/SKILL.md ')
    expect(formatInsertedPath('/')).toBe(' / ')
    expect(formatInsertedPath('/tmp/中文 目录/note.md\r\n\x1b[31m')).toBe(
      ' /tmp/中文 目录/note.md[31m ',
    )
    expect(formatInsertedPath('   ')).toBe('')
  })

  it('builds VS Code Remote-SSH URIs for ssh-config aliases and manual hosts', () => {
    const aliasHost = makeHost({ id: 'sshcfg:gpu-box', name: 'gpu-box' })
    const aliasResult = vscodeRemoteSSHURL(aliasHost, '/mnt/cpfs/my proj/笔记?a#b')
    expect(aliasResult.warning).toBeUndefined()
    expect(aliasResult.url).toBe(
      'vscode://vscode-remote/ssh-remote+gpu-box/mnt/cpfs/my%20proj/%E7%AC%94%E8%AE%B0%3Fa%23b?windowId=_blank',
    )

    const manualHost = makeHost({
      id: 'saved-1',
      hostname: '[2001:db8::1]',
      port: 2222,
      username: 'alice',
    })
    const manualResult = vscodeRemoteSSHURL(manualHost, '/home/alice/app')
    expect(manualResult.warning).toBeTruthy()
    expect(manualResult.url).toBe(
      `vscode://vscode-remote/ssh-remote+${encodeURIComponent('alice@[2001:db8::1]:2222')}/home/alice/app?windowId=_blank`,
    )
    expect(vscodeRemoteSSHURL(makeHost({ hostname: '   ' }), '/tmp').url).toBe('')
    expect(VSCODE_DOWNLOAD_URL).toBe('https://code.visualstudio.com/download')
  })
})
