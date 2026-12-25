import { describe, expect, it } from 'vitest'
import { parseHostKeyChanged } from './host-key-changed'

describe('parseHostKeyChanged', () => {
  it('extracts structured host_key_changed details including IPv6 addresses', () => {
    expect(
      parseHostKeyChanged({
        code: 'host_key_changed',
        message: '主机密钥已变化',
        details: {
          address: '[::1]:2222',
          previousFingerprint: 'SHA256:old',
          fingerprint: 'SHA256:new',
        },
      }),
    ).toEqual({
      code: 'host_key_changed',
      message: '主机密钥已变化',
      address: '[::1]:2222',
      previousFingerprint: 'SHA256:old',
      fingerprint: 'SHA256:new',
    })
  })

  it('uses fallback message when error.message is blank', () => {
    const parsed = parseHostKeyChanged({
      code: 'host_key_changed',
      message: '   ',
      details: {
        address: 'server.example:22',
        previousFingerprint: 'SHA256:old',
        fingerprint: 'SHA256:new',
      },
    })
    expect(parsed?.address).toBe('server.example:22')
    expect(parsed?.message.length).toBeGreaterThan(0)
  })

  it('returns null for other codes, missing details, or blank address', () => {
    expect(parseHostKeyChanged(undefined)).toBeNull()
    expect(parseHostKeyChanged(null)).toBeNull()
    expect(
      parseHostKeyChanged({
        code: 'password_required',
        message: '需要密码',
        details: { address: 'a:22' },
      }),
    ).toBeNull()
    expect(
      parseHostKeyChanged({
        code: 'host_key_changed',
        message: 'mid-session change',
      }),
    ).toBeNull()
    expect(
      parseHostKeyChanged({
        code: 'host_key_changed',
        message: 'blank address',
        details: { address: '   ', previousFingerprint: 'SHA256:old', fingerprint: 'SHA256:new' },
      }),
    ).toBeNull()
  })
})
