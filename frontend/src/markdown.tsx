import {ReactNode} from 'react'

// Minimal, dependency-free Markdown renderer — enough for the bundled manual:
// headings, bold, inline code, links, ordered/unordered lists, GFM tables,
// blockquotes, fenced code blocks and horizontal rules.

let keySeq = 0
const k = () => `md${keySeq++}`

// Inline: **bold**, `code`, [text](url). Processed in that precedence order.
function inline(text: string): ReactNode[] {
  const out: ReactNode[] = []
  // Split on the three inline tokens, keeping delimiters via capture groups.
  const re = /(\*\*[^*]+\*\*|`[^`]+`|\[[^\]]+\]\([^)]+\))/g
  let last = 0
  let m: RegExpExecArray | null
  while ((m = re.exec(text)) !== null) {
    if (m.index > last) out.push(text.slice(last, m.index))
    const tok = m[0]
    if (tok.startsWith('**')) out.push(<b key={k()}>{tok.slice(2, -2)}</b>)
    else if (tok.startsWith('`')) out.push(<code key={k()}>{tok.slice(1, -1)}</code>)
    else {
      const mm = /\[([^\]]+)\]\(([^)]+)\)/.exec(tok)!
      out.push(<a key={k()} href={mm[2]}>{mm[1]}</a>)
    }
    last = m.index + tok.length
  }
  if (last < text.length) out.push(text.slice(last))
  return out
}

function splitRow(line: string): string[] {
  return line.replace(/^\|/, '').replace(/\|$/, '').split('|').map(c => c.trim())
}

export function Markdown({text}: {text: string}): JSX.Element {
  keySeq = 0
  const lines = text.replace(/\r\n/g, '\n').split('\n')
  const blocks: ReactNode[] = []
  let i = 0

  while (i < lines.length) {
    const line = lines[i]

    // fenced code block
    if (line.trim().startsWith('```')) {
      const buf: string[] = []
      i++
      while (i < lines.length && !lines[i].trim().startsWith('```')) { buf.push(lines[i]); i++ }
      i++ // closing fence
      blocks.push(<pre key={k()}><code>{buf.join('\n')}</code></pre>)
      continue
    }

    // horizontal rule
    if (/^---+$/.test(line.trim())) { blocks.push(<hr key={k()}/>); i++; continue }

    // headings
    const h = /^(#{1,6})\s+(.*)$/.exec(line)
    if (h) {
      const lvl = h[1].length
      const content = inline(h[2])
      const tag = `h${Math.min(lvl, 3)}`
      blocks.push(tag === 'h1' ? <h1 key={k()}>{content}</h1>
        : tag === 'h2' ? <h2 key={k()}>{content}</h2>
          : <h3 key={k()}>{content}</h3>)
      i++; continue
    }

    // table: header row followed by a |---|---| separator
    if (line.trim().startsWith('|') && i + 1 < lines.length && /^\s*\|?[\s:|-]+\|?\s*$/.test(lines[i + 1]) && lines[i + 1].includes('-')) {
      const header = splitRow(line)
      i += 2 // skip header + separator
      const rows: string[][] = []
      while (i < lines.length && lines[i].trim().startsWith('|')) { rows.push(splitRow(lines[i])); i++ }
      blocks.push(
        <table key={k()}>
          <thead><tr>{header.map(c => <th key={k()}>{inline(c)}</th>)}</tr></thead>
          <tbody>{rows.map(r => <tr key={k()}>{r.map(c => <td key={k()}>{inline(c)}</td>)}</tr>)}</tbody>
        </table>
      )
      continue
    }

    // blockquote
    if (line.trim().startsWith('>')) {
      const buf: string[] = []
      while (i < lines.length && lines[i].trim().startsWith('>')) {
        buf.push(lines[i].trim().replace(/^>\s?/, '')); i++
      }
      blocks.push(<blockquote key={k()}>{buf.map(b => <p key={k()}>{inline(b)}</p>)}</blockquote>)
      continue
    }

    // unordered list
    if (/^\s*[-*]\s+/.test(line)) {
      const items: string[] = []
      while (i < lines.length && /^\s*[-*]\s+/.test(lines[i])) { items.push(lines[i].replace(/^\s*[-*]\s+/, '')); i++ }
      blocks.push(<ul key={k()}>{items.map(it => <li key={k()}>{inline(it)}</li>)}</ul>)
      continue
    }

    // ordered list
    if (/^\s*\d+\.\s+/.test(line)) {
      const items: string[] = []
      while (i < lines.length && /^\s*\d+\.\s+/.test(lines[i])) { items.push(lines[i].replace(/^\s*\d+\.\s+/, '')); i++ }
      blocks.push(<ol key={k()}>{items.map(it => <li key={k()}>{inline(it)}</li>)}</ol>)
      continue
    }

    // blank line
    if (line.trim() === '') { i++; continue }

    // paragraph (consume consecutive plain lines)
    const buf: string[] = []
    while (i < lines.length && lines[i].trim() !== ''
      && !/^(#{1,6})\s/.test(lines[i]) && !lines[i].trim().startsWith('```')
      && !lines[i].trim().startsWith('>') && !/^\s*[-*]\s+/.test(lines[i])
      && !/^\s*\d+\.\s+/.test(lines[i]) && !lines[i].trim().startsWith('|')
      && !/^---+$/.test(lines[i].trim())) {
      buf.push(lines[i]); i++
    }
    blocks.push(<p key={k()}>{inline(buf.join(' '))}</p>)
  }

  return <>{blocks}</>
}
