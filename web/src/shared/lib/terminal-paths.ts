export interface PathTarget {
  path: string
  alt?: string
  line?: number
  col?: number
}

export interface PathMatch extends PathTarget {
  start: number
  end: number
  raw: string
}

export interface BufferLineLike {
  readonly isWrapped: boolean
  readonly length: number
  translateToString(trimRight?: boolean, startColumn?: number, endColumn?: number): string
  getCell(x: number): { getChars(): string; getWidth(): number } | undefined
}

export interface BufferRange {
  start: { x: number; y: number }
  end: { x: number; y: number }
}

export interface DetectedLink extends PathTarget {
  range: BufferRange
  raw: string
}

const TRAILING_PUNCTUATION = new Set([
  '，',
  '。',
  '；',
  '：',
  '、',
  '！',
  '？',
  '）',
  '》',
  '」',
  '』',
  '】',
  '’',
  '”',
  ',',
  ';',
  '!',
  '?',
  ')',
  ']',
  '}',
  '>',
  '"',
  "'",
  '`',
])

const CJK_CHAR =
  /[\u2e80-\u9fff\uf900-\ufaff\u3000-\u303f\uff00-\uffef\u3040-\u30ff\uac00-\ud7af]/
const CJK_CLASS =
  '\\u2e80-\\u9fff\\uf900-\\ufaff\\u3000-\\u303f\\uff00-\\uffef\\u3040-\\u30ff\\uac00-\\ud7af'
const PREFIX_DELIM = `(?:^|[\\s"'\`“‘（([{,;:=·•—–，。；：、！？《「『【${CJK_CLASS}])`
const PATH_BODY = "[^\\s\"'`“”’‘<>()[\\]{}|，。；：、！？）》」』】]+"

// Branch 1 matches absolute (/...), home-relative (~/...), or explicit relative
// (./..., ../...) paths after start-of-line, whitespace, common delimiters, or
// CJK/fullwidth text.
// Branch 2 catches sentence-separator dots glued directly before a path
// (e.g. "done./tmp/a.md" or "note.../tmp/a.md") without breaking "a/b", URLs,
// or "foo/bar/../baz".
const PATH_PATTERN = new RegExp(
  `(${PREFIX_DELIM})((?:~\\/|\\.\\.?\\/|\\/)${PATH_BODY})|(\\.+)(\\/${PATH_BODY})`,
  'g',
)

// Common Unix/macOS top-level directories used to disambiguate glued "代码./mnt/..."
// (intended as absolute "/mnt/...") from glued "请运行./scripts/run.sh" (relative).
const COMMON_ROOT_DIRS = new Set([
  'tmp',
  'mnt',
  'home',
  'Users',
  'var',
  'etc',
  'opt',
  'usr',
  'root',
  'proc',
  'sys',
  'dev',
  'run',
  'srv',
  'data',
  'workspace',
  'workspaces',
  'Volumes',
  'Applications',
  'Library',
  'private',
  'System',
  'boot',
  'media',
  'nix',
  'snap',
  'storage',
  'cpfs',
  'oss',
  'nfs',
  'nas',
  'share',
  'shared',
  'bin',
  'sbin',
  'lib',
  'lib64',
])

const URL_SCHEME_BEFORE = /[a-zA-Z][a-zA-Z0-9+.-]*:\/$/
const NEXT_LINE_SUFFIX = /^([A-Za-z0-9._-]{1,24})/
const DOT_BRANCH_SKIP_BEFORE = new Set(['/', '\\', '.', '~', '^', '$'])
const MAX_JOINED_LINK_CHARS = 4096

let lastScanCache: { joined: string; nextLine: string; matches: PathMatch[] } | null = null

function firstPathSegment(absPath: string): string {
  const rest = absPath.slice(1)
  const slash = rest.indexOf('/')
  return slash === -1 ? rest : rest.slice(0, slash)
}

function hasMultipleSegments(absPath: string): boolean {
  return absPath.indexOf('/', 1) > 0
}

function hasExtension(absPath: string): boolean {
  return /\.[^/.]+$/.test(absPath)
}

function isGluedAbsoluteLikely(absPath: string): boolean {
  return COMMON_ROOT_DIRS.has(firstPathSegment(absPath))
}

function isDotSlashCandidatePlausible(absPath: string): boolean {
  return isGluedAbsoluteLikely(absPath) || hasMultipleSegments(absPath) || hasExtension(absPath)
}

