import { describe, expect, it } from 'vitest'
import {
  convertMixedToLF,
  isEditorContentDirty,
  normalizeLineEndingsForCompare,
} from './editor-utils'

describe('normalizeLineEndingsForCompare', () => {
  it('returns clean LF text as-is and normalizes CRLF', () => {
    const lf = 'line1\nline2\n'
    expect(normalizeLineEndingsForCompare(lf)).toBe(lf)
    expect(normalizeLineEndingsForCompare('a\r\nb\r\nc')).toBe('a\nb\nc')
    expect(normalizeLineEndingsForCompare('a\rb')).toBe('a\rb')
  })
})

describe('convertMixedToLF', () => {
  it('converts both CRLF and lone CR to LF without touching pure LF', () => {
    expect(convertMixedToLF('a\nb\n')).toBe('a\nb\n')
    expect(convertMixedToLF('a\r\nb\nc\r')).toBe('a\nb\nc\n')
    expect(convertMixedToLF('\r\n\r\n')).toBe('\n\n')
  })
})

describe('isEditorContentDirty', () => {
  it('tracks dirty state against a pre-normalized baseline', () => {
    const baseline = normalizeLineEndingsForCompare('alpha\r\nbeta\r\n')
    expect(isEditorContentDirty('alpha\nbeta\n', baseline, false)).toBe(false)
    expect(isEditorContentDirty('alpha\r\nbeta\r\n', baseline, false)).toBe(false)
    expect(isEditorContentDirty('alpha\ngamma\n', baseline, false)).toBe(true)
    expect(isEditorContentDirty('alpha\r\ngamma\r\n', baseline, false)).toBe(true)
  })

  it('marks explicit mixed-to-LF conversions dirty even before further edits', () => {
    const mixed = 'a\r\nb\nc\r'
    const converted = convertMixedToLF(mixed)
    const baseline = normalizeLineEndingsForCompare(converted)
    expect(isEditorContentDirty(converted, baseline, false)).toBe(false)
    expect(isEditorContentDirty(converted, baseline, true)).toBe(true)
  })
})
