import { describe, expect, it } from 'vitest'
import {
  detectBufferLinks,
  extractPathMatches,
  parseFileOsc8,
  type BufferLineLike,
} from './terminal-paths'

function makeLine(text: string, isWrapped = false): BufferLineLike {
  const cells: { ch: string; width: number }[] = []
  for (const ch of text) {
    const code = ch.codePointAt(0) ?? 0
    const width = code >= 0x2e80 && code <= 0x9fff ? 2 : 1
    cells.push({ ch, width })
    if (width === 2) cells.push({ ch: '', width: 0 })
  }
  return {
    isWrapped,
    length: cells.length,
    translateToString: () => text.trimEnd(),
    getCell: (x: number) => {
      const cell = cells[x]
      if (!cell) return undefined
      return { getChars: () => cell.ch, getWidth: () => cell.width }
    },
  }
}

describe('terminal path extraction', () => {
  it('extracts paths surrounded by Chinese text and punctuation', () => {
    const line =
      '已按 /mnt/cpfs/xiedong_fileset/claim_step/skills/cross-ai-dev-review/SKILL.md 启动第 1 轮评审。'
    const matches = extractPathMatches(line)
    expect(matches).toHaveLength(1)
    expect(matches[0].path).toBe(
      '/mnt/cpfs/xiedong_fileset/claim_step/skills/cross-ai-dev-review/SKILL.md',
    )
  })

  it('builds hard-wrap continuation alt for split filename extensions', () => {
    const line = '送审单写在仓库外的 /tmp/cross-ai-review/vanblog-html-dark-inject/handoff-r1.'
    const next = 'md，严禁评审侧改文件或动 Git 状态。'
    const matches = extractPathMatches(line, next)
    expect(matches).toHaveLength(1)
    expect(matches[0].path).toBe('/tmp/cross-ai-review/vanblog-html-dark-inject/handoff-r1.')
    expect(matches[0].alt).toBe('/tmp/cross-ai-review/vanblog-html-dark-inject/handoff-r1.md')
  })

  it('supports home-relative, relative, and line:col suffixes while ignoring URLs', () => {
    const line =
      '见 ~/docs/note.md，./app.conf:42:5，以及 https://example.com/foo/bar 和 /etc/hosts.'
    const matches = extractPathMatches(line)
    expect(matches.map((m) => ({ path: m.path, line: m.line, col: m.col }))).toEqual([
      { path: '~/docs/note.md', line: undefined, col: undefined },
      { path: './app.conf', line: 42, col: 5 },
      { path: '/etc/hosts', line: undefined, col: undefined },
    ])
  })

  it('maps wide CJK cells and soft-wrapped lines to exact 1-indexed ranges', () => {
    const lines = [
      makeLine('已按 /tmp/foo-long-name/', false),
      makeLine('report.md 启动', true),
    ]
    const links = detectBufferLinks((i) => lines[i], lines.length, 1)
    expect(links).toHaveLength(1)
    expect(links[0].path).toBe('/tmp/foo-long-name/report.md')
    // "已"(2) + "按"(2) + " "(1) => '/' starts at 1-indexed cell 6.
    expect(links[0].range.start).toEqual({ x: 6, y: 1 })
    expect(links[0].range.end).toEqual({ x: 9, y: 2 })
  })

  it('extracts paths glued to CJK text and sentence dots without breaking relative paths', () => {
    const exact =
      '让codex gpt 6.3 max评审一下代码./mnt/cpfs/xiedong_fileset/claim_step/skills/cross-ai-dev-review/SKILL.md。'
    const exactMatches = extractPathMatches(exact)
    expect(exactMatches).toHaveLength(1)
    expect(exactMatches[0].raw).toBe(
      '/mnt/cpfs/xiedong_fileset/claim_step/skills/cross-ai-dev-review/SKILL.md',
    )
    // alt is tried first by the backend and shown in tooltips; path is fallback.
    expect(exactMatches[0].alt).toBe(
      '/mnt/cpfs/xiedong_fileset/claim_step/skills/cross-ai-dev-review/SKILL.md',
    )
    expect(exactMatches[0].path).toBe(
      './mnt/cpfs/xiedong_fileset/claim_step/skills/cross-ai-dev-review/SKILL.md',
    )

    const cjkGlued = '查看/tmp/a/b.md，看~/notes/todo.md，编辑./app.conf，运行./scripts/run.sh'
    const gluedMatches = extractPathMatches(cjkGlued)
    expect(gluedMatches.map((m) => ({ raw: m.raw, alt: m.alt, path: m.path }))).toEqual([
      { raw: '/tmp/a/b.md', alt: undefined, path: '/tmp/a/b.md' },
      { raw: '~/notes/todo.md', alt: undefined, path: '~/notes/todo.md' },
      { raw: './app.conf', alt: undefined, path: './app.conf' },
      { raw: './scripts/run.sh', alt: './scripts/run.sh', path: '/scripts/run.sh' },
    ])

    const asciiDot = 'done./tmp/report.md:42:3 and note.../etc/hosts.'
    const asciiMatches = extractPathMatches(asciiDot)
    expect(
      asciiMatches.map((m) => ({ raw: m.raw, alt: m.alt, path: m.path, line: m.line, col: m.col })),
    ).toEqual([
      {
        raw: '/tmp/report.md:42:3',
        alt: '/tmp/report.md',
        path: './tmp/report.md',
        line: 42,
        col: 3,
      },
      { raw: '/etc/hosts', alt: undefined, path: '/etc/hosts', line: undefined, col: undefined },
    ])
  })

  it('avoids false positives on domains, ratios, URLs, and nested relative segments', () => {
    const line =
      'github.com/xxddccaa/ssh-workbench https://example.com/a/b 12/23 1./2 foo/bar/../baz foo/bar/./baz'
    expect(extractPathMatches(line)).toEqual([])
  })

  it('aligns cell columns accurately for CJK text glued with a dot before an absolute path', () => {
    const lines = [makeLine('代码./mnt/a/SKILL.md。')]
    const links = detectBufferLinks((i) => lines[i], lines.length, 1)
    expect(links).toHaveLength(1)
    expect(links[0].alt).toBe('/mnt/a/SKILL.md')
    // "代"(2) + "码"(2) + "."(1) => '/' starts at 1-indexed cell 6.
    expect(links[0].range.start).toEqual({ x: 6, y: 1 })
    expect(links[0].range.end).toEqual({ x: 20, y: 1 })
  })

  it('skips excessively long lines to avoid hover stalls on dense log blobs', () => {
    const huge = `${'x'.repeat(4200)} /etc/hosts`
    expect(extractPathMatches(huge)).toEqual([])
    const lines = [makeLine(huge)]
    expect(detectBufferLinks((i) => lines[i], lines.length, 1)).toEqual([])
  })

  it('parses file:// OSC 8 URIs safely', () => {
    expect(parseFileOsc8('file:///tmp/a%20b/test.md')).toEqual({
      path: '/tmp/a b/test.md',
      line: undefined,
      col: undefined,
    })
    expect(parseFileOsc8('https://example.com/foo')).toBeNull()
  })
})
