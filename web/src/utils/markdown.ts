// markdown.ts — lightweight custom Markdown renderer (no external dep).
//
// Supports headings, bold/italic/bold-italic/strikethrough/inline-code,
// safe text colors (span/font/mark/ANSI SGR), links, autolinks, task file
// preview links, images, blockquotes, nested ul/ol, task lists, fenced code
// blocks, GFM & Unicode box tables, horizontal rules, and YAML frontmatter.
// Output is sanitized HTML (input is escaped first).

function esc(s: string): string {
  return s
    .replace(/&/g, '&amp;')
    .replace(/</g, '&lt;')
    .replace(/>/g, '&gt;')
    .replace(/"/g, '&quot;')
    .replace(/'/g, '&#39;')
}

// decodeEntities performs a single entity-decoding pass over already-escaped
// text so scheme checks see the value the browser will decode inside an
// attribute (e.g. "&amp;#58;" decodes to the literal "&#58;", not ":").
function decodeEntities(s: string): string {
  const map: Record<string, string> = { amp: '&', lt: '<', gt: '>', quot: '"', '#39': "'" }
  return s.replace(/&(amp|lt|gt|quot|#39);/g, (m, e) => map[e] ?? m)
}

const LINK_SCHEMES = new Set(['http:', 'https:', 'mailto:', 'tel:'])
const IMG_SCHEMES = new Set(['http:', 'https:'])

// stripUrlIgnorables removes characters the WHATWG URL parser discards before
// scheme resolution — ASCII C0 controls, DEL, and whitespace. Scheme checks
// must run on the stripped value or "\x01javascript:" slips through as a
// scheme-less relative URL that the browser then re-parses as javascript:.
function stripUrlIgnorables(s: string): string {
  return s.replace(/[\x00-\x20\x7F]/g, '')
}

// safeUrl returns the normalized URL when it is safe to emit, else null.
// Scheme-less URLs (relative paths, //host, #anchor) plus a whitelist of
// schemes are allowed; images additionally allow data:image/… sources.
// The returned value is entity-decoded and control-stripped; callers must
// re-escape it into the attribute so the emitted markup parses to the same
// URL the check validated.
function safeUrl(u: string, kind: 'link' | 'img'): string | null {
  const d = stripUrlIgnorables(decodeEntities(u))
  if (kind === 'img' && /^data:image\//i.test(d)) return d
  const m = d.match(/^([a-zA-Z][a-zA-Z0-9+.-]*):/)
  if (!m) return d
  return (kind === 'img' ? IMG_SCHEMES : LINK_SCHEMES).has(m[1].toLowerCase() + ':') ? d : null
}

const CSS_NAMED_COLORS = new Set([
  'aliceblue', 'antiquewhite', 'aqua', 'aquamarine', 'azure', 'beige', 'bisque', 'black',
  'blanchedalmond', 'blue', 'blueviolet', 'brown', 'burlywood', 'cadetblue', 'chartreuse',
  'chocolate', 'coral', 'cornflowerblue', 'cornsilk', 'crimson', 'cyan', 'darkblue',
  'darkcyan', 'darkgoldenrod', 'darkgray', 'darkgreen', 'darkgrey', 'darkkhaki',
  'darkmagenta', 'darkolivegreen', 'darkorange', 'darkorchid', 'darkred', 'darksalmon',
  'darkseagreen', 'darkslateblue', 'darkslategray', 'darkslategrey', 'darkturquoise',
  'darkviolet', 'deeppink', 'deepskyblue', 'dimgray', 'dimgrey', 'dodgerblue', 'firebrick',
  'floralwhite', 'forestgreen', 'fuchsia', 'gainsboro', 'ghostwhite', 'gold', 'goldenrod',
  'gray', 'green', 'greenyellow', 'grey', 'honeydew', 'hotpink', 'indianred', 'indigo',
  'ivory', 'khaki', 'lavender', 'lavenderblush', 'lawngreen', 'lemonchiffon', 'lightblue',
  'lightcoral', 'lightcyan', 'lightgoldenrodyellow', 'lightgray', 'lightgreen', 'lightgrey',
  'lightpink', 'lightsalmon', 'lightseagreen', 'lightskyblue', 'lightslategray',
  'lightslategrey', 'lightsteelblue', 'lightyellow', 'lime', 'limegreen', 'linen',
  'magenta', 'maroon', 'mediumaquamarine', 'mediumblue', 'mediumorchid', 'mediumpurple',
  'mediumseagreen', 'mediumslateblue', 'mediumspringgreen', 'mediumturquoise',
  'mediumvioletred', 'midnightblue', 'mintcream', 'mistyrose', 'moccasin', 'navajowhite',
  'navy', 'oldlace', 'olive', 'olivedrab', 'orange', 'orangered', 'orchid', 'palegoldenrod',
  'palegreen', 'paleturquoise', 'palevioletred', 'papayawhip', 'peachpuff', 'peru', 'pink',
  'plum', 'powderblue', 'purple', 'rebeccapurple', 'red', 'rosybrown', 'royalblue',
  'saddlebrown', 'salmon', 'sandybrown', 'seagreen', 'seashell', 'sienna', 'silver',
  'skyblue', 'slateblue', 'slategray', 'slategrey', 'snow', 'springgreen', 'steelblue',
  'tan', 'teal', 'thistle', 'tomato', 'turquoise', 'violet', 'wheat', 'white', 'whitesmoke',
  'yellow', 'yellowgreen',
])

const ANSI_STD_HEX = [
  '#000000', '#cd3131', '#0dbc79', '#e5e510',
  '#2472c8', '#bc3fbc', '#11a8cd', '#e5e5e5',
  '#666666', '#f14c4c', '#23d18b', '#f5f543',
  '#3b8eea', '#d670d6', '#29b8db', '#ffffff',
] as const

function ansi256Color(idx: number): string | null {
  if (!Number.isInteger(idx) || idx < 0 || idx > 255) return null
  if (idx < 16) return `var(--ansi-${idx}, ${ANSI_STD_HEX[idx]})`
  if (idx >= 232) {
    const v = 8 + (idx - 232) * 10
    return `rgb(${v}, ${v}, ${v})`
  }
  const n = idx - 16
  const steps = [0, 95, 135, 175, 215, 255]
  const r = steps[Math.floor(n / 36)]!
  const g = steps[Math.floor((n % 36) / 6)]!
  const b = steps[n % 6]!
  return `rgb(${r}, ${g}, ${b})`
}

function sanitizeCssColor(raw: string): string | null {
  const val = raw.trim()
  if (!val || val.length > 48 || /[;{}\\"'`\x00-\x1f\x7f]/.test(val)) return null
  if (/^#(?:[0-9a-f]{3}|[0-9a-f]{4}|[0-9a-f]{6}|[0-9a-f]{8})$/i.test(val)) return val
  const lower = val.toLowerCase()
  if (CSS_NAMED_COLORS.has(lower)) return lower
  const fn = /^(rgba?|hsla?)\(([^()]+)\)$/i.exec(val)
  if (!fn) return null
  const args = fn[2]!.trim()
  // Allow only numeric, percentage, angle unit, comma, slash, and whitespace tokens.
  if (!/^(?:\d+(?:\.\d+)?|\.\d+)(?:%|deg|rad|grad|turn)?(?:\s*(?:,|\/|\s)\s*(?:\d+(?:\.\d+)?|\.\d+)(?:%|deg|rad|grad|turn)?){2,3}$/i.test(args)) {
    return null
  }
  return `${fn[1]!.toLowerCase()}(${args.replace(/\s+/g, ' ')})`
}

function sanitizeColorStyle(rawStyle: string): string | null {
  const parts = rawStyle.split(';')
  const decls: string[] = []
  for (const part of parts) {
    const trimmed = part.trim()
    if (!trimmed) continue
    const colon = trimmed.indexOf(':')
    if (colon <= 0) return null
    const prop = trimmed.slice(0, colon).trim().toLowerCase()
    if (prop !== 'color' && prop !== 'background-color') return null
    const val = sanitizeCssColor(trimmed.slice(colon + 1))
    if (!val) return null
    decls.push(`${prop}: ${val}`)
  }
  return decls.length ? decls.join('; ') : null
}

function applySafeInlineHtml(s: string, stash: (html: string) => string): string {
  let out = s
  for (let pass = 0; pass < 6; pass++) {
    let changed = false
    out = out.replace(
      /&lt;span\s+style=(?:&quot;([^&]*?)&quot;|&#39;([^&]*?)&#39;)\s*&gt;((?:(?!&lt;span\b|&lt;\/span&gt;)[\s\S])*?)&lt;\/span&gt;/gi,
      (m, dq: string | undefined, sq: string | undefined, inner: string) => {
        const style = sanitizeColorStyle(dq ?? sq ?? '')
        if (!style) return m
        changed = true
        return `${stash(`<span style="${style}">`)}${inner}${stash('</span>')}`
      },
    )
    out = out.replace(
      /&lt;font\s+color=(?:&quot;([^&]*?)&quot;|&#39;([^&]*?)&#39;|([#a-zA-Z0-9]+))\s*&gt;((?:(?!&lt;font\b|&lt;\/font&gt;)[\s\S])*?)&lt;\/font&gt;/gi,
      (m, dq: string | undefined, sq: string | undefined, bare: string | undefined, inner: string) => {
        const color = sanitizeCssColor(dq ?? sq ?? bare ?? '')
        if (!color) return m
        changed = true
        return `${stash(`<span style="color: ${color}">`)}${inner}${stash('</span>')}`
      },
    )
    out = out.replace(
      /&lt;mark&gt;((?:(?!&lt;mark&gt;|&lt;\/mark&gt;)[\s\S])*?)&lt;\/mark&gt;/gi,
      (_m, inner: string) => {
        changed = true
        return `${stash('<mark class="md-mark">')}${inner}${stash('</mark>')}`
      },
    )
    if (!changed) break
  }
  return out
}

function applyAnsiColors(s: string, stash: (html: string) => string): string {
  if (!s.includes('\x1b[')) return s
  let fg: string | null = null
  let bg: string | null = null
  let bold = false
  let italic = false
  let underline = false
  let strike = false
  let open = false
  let out = ''
  let last = 0
  const re = /\x1b\[([0-9;]*)m/g
  const openTag = () => {
    const styles: string[] = []
    if (fg) styles.push(`color: ${fg}`)
    if (bg) styles.push(`background-color: ${bg}`)
    if (bold) styles.push('font-weight: 700')
    if (italic) styles.push('font-style: italic')
    if (underline || strike) {
      styles.push(`text-decoration: ${[underline ? 'underline' : '', strike ? 'line-through' : ''].filter(Boolean).join(' ')}`)
    }
    if (!styles.length) return ''
    open = true
    return stash(`<span style="${styles.join('; ')}">`)
  }
  let m: RegExpExecArray | null
  while ((m = re.exec(s)) !== null) {
    out += s.slice(last, m.index)
    last = m.index + m[0].length
    const codes = m[1] ? m[1].split(';').map((c) => Number.parseInt(c || '0', 10)) : [0]
    for (let i = 0; i < codes.length; i++) {
      const c = codes[i]!
      if (c === 0) {
        fg = null; bg = null; bold = false; italic = false; underline = false; strike = false
      } else if (c === 1) bold = true
      else if (c === 3) italic = true
      else if (c === 4) underline = true
      else if (c === 9) strike = true
      else if (c === 22) bold = false
      else if (c === 23) italic = false
      else if (c === 24) underline = false
      else if (c === 29) strike = false
      else if (c >= 30 && c <= 37) fg = ansi256Color(c - 30)
      else if (c >= 90 && c <= 97) fg = ansi256Color(c - 90 + 8)
      else if (c === 39) fg = null
      else if (c >= 40 && c <= 47) bg = ansi256Color(c - 40)
      else if (c >= 100 && c <= 107) bg = ansi256Color(c - 100 + 8)
      else if (c === 49) bg = null
      else if ((c === 38 || c === 48) && codes[i + 1] === 5 && i + 2 < codes.length) {
        const col = ansi256Color(codes[i + 2]!)
        if (c === 38) fg = col
        else bg = col
        i += 2
      } else if ((c === 38 || c === 48) && codes[i + 1] === 2 && i + 4 < codes.length) {
        const r = codes[i + 2]!, g = codes[i + 3]!, b = codes[i + 4]!
        if (r >= 0 && r <= 255 && g >= 0 && g <= 255 && b >= 0 && b <= 255) {
          const col = `rgb(${r}, ${g}, ${b})`
          if (c === 38) fg = col
          else bg = col
        }
        i += 4
      }
    }
    if (open) {
      out += stash('</span>')
      open = false
    }
    out += openTag()
  }
  out += s.slice(last)
  if (open) out += stash('</span>')
  return out
}

const TASK_FILE_EXTS =
  'md|mdx|ts|tsx|js|jsx|vue|py|go|rs|json|jsonl|yaml|yml|toml|css|scss|html|htm|sh|bash|zsh|sql|c|cpp|h|hpp|java|kt|swift|rb|php|lua|txt|log|csv|diff|patch|xml|rst|pdf|png|jpg|jpeg|gif|svg|webp|ico|proto|graphql'

const BARE_TASK_PATH_RE = new RegExp(
  `(^|[\\s(\\[*_~\\u3000-\\u303f\\uff00-\\uffef\\u4e00-\\u9fff,;:—–])((?:\\/|\\.\\.?\\/)?[\\w.+~-]+(?:\\/[\\w.+~-]+)+\\.(?:${TASK_FILE_EXTS})(?:#L\\d+(?:-L?\\d+)?|:\\d+(?::\\d+)?)?)(?=$|[\\s)\\]*_~\\u3000-\\u303f\\uff00-\\uffef\\u4e00-\\u9fff.,;:!?])`,
  'gi',
)

function taskFileLink(raw: string, label: string): string | null {
  const url = decodeEntities(raw)
  if (/[\x00-\x1f\x7f\\]/.test(url)) return null
  const file = /^file:\/\/(?:localhost)?(\/(?!\/).+)$/i.exec(url)
  if (!file && /^(?:[a-z][a-z\d+.-]*:|\/\/|[?#])/i.test(url)) return null
  let path = file?.[1] ?? url
  const location = /#L(\d+)(?:-L?\d+)?$/i.exec(path) ?? /:(\d+)(?::\d+)?$/.exec(path)
  if (location) path = path.slice(0, location.index)
  const hashIdx = path.indexOf('#')
  if (hashIdx >= 0) path = path.slice(0, hashIdx)
  try { path = decodeURIComponent(path) } catch { return null }
  if (!path || /[\x00-\x1f\x7f\\]/.test(path) || path.startsWith('//')) return null
  return `<a href="#" data-file-path="${esc(path)}"${location ? ` data-file-line="${location[1]}"` : ''}>${label}</a>`
}

function emphasis(s: string): string {
  return s
    .replace(/\*\*\*(?!\s)((?:[^*]|\*(?!\*\*))+?)(?<!\s)\*\*\*/g, '<strong><em>$1</em></strong>')
    .replace(/(^|[^\p{L}\p{N}_])___(?!\s)((?:[^_]|_(?!__))+?)(?<!\s)___(?=$|[^\p{L}\p{N}_])/gu, '$1<strong><em>$2</em></strong>')
    .replace(/\*\*(?!\s)((?:[^*]|\*(?!\*))+?)(?<!\s)\*\*/g, '<strong>$1</strong>')
    .replace(/(^|[^\p{L}\p{N}_])__(?!\s)((?:[^_]|_(?!_))+?)(?<!\s)__(?=$|[^\p{L}\p{N}_])/gu, '$1<strong>$2</strong>')
    .replace(/(^|[^*])\*(?!\s)([^*\n]+?)(?<!\s)\*(?!\*)/g, '$1<em>$2</em>')
    .replace(/(^|[^\p{L}\p{N}_])_(?!\s)([^_\n]+?)(?<!\s)_(?=$|[^\p{L}\p{N}_])/gu, '$1<em>$2</em>')
    .replace(/~~(?!\s)([^~]+?)(?<!\s)~~/g, '<del>$1</del>')
}

function trimAutolinkTail(raw: string): { url: string; tail: string } {
  let url = raw
  let tail = ''
  while (url.length > 0) {
    const ch = url[url.length - 1]!
    if (ch === ';' && /&amp;$/.test(url)) break
    if (/[.,;:!?]/.test(ch)) {
      tail = ch + tail
      url = url.slice(0, -1)
      continue
    }
    if (ch === ')') {
      const opens = (url.match(/\(/g) ?? []).length
      const closes = (url.match(/\)/g) ?? []).length
      if (closes > opens) {
        tail = ch + tail
        url = url.slice(0, -1)
        continue
      }
    }
    if (ch === ']') {
      const opens = (url.match(/\[/g) ?? []).length
      const closes = (url.match(/\]/g) ?? []).length
      if (closes > opens) {
        tail = ch + tail
        url = url.slice(0, -1)
        continue
      }
    }
    break
  }
  return { url, tail }
}

// A pane can wrap a printed file reference inside its URI. Only rejoin it
// when the resulting local path ends in the filename the report displayed.
function unwrapTaskFileRefs(lines: string[]): string[] {
  if (lines.length < 2 || !lines.some((line) => /file:\/\//i.test(line))) return lines
  return lines.join('\n').replace(
    /`[^`]*`|([\w.+~-]+\.\w+) \((file:\/\/(?:localhost)?\/(?!\/)[\w./%+~:#-]*(?:\r?\n[ \t]*[\w./%+~:#-]+)+)\)/gi,
    (match, name: string | undefined, uri: string | undefined) => {
      if (!name || !uri) return match
      const joined = uri.replace(/\r?\n[ \t]*/g, '')
      const path = joined.replace(/(?:#L\d+(?:-L\d+)?|:\d+(?::\d+)?)$/i, '')
      return path.endsWith(`/${name}`) ? `${name} (${joined})` : match
    },
  ).split('\n')
}

function inlineMd(text: string, taskReport: boolean): string {
  const tokens: string[] = []
  const stash = (html: string) => `\u0000${tokens.push(html) - 1}\u0000`
  const restore = (s: string) => s.replace(/\u0000(\d+)\u0000/g, (_m, i) => tokens[+i] ?? '')
  let s = esc(text.replace(/\u0000/g, ''))
  s = s.replace(/`([^`]+)`/g, (_m, code) => stash(`<code>${code}</code>`))
  s = applyAnsiColors(s, stash)
  s = applySafeInlineHtml(s, stash)
  s = s.replace(/!\[([^\]]*)\]\(([^)\s]+)\)/g, (_m, alt, src) => {
    const u = !taskReport && !src.includes('\u0000') && !alt.includes('\u0000') && safeUrl(src, 'img')
    return u ? stash(`<img class="md-img" alt="${alt}" src="${esc(u)}" />`) : alt
  })
  s = s.replace(/\[([^\]]+)\]\((?:&lt;([^&\n]+)&gt;|((?:[^()\s]|\([^()\s]*\))+))\)/g, (_m, label, angleHref: string | undefined, plainHref: string | undefined) => {
    const href = angleHref ?? plainHref ?? ''
    if (!href || href.includes('\u0000')) return label
    const formatted = restore(emphasis(label))
    const file = taskReport && taskFileLink(href, formatted)
    if (file) return stash(file)
    const u = safeUrl(href, 'link')
    return u && (!taskReport || /^(?:https?:|mailto:|tel:)/i.test(u))
      ? stash(`<a href="${esc(u)}" target="_blank" rel="noopener noreferrer">${formatted}</a>`)
      : label
  })
  // Angle-bracket autolinks: <https://...> (and <file:///...> in task reports)
  s = s.replace(/&lt;((?:https?|file):\/\/(?:(?!&(?:lt|gt|quot|#39);)[^\s\u0000])+)&gt;/gi, (m, rawUrl: string) => {
    if (taskReport && /^file:\/\//i.test(rawUrl)) {
      const link = taskFileLink(rawUrl, rawUrl)
      return link ? stash(link) : m
    }
    const u = safeUrl(rawUrl, 'link')
    return u && /^https?:/i.test(u)
      ? stash(`<a href="${esc(u)}" target="_blank" rel="noopener noreferrer">${esc(u)}</a>`)
      : m
  })
  if (taskReport) {
    s = s.replace(/([\w.+~-]+\.\w+) \((file:\/\/[^\s()\u0000]+)\)/gi, (m, label, uri) => {
      const link = taskFileLink(uri, label)
      return link ? stash(link) : m
    })
    s = s.replace(/(^|[\s(])(file:\/\/[^\s()\u0000\u3000-\u303f\uff00-\uffef]+?)(?=[.,;]*(?:$|[\s)\u3000-\u303f\uff00-\uffef]))/gi,
      (m, boundary, uri, offset: number, input: string) => {
        if (boundary === '(' && input[offset + m.length] !== ')' && /\.\w+ $/.test(input.slice(0, offset))) return m
        const link = taskFileLink(uri, uri)
        return link ? boundary + stash(link) : m
      },
    )
  }
  // Bare http(s):// autolinks (GFM-style)
  s = s.replace(/(^|[\s(（【\[]|&quot;|&#39;)(https?:\/\/(?:(?!&(?:lt|gt|quot|#39);)[^\s\u0000「」『』【】（）\u3000-\u303f\uff00-\uffef])+)/gi, (m, boundary: string, rawUrl: string) => {
    const { url, tail } = trimAutolinkTail(rawUrl)
    if (!url) return m
    const u = safeUrl(url, 'link')
    if (!u || !/^https?:/i.test(u)) return m
    return boundary + stash(`<a href="${esc(u)}" target="_blank" rel="noopener noreferrer">${url}</a>`) + tail
  })
  // Bare relative/absolute workspace file paths in task reports (e.g. docs/a/b.md, src/foo.rs:42)
  if (taskReport) {
    s = s.replace(BARE_TASK_PATH_RE, (m, boundary: string, rawPath: string, offset: number, input: string) => {
      const before = input.slice(0, offset)
      const openFile = before.lastIndexOf('(file://')
      if (openFile >= 0 && before.indexOf(')', openFile) < 0) return m
      const link = taskFileLink(rawPath, rawPath)
      return link ? boundary + stash(link) : m
    })
  }
  return restore(emphasis(s))
}

function isReportFieldLine(line: string): boolean {
  if (!line || /^\s/.test(line)) return false
  const match = /^([^:：]{1,48})(?::(?=\s|$)|：)/u.exec(line)
  if (!match) return false
  const label = match[1].trimEnd()
  if (!label) return false
  if (!/^[\p{L}\p{N}_-]+(?:[ \t]+[\p{L}\p{N}_-]+){0,4}$/u.test(label)) return false
  const eastAsianLabel = /[\p{Script=Han}\p{Script=Hiragana}\p{Script=Katakana}]/u.test(label)
  if (eastAsianLabel && !/[ \t]/.test(label)) return Array.from(label).length <= 5
  return /^\p{Lu}/u.test(label)
}

const eastAsian = /[\p{Script=Han}\p{Script=Hiragana}\p{Script=Katakana}\u3000-\u303f\uff01-\uff60]/u

function renderTaskProse(raw: string[], listItem = false): string {
  if (!listItem && raw.every((line) => /^(?: {4}|\t)/.test(line))) {
    return raw.map((line) => inlineMd(line, true)).join('<br>')
  }
  const lines = unwrapTaskFileRefs(raw)
  const blocks: string[] = []
  let soft: string[] = []
  const flush = () => {
    if (!soft.length) return
    // Keep soft breaks until after link parsing: reflow must not synthesize a URL.
    blocks.push(inlineMd(soft.join('\n'), true).replace(/([^\n])\n(?=([^\n]))/gu,
      (_m, left: string, right: string) => left + (eastAsian.test(left) && eastAsian.test(right) ? '' : ' ')))
    soft = []
  }
  for (const [i, line] of lines.entries()) {
    if (!listItem && isReportFieldLine(line)) flush()
    const hard = i + 1 < lines.length &&
      (/ {2,}$/.test(line) || ((line.match(/\\+$/)?.[0].length ?? 0) % 2 === 1))
    const body = hard ? line.replace(/ {2,}$|\\$/, '') : line.trimEnd()
    soft.push(soft.length ? body.trimStart() : body)
    if (hard) flush()
  }
  flush()
  return blocks.join('<br>')
}

function isTableSep(line: string): boolean {
  return /^\s*\|?[\s:|-]+\|[\s:|-]*$/.test(line) && line.includes('-')
}

function splitRow(line: string): string[] {
  return line
    .replace(/^\s*\|/, '')
    .replace(/\|\s*$/, '')
    .split(/(?<!\\)\|/)
    .map((c) => c.replace(/\\\|/g, '|').trim())
}

const BOX_TOP_RE = /^\s*[┌╭╔][─═┬╦]+[┐╮╗]\s*$/
const BOX_SEP_RE = /^\s*(?:[├╠╞][─═┼╬╪]+[┤╣╡]|[─═]+[┼╬╪][─═┼╬╪]+)\s*$/
const BOX_BOT_RE = /^\s*[└╰╚][─═┴╩]+[┘╯╝]\s*$/
const BOX_CELL_DELIM_RE = /[│║]/
const BOX_FRAMED_SEP_RE = /^\s*[├╠╞][─═┼╬╪]+[┤╣╡]\s*$/
const BOX_WRAP_END_RE = /[-/（(、：:]$/u

function boxColCount(sepLine: string): number {
  const junctions = sepLine.match(/[┼╬╪]/g)
  return junctions ? junctions.length + 1 : 0
}

function splitBoxLine(line: string, colCount: number, frameIndent: number | undefined): { raw: string[]; trimmed: string[] } {
  // Frame glyphs are stripped only for framed tables — and a leading │ counts
  // as an edge only when it sits at the frame's own column, so matching the
  // known frame indent distinguishes table indentation from a clipped empty
  // first cell. The left-pad rule preserves the clipped borderless
  // continuation case.
  const leading = line.match(/^[ \t]*(?=[│║])/)?.[0].length
  const content = frameIndent !== undefined && leading === frameIndent ? line.slice(frameIndent + 1) : line
  const raw = (frameIndent === undefined ? content : content.replace(/[│║]\s*$/, '')).split(BOX_CELL_DELIM_RE)
  const trimmed = raw.map((c) => c.trim())
  const pad = colCount - trimmed.length
  if (pad > 0) {
    const empty = Array<string>(pad).fill('')
    return frameIndent === undefined && trimmed[0] === ''
      ? { raw: [...empty, ...raw], trimmed: [...empty, ...trimmed] }
      : { raw: [...raw, ...empty], trimmed: [...trimmed, ...empty] }
  }
  return { raw, trimmed }
}

function isBoxContinuation(
  prev: { raw: string[]; trimmed: string[] },
  cur: { raw: string[]; trimmed: string[] },
  colCount: number,
): boolean {
  if (cur.trimmed[0] === '') return true
  let narrowed = false
  let prevWrapped = false
  for (let c = 0; c < colCount; c++) {
    const p = prev.trimmed[c] ?? ''
    const q = cur.trimmed[c] ?? ''
    if (p === '' && q !== '') return false
    if (p !== '' && q === '') narrowed = true
    if (p !== '' && q !== '') {
      const trailingSpaces = (prev.raw[c] ?? '').match(/ *$/)?.[0].length ?? 0
      if (trailingSpaces <= 4 || BOX_WRAP_END_RE.test(p)) prevWrapped = true
    }
  }
  return narrowed && prevWrapped
}

function parseBoxTable(
  lines: string[],
  start: number,
): { end: number; colCount: number; header: string[][]; rows: string[][][] } | null {
  let idx = start
  const headerRawLines: string[] = []
  const hasTopBorder = BOX_TOP_RE.test(lines[idx]!)
  if (hasTopBorder) {
    idx++
    while (idx < lines.length && headerRawLines.length < 6 && !BOX_SEP_RE.test(lines[idx]!)) {
      if (!BOX_CELL_DELIM_RE.test(lines[idx]!)) return null
      headerRawLines.push(lines[idx]!)
      idx++
    }
    if (headerRawLines.length === 0 || idx >= lines.length || !BOX_SEP_RE.test(lines[idx]!)) return null
  } else if (
    BOX_CELL_DELIM_RE.test(lines[idx]!) &&
    idx + 1 < lines.length &&
    BOX_SEP_RE.test(lines[idx + 1]!)
  ) {
    headerRawLines.push(lines[idx]!)
    idx++
  } else {
    return null
  }

  const colCount = boxColCount(lines[idx]!)
  if (colCount < 2) return null
  const frameLine = hasTopBorder ? lines[start] : BOX_FRAMED_SEP_RE.test(lines[idx]!) ? lines[idx] : undefined
  const frameIndent = frameLine?.match(/^[ \t]*/)?.[0].length
  idx++ // consume header separator

  const header: string[][] = Array.from({ length: colCount }, () => [])
  for (const hl of headerRawLines) {
    const { trimmed } = splitBoxLine(hl, colCount, frameIndent)
    for (let c = 0; c < colCount; c++) {
      if (trimmed[c]) header[c]!.push(trimmed[c]!)
    }
  }

  type Seg = { kind: 'sep' } | { kind: 'line'; raw: string[]; trimmed: string[] }
  const segments: Seg[] = []
  while (idx < lines.length) {
    const l = lines[idx]!
    if (BOX_BOT_RE.test(l)) {
      idx++
      break
    }
    if (BOX_SEP_RE.test(l)) {
      segments.push({ kind: 'sep' })
      idx++
      continue
    }
    if (!l.trim() || !BOX_CELL_DELIM_RE.test(l)) break
    const split = splitBoxLine(l, colCount, frameIndent)
    segments.push({ kind: 'line', ...split })
    idx++
  }

  const hasRowSeps = segments.some((s) => s.kind === 'sep')
  const rows: string[][][] = []
  let curRow: string[][] | null = null
  let prevLine: { raw: string[]; trimmed: string[] } | null = null

  const pushNewRow = (seg: { raw: string[]; trimmed: string[] }) => {
    curRow = Array.from({ length: colCount }, (_, c) => (seg.trimmed[c] ? [seg.trimmed[c]!] : []))
    rows.push(curRow)
    prevLine = seg
  }
  const appendToRow = (seg: { raw: string[]; trimmed: string[] }) => {
    for (let c = 0; c < colCount; c++) {
      if (seg.trimmed[c]) curRow![c]!.push(seg.trimmed[c]!)
    }
    prevLine = seg
  }

  for (const seg of segments) {
    if (seg.kind === 'sep') {
      curRow = null
      prevLine = null
      continue
    }
    if (!curRow) {
      pushNewRow(seg)
    } else if (hasRowSeps) {
      appendToRow(seg)
    } else if (prevLine && isBoxContinuation(prevLine, seg, colCount)) {
      appendToRow(seg)
    } else {
      pushNewRow(seg)
    }
  }

  if (rows.length === 0) return null
  return { end: idx, colCount, header, rows }
}

function renderFrontmatter(fm: string, inline: (s: string) => string): string {
  const rows = fm
    .split('\n')
    .map((l) => l.match(/^(\w[\w-]*):\s*(.*)$/))
    .filter((m): m is RegExpMatchArray => !!m)
    .map((m) => `<tr><td class="fm-k">${esc(m[1])}</td><td class="fm-v">${inline(m[2])}</td></tr>`)
  return rows.length ? `<table class="md-frontmatter">${rows.join('')}</table>` : ''
}

/** renderMarkdown converts Markdown source to sanitized HTML. */
export function renderMarkdown(md: string, options?: { taskReport?: boolean }): string {
  return renderBlocks(md, options, true)
}

function renderBlocks(md: string, options: { taskReport?: boolean } | undefined, allowFrontmatter: boolean): string {
  const inline = (s: string) => inlineMd(s, options?.taskReport === true)
  let text = String(md ?? '')
  if (options?.taskReport) text = text.replace(/\r\n?/g, '\n')
  let frontmatter = ''
  if (allowFrontmatter && text.startsWith('---\n')) {
    const end = text.indexOf('\n---\n', 4)
    if (end > 0) {
      frontmatter = text.slice(4, end)
      text = text.slice(end + 5)
    }
  }

  const lines = text.split('\n')
  const out: string[] = []
  let i = 0
  let listStack: { tag: 'ul' | 'ol'; indent: number; task: boolean; nextNum?: number }[] = []
  let para: string[] = []
  let pendingReportItem: { start: string; lines: string[] } | undefined

  const flushPara = () => {
    if (pendingReportItem) {
      out.push(pendingReportItem.start + renderTaskProse(pendingReportItem.lines, true))
      pendingReportItem = undefined
    }
    if (para.length) {
      out.push(`<p>${options?.taskReport ? renderTaskProse(para) : para.map(inline).join('<br>')}</p>`)
      para = []
    }
  }
  // A nested list sits inside the parent <li>, so that <li> stays open until
  // the nested list ends. Close it by appending </li> when it is still the
  // last chunk, otherwise emit a separate closer after the nested markup.
  const closeLi = () => {
    const last = out[out.length - 1]
    if (last?.startsWith('<li')) out[out.length - 1] = `${last}</li>`
    else out.push('</li>')
  }
  const flushList = () => {
    while (listStack.length) {
      closeLi()
      out.push(`</${listStack.pop()!.tag}>`)
    }
  }
  const listIndent = (ws: string) => {
    let n = 0
    for (const ch of ws) n += ch === '\t' ? 4 : 1
    return n
  }
  const openList = (tag: 'ul' | 'ol', indent: number, task: boolean, startNum?: number) => {
    if (task) {
      out.push(`<${tag} class="md-task">`)
      listStack.push({ tag, indent, task })
    } else if (tag === 'ol') {
      const start = startNum !== undefined && Number.isSafeInteger(startNum) ? startNum : 1
      out.push(start !== 1 ? `<ol start="${start}">` : '<ol>')
      listStack.push({ tag, indent, task, nextNum: start })
    } else {
      out.push(`<${tag}>`)
      listStack.push({ tag, indent, task })
    }
  }
  const pushItem = (
    tag: 'ul' | 'ol',
    indent: number,
    task: boolean,
    raw: string,
    liAttrs = '',
    prefix = '',
    itemNum?: number,
  ) => {
    flushPara()
    const top = () => listStack[listStack.length - 1]
    const same = (f: { tag: 'ul' | 'ol'; indent: number; task: boolean }) =>
      f.tag === tag && f.indent === indent && f.task === task
    let resolvedLiAttrs = liAttrs
    if (!listStack.length || indent > top()!.indent) {
      openList(tag, indent, task, itemNum)
    } else {
      while (listStack.length && top()!.indent > indent) {
        closeLi()
        out.push(`</${listStack.pop()!.tag}>`)
      }
      if (!listStack.length || !same(top()!)) {
        if (listStack.length) {
          closeLi()
          out.push(`</${listStack.pop()!.tag}>`)
        }
        openList(tag, indent, task, itemNum)
      } else {
        closeLi()
      }
    }
    const cur = top()!
    if (tag === 'ol' && itemNum !== undefined && Number.isSafeInteger(itemNum)) {
      const expected = cur.nextNum ?? 1
      if (itemNum !== expected) {
        resolvedLiAttrs = `${resolvedLiAttrs} value="${itemNum}"`
      }
      cur.nextNum = itemNum + 1
    }
    const start = `<li${resolvedLiAttrs}>${prefix}`
    if (options?.taskReport) pendingReportItem = { start, lines: [raw] }
    else out.push(start + inline(raw))
  }
  const renderTableCell = (cellLines: string[]) => {
    if (!cellLines.length) return ''
    return options?.taskReport ? renderTaskProse(cellLines, true) : inline(cellLines.join(' '))
  }

  while (i < lines.length) {
    const line = lines[i]

    // fenced code block (``` or ~~~, any non-whitespace language tag)
    const fence = line.match(/^\s*(`{3,}|~{3,})\s*([^\s`~]*)\s*$/)
    if (fence) {
      flushPara(); flushList()
      const marker = fence[1]!
      const closeRe = new RegExp(`^\\s*${marker[0]}{${marker.length},}\\s*$`)
      const lang = fence[2] ?? ''
      const buf: string[] = []
      i++
      while (i < lines.length && !closeRe.test(lines[i])) { buf.push(lines[i]); i++ }
      out.push(`<pre class="md-code"${lang ? ` data-lang="${esc(lang)}"` : ''}><code>${esc(buf.join('\n'))}</code></pre>`)
      i++
      continue
    }

    // Unicode box-drawing table (common in TUI agent outputs)
    const boxTable = parseBoxTable(lines, i)
    if (boxTable) {
      flushPara(); flushList()
      const th = boxTable.header.map((h) => `<th>${renderTableCell(h)}</th>`).join('')
      const trs = boxTable.rows
        .map((r) => `<tr>${r.map((c) => `<td>${renderTableCell(c)}</td>`).join('')}</tr>`)
        .join('')
      out.push(`<table class="md-table"><thead><tr>${th}</tr></thead><tbody>${trs}</tbody></table>`)
      i = boxTable.end
      continue
    }

    // GFM pipe table
    if (line.includes('|') && i + 1 < lines.length && isTableSep(lines[i + 1])) {
      flushPara(); flushList()
      const header = splitRow(line)
      i += 2
      const rows: string[][] = []
      while (i < lines.length && lines[i].includes('|') && lines[i].trim()) {
        const row = splitRow(lines[i])
        while (row.length < header.length) row.push('')
        rows.push(row.slice(0, header.length))
        i++
      }
      const th = header.map((h) => `<th>${inline(h)}</th>`).join('')
      const trs = rows.map((r) => `<tr>${r.map((c) => `<td>${inline(c)}</td>`).join('')}</tr>`).join('')
      out.push(`<table class="md-table"><thead><tr>${th}</tr></thead><tbody>${trs}</tbody></table>`)
      continue
    }

    // heading
    const h = line.match(/^(#{1,6})\s+(.*)$/)
    if (h) {
      flushPara(); flushList()
      const level = h[1].length
      out.push(`<h${level} class="md-h${level}">${inline(h[2])}</h${level}>`)
      i++
      continue
    }

    // hr (standard --- / *** / ___ with optional spaces, or Unicode divider rules)
    if (/^\s*(?:(?:-\s*){3,}|(?:\*\s*){3,}|(?:_\s*){3,}|[─━═┄┈]{3,})\s*$/.test(line)) {
      flushPara(); flushList()
      out.push('<hr class="md-hr" />')
      i++
      continue
    }

    // blockquote
    const bq = line.match(/^\s*>\s?(.*)$/)
    if (bq) {
      flushPara(); flushList()
      const quoteLines: string[] = []
      while (i < lines.length) {
        const m = lines[i].match(/^\s*>\s?(.*)$/)
        if (!m) break
        quoteLines.push(m[1]!)
        i++
      }
      out.push(`<blockquote class="md-quote">${renderBlocks(quoteLines.join('\n'), options, false)}</blockquote>`)
      continue
    }

    // task list
    const task = line.match(/^([ \t]*)[-*+]\s+\[([ xX])\]\s+(.*)$/)
    if (task) {
      const checked = task[2].toLowerCase() === 'x'
      pushItem(
        'ul',
        listIndent(task[1]),
        true,
        task[3],
        ` class="md-task-item${checked ? ' done' : ''}"`,
        `<input type="checkbox" disabled${checked ? ' checked' : ''} /> `,
      )
      i++
      continue
    }

    // unordered list. Indent opens a nested list instead of another sibling.
    const ul = line.match(options?.taskReport ? /^([ \t]*)[-*+•]\s+(.*)$/ : /^([ \t]*)[-*+]\s+(.*)$/)
    if (ul) {
      pushItem('ul', listIndent(ul[1]), false, ul[2])
      i++
      continue
    }

    // ordered list
    const ol = line.match(/^([ \t]*)(\d+)\.\s+(.*)$/)
    if (ol) {
      const num = Number.parseInt(ol[2]!, 10)
      pushItem('ol', listIndent(ol[1]), false, ol[3], '', '', num)
      i++
      continue
    }

    // blank
    if (!line.trim()) {
      flushPara(); flushList()
      i++
      continue
    }

    // paragraph text (or a soft continuation of the open task-report item)
    if (pendingReportItem && isReportFieldLine(line)) {
      flushPara(); flushList()
    }
    if (pendingReportItem) pendingReportItem.lines.push(line)
    else para.push(line)
    i++
  }
  flushPara(); flushList()

  return renderFrontmatter(frontmatter, inline) + out.join('\n')
}