function stripTrailing(raw: string): string {
  let end = raw.length
  while (end > 1) {
    const ch = raw[end - 1]
    if (TRAILING_PUNCTUATION.has(ch)) {
      end--
      continue
    }
    // Strip trailing sentence colon or full-width punctuation, but keep single
    // trailing dot only when it might be a hard-wrapped filename like "handoff-r1.".
    if (ch === ':' && !/^\d+$/.test(raw.slice(0, end - 1).split(':').at(-1) ?? '')) {
      end--
      continue
    }
    break
  }
  return raw.slice(0, end)
}

export function splitPathAndLocation(raw: string): PathTarget {
  const match = raw.match(/^(.*?):(\d+)(?::(\d+))?$/)
  if (match && match[1]) {
    const line = Number(match[2])
    const col = match[3] ? Number(match[3]) : undefined
    if (Number.isInteger(line) && line >= 1 && line <= 1_000_000) {
      return { path: match[1], line, col: col && col >= 1 ? col : undefined }
    }
  }
  return { path: raw }
}

function isPlausiblePath(candidate: string): boolean {
  if (!candidate || candidate.length > 2048) return false
  if (candidate === '/' || candidate === '//' || candidate === './' || candidate === '../')
    return false
  if (candidate.startsWith('//')) return false
  // Ignore pure regex/comment markers like /* or /**.
  if (candidate.startsWith('/*')) return false
  return true
}

/**
 * Extracts clickable POSIX/home/relative paths from a joined terminal line,
 * stripping surrounding Chinese and English punctuation and optionally building
 * a hard-wrap continuation candidate (`alt`) from the following row.
 */
export function extractPathMatches(text: string, nextLineText = ''): PathMatch[] {
  if (text.length === 0 || text.length > MAX_JOINED_LINK_CHARS) return []
  const matches: PathMatch[] = []
  PATH_PATTERN.lastIndex = 0
  let match: RegExpExecArray | null
  while ((match = PATH_PATTERN.exec(text)) !== null) {
    let start: number
    let body: string
    let prefix = ''
    let fallback: string | undefined

    if (match[2] !== undefined) {
      prefix = match[1] ?? ''
      start = match.index + prefix.length
      body = match[2]
    } else {
      const dotPrefix = match[3] ?? ''
      const slashBody = match[4] ?? ''
      const charBefore = match.index > 0 ? text[match.index - 1] : ''
      if (DOT_BRANCH_SKIP_BEFORE.has(charBefore)) continue
      if (dotPrefix === '..') {
        start = match.index
        body = dotPrefix + slashBody
      } else if (dotPrefix === '.') {
        const probe = splitPathAndLocation(stripTrailing(slashBody))
        if (!isPlausiblePath(probe.path) || !isDotSlashCandidatePlausible(probe.path)) continue
        start = match.index + 1
        body = slashBody
        fallback = '.' + probe.path
      } else {
        // Ellipsis like ".../etc/hosts".
        start = match.index + dotPrefix.length
        body = slashBody
      }
    }

    // Skip paths that are actually the tail of a URL like "https://foo/bar".
    const before = text.slice(Math.max(0, start - 20), start)
    if (URL_SCHEME_BEFORE.test(before) || before.endsWith('://') || before.endsWith(':/')) {
      continue
    }
    if (prefix === ':' && text[start - 2] === '/') continue

    // Disambiguate CJK text directly glued to "./..." (e.g. "代码./mnt/..." vs
    // "运行./scripts/run.sh").
    if (match[2] !== undefined && CJK_CHAR.test(prefix) && body.startsWith('./')) {
      const absBody = body.slice(1)
      const absProbe = splitPathAndLocation(stripTrailing(absBody))
      if (isPlausiblePath(absProbe.path)) {
        if (isGluedAbsoluteLikely(absProbe.path)) {
          start += 1
          body = absBody
          fallback = '.' + absProbe.path
        } else if (hasMultipleSegments(absProbe.path)) {
          fallback = absProbe.path
        }
      }
    }

    const stripped = stripTrailing(body)
    if (!stripped) continue
    const { path, line, col } = splitPathAndLocation(stripped)
    if (!isPlausiblePath(path)) continue
    let cleanPath = path
    let cleanFallback = fallback
    let end = start + stripped.length
    // If a plain file path ends with a single ASCII period right in the middle
    // of a sentence (e.g. "查看 /etc/hosts."), strip the period unless the next
    // line continues the filename (e.g. "handoff-r1.\nmd").
    let alt: string | undefined
    const nearLineEnd = end >= text.trimEnd().length
    let wrapped = false
    if (nearLineEnd && nextLineText && /[.\-_/]$/.test(cleanPath)) {
      const trimmedNext = nextLineText.trimStart()
      const suffixMatch = NEXT_LINE_SUFFIX.exec(trimmedNext)
      if (suffixMatch) {
        const candidateSuffix = suffixMatch[1]
        const combined = splitPathAndLocation(cleanPath + candidateSuffix)
        if (isPlausiblePath(combined.path)) {
          alt = combined.path
          wrapped = true
        }
      }
    }
    if (!wrapped && cleanPath.endsWith('.') && cleanPath !== './' && cleanPath !== '../') {
      // Drop sentence-ending ASCII period when not wrapped across lines.
      cleanPath = cleanPath.replace(/\.+$/, '')
      if (cleanFallback) cleanFallback = cleanFallback.replace(/\.+$/, '')
      end = start + cleanPath.length
      if (!isPlausiblePath(cleanPath)) continue
    }
    // Backend tries `alt` first and `path` second; tooltips and the modal also
    // display `alt ?? path`, so store the preferred candidate in `alt` and the
    // secondary candidate in `path`.
    if (!wrapped && cleanFallback && cleanFallback !== cleanPath) {
      matches.push({
        start,
        end,
        raw: text.slice(start, end),
        path: cleanFallback,
        alt: cleanPath,
        line,
        col,
      })
      continue
    }
    matches.push({ start, end, raw: text.slice(start, end), path: cleanPath, alt, line, col })
  }
  return matches
}

