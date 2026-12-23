import { Fragment, type ReactNode } from 'react'

function safeHttpURL(raw: string): string | null {
  try {
    const parsed = new URL(raw)
    if (parsed.protocol === 'http:' || parsed.protocol === 'https:') return parsed.href
    return null
  } catch {
    return null
  }
}

/**
 * Renders inline Markdown into React nodes without dangerouslySetInnerHTML.
 * Only http/https links are clickable; raw HTML is rendered as literal text.
 */
function renderInline(text: string, keyPrefix: string): ReactNode[] {
  const nodes: ReactNode[] = []
  const pattern =
    /(`[^`]+`|\*\*[^*]+\*\*|~~[^~]+~~|\*[^*\n]+\*|\[[^\]]+\]\([^)\s]+\))/g
  let lastIndex = 0
  let match: RegExpExecArray | null
  let token = 0
  while ((match = pattern.exec(text)) !== null) {
    if (match.index > lastIndex) {
      nodes.push(text.slice(lastIndex, match.index))
    }
    const raw = match[0]
    const key = `${keyPrefix}-${token++}`
    if (raw.startsWith('`') && raw.endsWith('`')) {
      nodes.push(
        <code key={key} className="md-inline-code">
          {raw.slice(1, -1)}
        </code>,
      )
    } else if (raw.startsWith('**') && raw.endsWith('**')) {
      nodes.push(<strong key={key}>{renderInline(raw.slice(2, -2), key)}</strong>)
    } else if (raw.startsWith('~~') && raw.endsWith('~~')) {
      nodes.push(<del key={key}>{renderInline(raw.slice(2, -2), key)}</del>)
    } else if (raw.startsWith('*') && raw.endsWith('*')) {
      nodes.push(<em key={key}>{renderInline(raw.slice(1, -1), key)}</em>)
    } else if (raw.startsWith('[')) {
      const split = raw.indexOf('](')
      const label = raw.slice(1, split)
      const href = safeHttpURL(raw.slice(split + 2, -1))
      if (href) {
        nodes.push(
          <a key={key} href={href} target="_blank" rel="noopener noreferrer">
            {label}
          </a>,
        )
      } else {
        nodes.push(raw)
      }
    } else {
      nodes.push(raw)
    }
    lastIndex = match.index + raw.length
  }
  if (lastIndex < text.length) nodes.push(text.slice(lastIndex))
  return nodes
}

function splitTableRow(line: string): string[] {
  return line
    .trim()
    .replace(/^\|/, '')
    .replace(/\|$/, '')
    .split('|')
    .map((cell) => cell.trim())
}

function isTableSeparator(line: string): boolean {
  const trimmed = line.trim()
  if (!trimmed.includes('-')) return false
  return /^\|?[\s:|-]+\|?$/.test(trimmed)
}

/**
 * Lightweight, zero-XSS Markdown renderer for Quick Peek previews.
 */
export function MarkdownView({ content }: { content: string }) {
  const lines = content.split('\n')
  const blocks: ReactNode[] = []
  let i = 0
  let key = 0

  while (i < lines.length) {
    const line = lines[i]
    const trimmed = line.trim()

    if (!trimmed) {
      i++
      continue
    }

    // Fenced code block.
    const fence = trimmed.match(/^(`{3,}|~{3,})(.*)$/)
    if (fence) {
      const marker = fence[1][0]
      const minLen = fence[1].length
      const lang = fence[2].trim()
      const codeLines: string[] = []
      i++
      while (i < lines.length) {
        const close = lines[i].trim()
        if (
          close.length >= minLen &&
          close.split('').every((ch) => ch === marker)
        ) {
          i++
          break
        }
        codeLines.push(lines[i])
        i++
      }
      blocks.push(
        <div key={key++} className="md-code-block">
          {lang && <div className="md-code-lang">{lang}</div>}
          <pre>
            <code>{codeLines.join('\n')}</code>
          </pre>
        </div>,
      )
      continue
    }

    // Horizontal rule.
    if (/^(-{3,}|\*{3,}|_{3,})$/.test(trimmed)) {
      blocks.push(<hr key={key++} className="md-hr" />)
      i++
      continue
    }

    // ATX heading.
    const heading = line.match(/^(#{1,6})\s+(.*)$/)
    if (heading) {
      const level = heading[1].length
      const body = renderInline(heading[2].trim(), `h${key}`)
      const id = key++
      if (level === 1) blocks.push(<h1 key={id}>{body}</h1>)
      else if (level === 2) blocks.push(<h2 key={id}>{body}</h2>)
      else if (level === 3) blocks.push(<h3 key={id}>{body}</h3>)
      else if (level === 4) blocks.push(<h4 key={id}>{body}</h4>)
      else if (level === 5) blocks.push(<h5 key={id}>{body}</h5>)
      else blocks.push(<h6 key={id}>{body}</h6>)
      i++
      continue
    }

    // GFM table.
    if (
      trimmed.includes('|') &&
      i + 1 < lines.length &&
      isTableSeparator(lines[i + 1])
    ) {
      const headers = splitTableRow(line)
      i += 2
      const rows: string[][] = []
      while (i < lines.length && lines[i].trim().includes('|')) {
        rows.push(splitTableRow(lines[i]))
        i++
      }
      const id = key++
      blocks.push(
        <div key={id} className="md-table-wrap">
          <table className="md-table">
            <thead>
              <tr>
                {headers.map((cell, col) => (
                  <th key={col}>{renderInline(cell, `th${id}-${col}`)}</th>
                ))}
              </tr>
            </thead>
            <tbody>
              {rows.map((row, rowIdx) => (
                <tr key={rowIdx}>
                  {headers.map((_, col) => (
                    <td key={col}>{renderInline(row[col] ?? '', `td${id}-${rowIdx}-${col}`)}</td>
                  ))}
                </tr>
              ))}
            </tbody>
          </table>
        </div>,
      )
      continue
    }

    // Blockquote.
    if (/^\s*>/.test(line)) {
      const quoteLines: string[] = []
      while (i < lines.length && /^\s*>/.test(lines[i])) {
        quoteLines.push(lines[i].replace(/^\s*>\s?/, ''))
        i++
      }
      const id = key++
      blocks.push(
        <blockquote key={id} className="md-quote">
          <MarkdownView content={quoteLines.join('\n')} />
        </blockquote>,
      )
      continue
    }

    // Unordered list.
    if (/^\s*[-*+•]\s+/.test(line)) {
      const items: string[] = []
      while (i < lines.length && /^\s*[-*+•]\s+/.test(lines[i])) {
        items.push(lines[i].replace(/^\s*[-*+•]\s+/, ''))
        i++
      }
      const id = key++
      blocks.push(
        <ul key={id} className="md-list">
          {items.map((item, idx) => (
            <li key={idx}>{renderInline(item, `ul${id}-${idx}`)}</li>
          ))}
        </ul>,
      )
      continue
    }

    // Ordered list.
    if (/^\s*\d+[.)]\s+/.test(line)) {
      const items: string[] = []
      while (i < lines.length && /^\s*\d+[.)]\s+/.test(lines[i])) {
        items.push(lines[i].replace(/^\s*\d+[.)]\s+/, ''))
        i++
      }
      const id = key++
      blocks.push(
        <ol key={id} className="md-list ordered">
          {items.map((item, idx) => (
            <li key={idx}>{renderInline(item, `ol${id}-${idx}`)}</li>
          ))}
        </ol>,
      )
      continue
    }

    // Paragraph.
    const paraLines: string[] = []
    while (
      i < lines.length &&
      lines[i].trim() !== '' &&
      !/^(#{1,6}\s|```|~~~|\s*>|\s*[-*+•]\s+|\s*\d+[.)]\s+|(-{3,}|\*{3,}|_{3,})$)/.test(lines[i])
    ) {
      paraLines.push(lines[i])
      i++
    }
    const id = key++
    blocks.push(
      <p key={id} className="md-paragraph">
        {paraLines.map((part, idx) => (
          <Fragment key={idx}>
            {idx > 0 && <br />}
            {renderInline(part, `p${id}-${idx}`)}
          </Fragment>
        ))}
      </p>,
    )
  }

  return <div className="md-view">{blocks}</div>
}