/** Parses OSC 8 `file://` hyperlinks into a path target safely. */
export function parseFileOsc8(value: string): PathTarget | null {
  try {
    const parsed = new URL(value)
    if (parsed.protocol !== 'file:') return null
    const decoded = decodeURIComponent(parsed.pathname)
    if (!decoded.startsWith('/') || decoded.includes('\0') || decoded.length > 4096) return null
    return splitPathAndLocation(decoded)
  } catch {
    return null
  }
}

interface CharCoord {
  y: number
  startX: number
  endX: number
}

/**
 * Finds clickable path links intersecting `bufferLineNumber` (1-indexed),
 * joining soft-wrapped rows and mapping UTF-16 string indices to exact
 * xterm.js cell columns (accounting for wide CJK characters).
 */
export function detectBufferLinks(
  getLine: (zeroBasedIndex: number) => BufferLineLike | undefined,
  lineCount: number,
  bufferLineNumber: number,
): DetectedLink[] {
  const index = bufferLineNumber - 1
  if (index < 0 || index >= lineCount) return []
  const current = getLine(index)
  if (!current) return []

  let first = index
  while (first > 0 && getLine(first)?.isWrapped && index - first < 16) {
    first--
  }
  let last = index
  while (last + 1 < lineCount && getLine(last + 1)?.isWrapped && last - index < 16) {
    last++
  }

  let joined = ''
  const coords: CharCoord[] = []
  for (let row = first; row <= last; row++) {
    const line = getLine(row)
    if (!line) break
    const isLast = row === last
    let rowLimit = line.length
    if (isLast) {
      while (rowLimit > 0) {
        const cell = line.getCell(rowLimit - 1)
        const ch = cell?.getChars() ?? ''
        if (ch !== '' && ch !== ' ') break
        rowLimit--
      }
    }
    for (let col = 0; col < rowLimit; col++) {
      const cell = line.getCell(col)
      if (!cell) continue
      const width = cell.getWidth()
      if (width === 0) continue
      const chars = cell.getChars() || ' '
      if (joined.length + chars.length > MAX_JOINED_LINK_CHARS) return []
      const startX = col + 1
      const endX = col + Math.max(1, width)
      for (let i = 0; i < chars.length; i++) {
        coords.push({ y: row + 1, startX, endX })
      }
      joined += chars
    }
  }

  if (joined.length === 0 || !joined.includes('/')) return []
  const nextLine = last + 1 < lineCount ? (getLine(last + 1)?.translateToString(true) ?? '') : ''
  let matches: PathMatch[]
  if (
    lastScanCache &&
    lastScanCache.joined === joined &&
    lastScanCache.nextLine === nextLine
  ) {
    matches = lastScanCache.matches
  } else {
    matches = extractPathMatches(joined, nextLine)
    lastScanCache = { joined, nextLine, matches }
  }
  const links: DetectedLink[] = []
  for (const match of matches) {
    if (match.start < 0 || match.end <= match.start || match.end > coords.length) continue
    const startCoord = coords[match.start]
    const endCoord = coords[match.end - 1]
    if (!startCoord || !endCoord) continue
    if (bufferLineNumber < startCoord.y || bufferLineNumber > endCoord.y) continue
    links.push({
      path: match.path,
      alt: match.alt,
      line: match.line,
      col: match.col,
      raw: match.raw,
      range: {
        start: { x: startCoord.startX, y: startCoord.y },
        end: { x: endCoord.endX, y: endCoord.y },
      },
    })
  }
  return links
}
