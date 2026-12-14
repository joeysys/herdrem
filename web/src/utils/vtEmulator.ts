// vtEmulator.ts — lightweight, zero-dependency VT100/VT220/xterm terminal grid
// emulator for herdr-core `terminal.attach` raw VT byte streams.
//
// Highlights:
// - Streaming UTF-8 decoder across arbitrary base64/WS chunk boundaries
// - Honors CAN (0x18) & SUB (0x1a) escape cancellation (used by herdr-core
//   before replacement paints on observer resize)
// - Main screen + scrollback ring buffer + alternate screen (?1049/?47/?1047)
// - SGR 16/256/truecolor + style flags emitted back as minimal SGR strings so
//   Herdrem's theme/e-ink-aware `ansiToHtmlWith` renders all 17 themes natively
// - Tracks ?2004h (bracketed paste), ?1h (DECCKM app cursor), ?25h (cursor),
//   and ?9001h (win32-input-mode)

export interface VtCellStyle {
  fg: string | null // SGR code fragment, e.g. "31", "92", "38;5;208", "38;2;10;20;30"
  bg: string | null // SGR code fragment, e.g. "44", "48;5;236", "48;2;0;0;0"
  bold: boolean
  dim: boolean
  italic: boolean
  underline: boolean
  inverse: boolean
  strike: boolean
}

interface VtCell {
  ch: string
  width: number // 1 normal, 2 wide lead, 0 wide continuation
  styleKey: string // canonical SGR parameter fragment, "" = default
}

interface SavedCursor {
  row: number
  col: number
  style: VtCellStyle
  styleKey: string
  pendingWrap: boolean
}

const DEFAULT_STYLE: VtCellStyle = {
  fg: null,
  bg: null,
  bold: false,
  dim: false,
  italic: false,
  underline: false,
  inverse: false,
  strike: false,
}

function cloneStyle(s: VtCellStyle): VtCellStyle {
  return { ...s }
}

function computeStyleKey(s: VtCellStyle): string {
  const parts: string[] = []
  if (s.bold) parts.push('1')
  if (s.dim) parts.push('2')
  if (s.italic) parts.push('3')
  if (s.underline) parts.push('4')
  if (s.inverse) parts.push('7')
  if (s.strike) parts.push('9')
  if (s.fg) parts.push(s.fg)
  if (s.bg) parts.push(s.bg)
  return parts.join(';')
}

function blankCell(styleKey = ''): VtCell {
  return { ch: ' ', width: 1, styleKey }
}

function makeRow(cols: number, styleKey = ''): VtCell[] {
  const row: VtCell[] = new Array(cols)
  for (let i = 0; i < cols; i++) row[i] = blankCell(styleKey)
  return row
}

function isWideCodePoint(cp: number): boolean {
  if (cp < 0x1100) return false
  return (
    (cp >= 0x1100 && cp <= 0x115f) ||
    cp === 0x2329 ||
    cp === 0x232a ||
    (cp >= 0x2e80 && cp <= 0x303e) ||
    (cp >= 0x3040 && cp <= 0xa4cf) ||
    (cp >= 0xac00 && cp <= 0xd7a3) ||
    (cp >= 0xf900 && cp <= 0xfaff) ||
    (cp >= 0xfe10 && cp <= 0xfe19) ||
    (cp >= 0xfe30 && cp <= 0xfe6f) ||
    (cp >= 0xff00 && cp <= 0xff60) ||
    (cp >= 0xffe0 && cp <= 0xffe6) ||
    (cp >= 0x1f300 && cp <= 0x1f9ff) ||
    (cp >= 0x20000 && cp <= 0x2fffd) ||
    (cp >= 0x30000 && cp <= 0x3fffd)
  )
}

function rowToSgr(row: VtCell[], trimRight = true): string {
  let end = row.length
  if (trimRight) {
    while (end > 0 && row[end - 1].ch === ' ' && row[end - 1].width === 1 && row[end - 1].styleKey === '') {
      end--
    }
  }
  let out = ''
  let active = ''
  for (let i = 0; i < end; i++) {
    const cell = row[i]
    if (cell.width === 0) continue
    if (cell.styleKey !== active) {
      out += active === '' ? `\x1b[${cell.styleKey}m` : cell.styleKey === '' ? '\x1b[0m' : `\x1b[0;${cell.styleKey}m`
      active = cell.styleKey
    }
    out += cell.ch
  }
  if (active !== '') out += '\x1b[0m'
  return out
}

function rowToPlain(row: VtCell[]): string {
  let end = row.length
  while (end > 0 && row[end - 1].ch === ' ' && row[end - 1].width === 1) {
    end--
  }
  let out = ''
  for (let i = 0; i < end; i++) {
    if (row[i].width === 0) continue
    out += row[i].ch
  }
  return out
}

type ParserState = 'ground' | 'esc' | 'esc_inter' | 'csi' | 'osc' | 'osc_esc' | 'dcs' | 'dcs_esc'

export class VtEmulator {
  cols: number
  rows: number
  cursorRow = 0
  cursorCol = 0
  cursorVisible = true
  altScreen = false
  bracketedPaste = false
  appCursorKeys = false
  autoWrap = true
  win32InputMode = false
  syncOutput = false
  syncFrameSeq = 0
  title = ''

  private grid: VtCell[][]
  private scrollback: string[] = []
  private readonly maxScrollback: number
  private savedMainGrid: VtCell[][] | null = null
  private savedMainCursor: SavedCursor | null = null
  private savedCursor: SavedCursor | null = null
  private scrollTop = 0
  private scrollBottom: number
  private pendingWrap = false
  private style: VtCellStyle = cloneStyle(DEFAULT_STYLE)
  private styleKey = ''

  private state: ParserState = 'ground'
  private csiBuf = ''
  private csiInvalid = false
  private oscBuf = ''
  private decoder = new TextDecoder('utf-8', { fatal: false })

  constructor(cols = 80, rows = 24, maxScrollback = 1000) {
    this.cols = Math.max(1, cols | 0)
    this.rows = Math.max(1, rows | 0)
    this.maxScrollback = Math.max(0, maxScrollback | 0)
    this.scrollBottom = this.rows - 1
    this.grid = this.createGrid(this.cols, this.rows)
  }

  private createGrid(cols: number, rows: number): VtCell[][] {
    const g: VtCell[][] = new Array(rows)
    for (let r = 0; r < rows; r++) g[r] = makeRow(cols)
    return g
  }

  reset() {
    this.altScreen = false
    this.savedMainGrid = null
    this.savedMainCursor = null
    this.savedCursor = null
    this.bracketedPaste = false
    this.appCursorKeys = false
    this.autoWrap = true
    this.cursorVisible = true
    this.win32InputMode = false
    this.syncOutput = false
    this.syncFrameSeq = 0
    this.style = cloneStyle(DEFAULT_STYLE)
    this.styleKey = ''
    this.cursorRow = 0
    this.cursorCol = 0
    this.pendingWrap = false
    this.scrollTop = 0
    this.scrollBottom = this.rows - 1
    this.scrollback = []
    this.grid = this.createGrid(this.cols, this.rows)
    this.state = 'ground'
    this.csiBuf = ''
    this.csiInvalid = false
    this.oscBuf = ''
    // Drop any pending multibyte state so a reset mid-UTF-8-sequence can't
    // emit replacement characters afterwards.
    this.decoder = new TextDecoder('utf-8', { fatal: false })
  }

  resize(cols: number, rows: number) {
    const nextCols = Math.max(1, Math.min(1000, cols | 0))
    const nextRows = Math.max(1, Math.min(500, rows | 0))
    if (nextCols === this.cols && nextRows === this.rows) return

    const nextGrid = this.createGrid(nextCols, nextRows)
    const copyRows = Math.min(this.rows, nextRows)
    const copyCols = Math.min(this.cols, nextCols)
    for (let r = 0; r < copyRows; r++) {
      for (let c = 0; c < copyCols; c++) {
        nextGrid[r][c] = this.grid[r][c]
      }
      // If truncating split a wide char at the last column, replace with blank.
      if (copyCols > 0 && nextGrid[r][copyCols - 1].width === 2) {
        nextGrid[r][copyCols - 1] = blankCell()
      }
    }
    this.cols = nextCols
    this.rows = nextRows
    this.grid = nextGrid
    this.scrollTop = 0
    this.scrollBottom = nextRows - 1
    this.cursorRow = Math.min(this.cursorRow, nextRows - 1)
    this.cursorCol = Math.min(this.cursorCol, nextCols - 1)
    this.pendingWrap = false
  }

  writeBytes(bytes: Uint8Array) {
    if (!bytes.length) return
    const text = this.decoder.decode(bytes, { stream: true })
    if (text) this.writeText(text)
  }

  writeText(text: string) {
    for (const ch of text) {
      this.feedChar(ch)
    }
  }

  private feedChar(ch: string) {
    const code = ch.codePointAt(0) ?? 0

    // CAN (0x18) / SUB (0x1a): abort any active sequence immediately (Core 0.1.21
    // prepends CAN before authoritative observer replacement paints).
    if (code === 0x18 || code === 0x1a) {
      this.state = 'ground'
      this.csiBuf = ''
      this.csiInvalid = false
      this.oscBuf = ''
      this.syncOutput = false
      return
    }

    if (this.state === 'ground') {
      if (code === 0x1b) {
        this.state = 'esc'
        return
      }
      if (code < 0x20 || code === 0x7f) {
        this.handleControl(code)
        return
      }
      this.putChar(ch, code)
      return
    }

    if (this.state === 'esc') {
      if (code === 0x1b) {
        // Repeated ESC restarts the escape sequence.
        return
      }
      if (code === 0x5b) {
        // '[' -> CSI
        this.state = 'csi'
        this.csiBuf = ''
        this.csiInvalid = false
        return
      }
      if (code === 0x5d) {
        // ']' -> OSC
        this.state = 'osc'
        this.oscBuf = ''
        return
      }
      if (code === 0x50 || code === 0x5f || code === 0x5e || code === 0x58) {
        // DCS / APC / PM / SOS -> ignore until ST
        this.state = 'dcs'
        return
      }
      if (code >= 0x20 && code <= 0x2f) {
        this.state = 'esc_inter'
        return
      }
      this.handleEscFinal(ch)
      this.state = 'ground'
      return
    }

    if (this.state === 'esc_inter') {
      if (code === 0x1b) {
        // Repeated ESC abandons the intermediates and starts a new sequence.
        this.state = 'esc'
        return
      }
      if (code >= 0x20 && code <= 0x2f) {
        return
      }
      // Charset selection (ESC ( B, etc.) or DECALN -> ignore safely
      this.state = 'ground'
      return
    }

    if (this.state === 'csi') {
      if (code === 0x1b) {
        this.state = 'esc'
        this.csiBuf = ''
        this.csiInvalid = false
        return
      }
      // C0 controls can interleave inside CSI
      if (code < 0x20) {
        this.handleControl(code)
        return
      }
      if (code >= 0x40 && code <= 0x7e) {
        if (!this.csiInvalid && /^[0-9:;<=>?]*$/.test(this.csiBuf)) {
          this.handleCsi(this.csiBuf, ch)
        }
        this.csiBuf = ''
        this.csiInvalid = false
        this.state = 'ground'
        return
      }
      if (this.csiBuf.length >= 256) {
        this.csiInvalid = true
      } else if (code >= 0x20 && code <= 0x3f) {
        this.csiBuf += ch
      } else {
        this.csiInvalid = true
      }
      return
    }

    if (this.state === 'osc') {
      if (code === 0x07) {
        this.handleOsc(this.oscBuf)
        this.oscBuf = ''
        this.state = 'ground'
        return
      }
      if (code === 0x1b) {
        this.state = 'osc_esc'
        return
      }
      if (this.oscBuf.length < 4096) {
        this.oscBuf += ch
      }
      return
    }

    if (this.state === 'osc_esc') {
      if (ch === '\\') {
        this.handleOsc(this.oscBuf)
        this.oscBuf = ''
        this.state = 'ground'
        return
      }
      // Otherwise treat as new ESC sequence
      this.oscBuf = ''
      this.state = 'esc'
      this.feedChar(ch)
      return
    }

    if (this.state === 'dcs') {
      if (code === 0x1b) {
        this.state = 'dcs_esc'
      }
      return
    }

    if (this.state === 'dcs_esc') {
      if (ch === '\\') {
        this.state = 'ground'
      } else if (code !== 0x1b) {
        // Repeated ESC keeps waiting for ST so a following ESC \ is still
        // recognized as the terminator.
        this.state = 'dcs'
      }
    }
  }

  private handleControl(code: number) {
    switch (code) {
      case 0x08: // BS
        this.pendingWrap = false
        if (this.cursorCol > 0) this.cursorCol--
        break
      case 0x09: {
        // HT
        this.pendingWrap = false
        const nextTab = ((this.cursorCol >> 3) + 1) << 3
        this.cursorCol = Math.min(this.cols - 1, nextTab)
        break
      }
      case 0x0a: // LF
      case 0x0b: // VT
      case 0x0c: // FF
        this.lineFeed()
        break
      case 0x0d: // CR
        this.pendingWrap = false
        this.cursorCol = 0
        break
      default:
        // BEL (0x07), SO/SI, NUL, etc.
        break
    }
  }

  private handleEscFinal(ch: string) {
    switch (ch) {
      case '7': // DECSC
        this.saveCursor()
        break
      case '8': // DECRC
        this.restoreCursor()
        break
      case 'D': // IND
        this.lineFeed()
        break
      case 'E': // NEL
        this.pendingWrap = false
        this.cursorCol = 0
        this.lineFeed()
        break
      case 'M': // RI (reverse index)
        this.pendingWrap = false
        if (this.cursorRow === this.scrollTop) {
          this.scrollDown(1)
        } else if (this.cursorRow > 0) {
          this.cursorRow--
        }
        break
      case 'c': // RIS (full reset)
        this.reset()
        break
      default:
        break
    }
  }

  private handleOsc(payload: string) {
    const semi = payload.indexOf(';')
    if (semi < 0) return
    const cmd = payload.slice(0, semi)
    if (cmd === '0' || cmd === '2') {
      this.title = payload.slice(semi + 1)
    }
    // OSC 7501 (Core status) and other OSCs are consumed silently.
  }

  private putChar(ch: string, cp: number) {
    // Combining marks and ZWJ join onto the preceding glyph instead of
    // occupying their own cell (not a full grapheme-cluster implementation).
    if (/\p{Mark}/u.test(ch) || cp === 0x200d) {
      const row = this.grid[this.cursorRow]
      let i = this.pendingWrap ? this.cursorCol : this.cursorCol - 1
      if (row[i]?.width === 0) i--
      if (i >= 0) row[i] = { ...row[i], ch: row[i].ch + ch }
      return
    }
    const width = isWideCodePoint(cp) ? 2 : 1
    if (this.pendingWrap) {
      this.pendingWrap = false
      if (this.autoWrap) {
        this.cursorCol = 0
        this.lineFeed()
      }
    }
    if (width === 2 && this.cursorCol === this.cols - 1) {
      if (this.autoWrap) {
        this.grid[this.cursorRow][this.cursorCol] = blankCell(this.styleKey)
        this.cursorCol = 0
        this.lineFeed()
      } else {
        return
      }
    }

    const row = this.grid[this.cursorRow]
    // Clean up any wide glyph being overwritten
    if (row[this.cursorCol].width === 0 && this.cursorCol > 0) {
      row[this.cursorCol - 1] = blankCell()
    }
    if (row[this.cursorCol].width === 2 && this.cursorCol + 1 < this.cols) {
      row[this.cursorCol + 1] = blankCell()
    }

    row[this.cursorCol] = { ch, width, styleKey: this.styleKey }
    if (width === 2 && this.cursorCol + 1 < this.cols) {
      if (row[this.cursorCol + 1].width === 2 && this.cursorCol + 2 < this.cols) {
        row[this.cursorCol + 2] = blankCell()
      }
      row[this.cursorCol + 1] = { ch: '', width: 0, styleKey: this.styleKey }
    }

    if (this.cursorCol + width >= this.cols) {
      if (this.autoWrap) {
        this.cursorCol = this.cols - 1
        this.pendingWrap = true
      }
    } else {
      this.cursorCol += width
    }
  }

  private lineFeed() {
    this.pendingWrap = false
    if (this.cursorRow === this.scrollBottom) {
      this.scrollUp(1)
    } else if (this.cursorRow < this.rows - 1) {
      this.cursorRow++
    }
  }

  private scrollUp(n: number) {
    const count = Math.max(1, Math.min(n, this.scrollBottom - this.scrollTop + 1))
    const captureScrollback = !this.altScreen && this.scrollTop === 0 && this.scrollBottom === this.rows - 1
    for (let i = 0; i < count; i++) {
      const evicted = this.grid[this.scrollTop]
      if (captureScrollback && this.maxScrollback > 0) {
        this.scrollback.push(rowToSgr(evicted))
        if (this.scrollback.length > this.maxScrollback) {
          this.scrollback.splice(0, this.scrollback.length - this.maxScrollback)
        }
      }
      for (let r = this.scrollTop; r < this.scrollBottom; r++) {
        this.grid[r] = this.grid[r + 1]
      }
      this.grid[this.scrollBottom] = makeRow(this.cols)
    }
  }

  private scrollDown(n: number) {
    const count = Math.max(1, Math.min(n, this.scrollBottom - this.scrollTop + 1))
    for (let i = 0; i < count; i++) {
      for (let r = this.scrollBottom; r > this.scrollTop; r--) {
        this.grid[r] = this.grid[r - 1]
      }
      this.grid[this.scrollTop] = makeRow(this.cols)
    }
  }

  private saveCursor() {
    this.savedCursor = {
      row: this.cursorRow,
      col: this.cursorCol,
      style: cloneStyle(this.style),
      styleKey: this.styleKey,
      pendingWrap: this.pendingWrap,
    }
  }

  private restoreCursor() {
    if (!this.savedCursor) return
    this.cursorRow = Math.min(this.rows - 1, this.savedCursor.row)
    this.cursorCol = Math.min(this.cols - 1, this.savedCursor.col)
    this.style = cloneStyle(this.savedCursor.style)
    this.styleKey = this.savedCursor.styleKey
    this.pendingWrap = this.savedCursor.pendingWrap
  }

  private enterAltScreen(saveCur: boolean) {
    if (this.altScreen) return
    if (saveCur) {
      this.savedMainCursor = {
        row: this.cursorRow,
        col: this.cursorCol,
        style: cloneStyle(this.style),
        styleKey: this.styleKey,
        pendingWrap: this.pendingWrap,
      }
    }
    this.savedMainGrid = this.grid
    this.altScreen = true
    this.grid = this.createGrid(this.cols, this.rows)
    this.cursorRow = 0
    this.cursorCol = 0
    this.pendingWrap = false
    this.scrollTop = 0
    this.scrollBottom = this.rows - 1
  }

  private leaveAltScreen(restoreCur: boolean) {
    if (!this.altScreen) return
    this.altScreen = false
    if (this.savedMainGrid) {
      // Adapt main grid if terminal resized while in alt screen.
      const prev = this.savedMainGrid
      const next = this.createGrid(this.cols, this.rows)
      const rr = Math.min(prev.length, this.rows)
      for (let r = 0; r < rr; r++) {
        const cc = Math.min(prev[r].length, this.cols)
        for (let c = 0; c < cc; c++) next[r][c] = prev[r][c]
      }
      this.grid = next
      this.savedMainGrid = null
      for (const row of this.grid) this.repairWideCells(row)
    } else {
      this.grid = this.createGrid(this.cols, this.rows)
    }
    this.scrollTop = 0
    this.scrollBottom = this.rows - 1
    if (restoreCur && this.savedMainCursor) {
      this.cursorRow = Math.min(this.rows - 1, this.savedMainCursor.row)
      this.cursorCol = Math.min(this.cols - 1, this.savedMainCursor.col)
      this.style = cloneStyle(this.savedMainCursor.style)
      this.styleKey = this.savedMainCursor.styleKey
      this.pendingWrap = this.savedMainCursor.pendingWrap
      this.savedMainCursor = null
    }
  }

  private handleCsi(rawParams: string, final: string) {
    // Private mode prefix ('?', '>', '<', '=')
    if (rawParams.startsWith('?')) {
      const body = rawParams.slice(1)
      if (final === 'h' || final === 'l') {
        const set = final === 'h'
        for (const p of body.split(';')) {
          const mode = parseInt(p, 10)
          if (Number.isNaN(mode)) continue
          this.setPrivateMode(mode, set)
        }
      }
      return
    }
    if (rawParams.startsWith('>') || rawParams.startsWith('<') || rawParams.startsWith('=')) {
      return
    }

    if (final === 'm') {
      this.applySgr(rawParams)
      return
    }

    const nums = rawParams === '' ? [] : rawParams.split(';').map((x) => (x === '' ? 0 : parseInt(x, 10) || 0))
    const p1 = (def: number) => (nums.length > 0 && nums[0] > 0 ? nums[0] : def)
    const p2 = (def: number) => (nums.length > 1 && nums[1] > 0 ? nums[1] : def)

    switch (final) {
      case 'A': // CUU
        this.pendingWrap = false
        // Stop at the top margin only when the cursor is inside the scroll
        // region; above it the clamp is the screen edge.
        this.cursorRow = Math.max(this.cursorRow >= this.scrollTop ? this.scrollTop : 0, this.cursorRow - p1(1))
        break
      case 'B': // CUD
        this.pendingWrap = false
        this.cursorRow = Math.min(this.cursorRow <= this.scrollBottom ? this.scrollBottom : this.rows - 1, this.cursorRow + p1(1))
        break
      case 'C': // CUF
        this.pendingWrap = false
        this.cursorCol = Math.min(this.cols - 1, this.cursorCol + p1(1))
        break
      case 'D': // CUB
        this.pendingWrap = false
        this.cursorCol = Math.max(0, this.cursorCol - p1(1))
        break
      case 'E': // CNL
        this.pendingWrap = false
        this.cursorRow = Math.min(this.cursorRow <= this.scrollBottom ? this.scrollBottom : this.rows - 1, this.cursorRow + p1(1))
        this.cursorCol = 0
        break
      case 'F': // CPL
        this.pendingWrap = false
        this.cursorRow = Math.max(this.cursorRow >= this.scrollTop ? this.scrollTop : 0, this.cursorRow - p1(1))
        this.cursorCol = 0
        break
      case 'G': // CHA
      case '`': // HPA
        this.pendingWrap = false
        this.cursorCol = Math.max(0, Math.min(this.cols - 1, p1(1) - 1))
        break
      case 'd': // VPA
        this.pendingWrap = false
        this.cursorRow = Math.max(0, Math.min(this.rows - 1, p1(1) - 1))
        break
      case 'H': // CUP
      case 'f': // HVP
        this.pendingWrap = false
        this.cursorRow = Math.max(0, Math.min(this.rows - 1, p1(1) - 1))
        this.cursorCol = Math.max(0, Math.min(this.cols - 1, p2(1) - 1))
        break
      case 'J': {
        // ED
        const mode = nums[0] ?? 0
        this.eraseDisplay(mode)
        break
      }
      case 'K': {
        // EL
        const mode = nums[0] ?? 0
        this.eraseLine(mode)
        break
      }
      case 'X': {
        // ECH
        const n = p1(1)
        const row = this.grid[this.cursorRow]
        for (let c = this.cursorCol; c < Math.min(this.cols, this.cursorCol + n); c++) {
          row[c] = blankCell(this.eraseBgStyle())
        }
        this.repairWideCells(row, this.eraseBgStyle())
        break
      }
      case 'L': {
        // IL (insert lines)
        if (this.cursorRow >= this.scrollTop && this.cursorRow <= this.scrollBottom) {
          const n = Math.min(p1(1), this.scrollBottom - this.cursorRow + 1)
          for (let i = 0; i < n; i++) {
            for (let r = this.scrollBottom; r > this.cursorRow; r--) {
              this.grid[r] = this.grid[r - 1]
            }
            this.grid[this.cursorRow] = makeRow(this.cols, this.eraseBgStyle())
          }
        }
        break
      }
      case 'M': {
        // DL (delete lines)
        if (this.cursorRow >= this.scrollTop && this.cursorRow <= this.scrollBottom) {
          const n = Math.min(p1(1), this.scrollBottom - this.cursorRow + 1)
          for (let i = 0; i < n; i++) {
            for (let r = this.cursorRow; r < this.scrollBottom; r++) {
              this.grid[r] = this.grid[r + 1]
            }
            this.grid[this.scrollBottom] = makeRow(this.cols, this.eraseBgStyle())
          }
        }
        break
      }
      case '@': {
        // ICH (insert blanks)
        const n = Math.min(p1(1), this.cols - this.cursorCol)
        const row = this.grid[this.cursorRow]
        for (let c = this.cols - 1; c >= this.cursorCol + n; c--) {
          row[c] = row[c - n]
        }
        for (let c = this.cursorCol; c < this.cursorCol + n; c++) {
          row[c] = blankCell(this.eraseBgStyle())
        }
        this.repairWideCells(row, this.eraseBgStyle())
        break
      }
      case 'P': {
        // DCH (delete chars)
        const n = Math.min(p1(1), this.cols - this.cursorCol)
        const row = this.grid[this.cursorRow]
        for (let c = this.cursorCol; c < this.cols - n; c++) {
          row[c] = row[c + n]
        }
        for (let c = this.cols - n; c < this.cols; c++) {
          row[c] = blankCell(this.eraseBgStyle())
        }
        this.repairWideCells(row, this.eraseBgStyle())
        break
      }
      case 'S': // SU
        this.scrollUp(p1(1))
        break
      case 'T': // SD
        this.scrollDown(p1(1))
        break
      case 'r': {
        // DECSTBM
        const top = Math.max(0, p1(1) - 1)
        const bot = Math.min(this.rows - 1, p2(this.rows) - 1)
        if (top < bot) {
          this.scrollTop = top
          this.scrollBottom = bot
        } else {
          this.scrollTop = 0
          this.scrollBottom = this.rows - 1
        }
        this.cursorRow = 0
        this.cursorCol = 0
        this.pendingWrap = false
        break
      }
      case 's':
        this.saveCursor()
        break
      case 'u':
        this.restoreCursor()
        break
      default:
        break
    }
  }

  private setPrivateMode(mode: number, set: boolean) {
    switch (mode) {
      case 1:
        this.appCursorKeys = set
        break
      case 7:
        this.autoWrap = set
        break
      case 25:
        this.cursorVisible = set
        break
      case 47:
      case 1047:
        if (set) this.enterAltScreen(false)
        else this.leaveAltScreen(false)
        break
      case 1049:
        if (set) this.enterAltScreen(true)
        else this.leaveAltScreen(true)
        break
      case 2004:
        this.bracketedPaste = set
        break
      case 2026:
        if (this.syncOutput && !set) this.syncFrameSeq++
        this.syncOutput = set
        break
      case 9001:
        this.win32InputMode = set
        break
      default:
        break
    }
  }

  private eraseBgStyle(): string {
    return this.style.bg ? this.style.bg : ''
  }

  private eraseDisplay(mode: number) {
    const bg = this.eraseBgStyle()
    if (mode === 0) {
      this.eraseLine(0)
      for (let r = this.cursorRow + 1; r < this.rows; r++) {
        this.grid[r] = makeRow(this.cols, bg)
      }
    } else if (mode === 1) {
      for (let r = 0; r < this.cursorRow; r++) {
        this.grid[r] = makeRow(this.cols, bg)
      }
      this.eraseLine(1)
    } else if (mode === 2) {
      for (let r = 0; r < this.rows; r++) {
        this.grid[r] = makeRow(this.cols, bg)
      }
    } else if (mode === 3) {
      this.scrollback = []
    }
  }

  private eraseLine(mode: number) {
    const bg = this.eraseBgStyle()
    const row = this.grid[this.cursorRow]
    if (mode === 0) {
      for (let c = this.cursorCol; c < this.cols; c++) row[c] = blankCell(bg)
      this.repairWideCells(row, bg)
    } else if (mode === 1) {
      for (let c = 0; c <= this.cursorCol; c++) row[c] = blankCell(bg)
      this.repairWideCells(row, bg)
    } else if (mode === 2) {
      this.grid[this.cursorRow] = makeRow(this.cols, bg)
    }
  }

  /** Replace orphaned wide-cell halves (lead without tail, tail without lead). */
  private repairWideCells(row: VtCell[], style = '') {
    for (let i = 0; i < row.length; i++) {
      if (row[i].width === 2 && row[i + 1]?.width !== 0) row[i] = blankCell(style)
      else if (row[i].width === 0 && row[i - 1]?.width !== 2) row[i] = blankCell(style)
    }
  }

  private applySgr(raw: string) {
    if (raw === '' || raw === '0') {
      this.style = cloneStyle(DEFAULT_STYLE)
      this.styleKey = ''
      return
    }
    // Support both ';' and ':' separators (e.g. 38:2::r:g:b or 38;2;r;g;b).
    const tokens = raw.split(';')
    for (let i = 0; i < tokens.length; i++) {
      const tok = tokens[i]
      if (tok.includes(':')) {
        const sub = tok.split(':').map((x) => parseInt(x, 10) || 0)
        if (sub[0] === 4) this.style.underline = sub[1] !== 0
        else this.applyExtendedColor(sub[0], sub.slice(1))
        continue
      }
      const n = tok === '' ? 0 : parseInt(tok, 10)
      if (Number.isNaN(n)) continue
      switch (n) {
        case 0:
          this.style = cloneStyle(DEFAULT_STYLE)
          break
        case 1:
          this.style.bold = true
          break
        case 2:
          this.style.dim = true
          break
        case 3:
          this.style.italic = true
          break
        case 4:
          this.style.underline = true
          break
        case 7:
          this.style.inverse = true
          break
        case 9:
          this.style.strike = true
          break
        case 22:
          this.style.bold = false
          this.style.dim = false
          break
        case 23:
          this.style.italic = false
          break
        case 24:
          this.style.underline = false
          break
        case 27:
          this.style.inverse = false
          break
        case 29:
          this.style.strike = false
          break
        case 39:
          this.style.fg = null
          break
        case 49:
          this.style.bg = null
          break
        case 38:
        case 48:
        case 58: {
          // 58 is underline color: consume its operands like 38/48 but don't
          // assign them — the rendition model has no underline color channel.
          const kind = parseInt(tokens[i + 1] ?? '', 10)
          if (kind === 5 && i + 2 < tokens.length) {
            const idx = Math.max(0, Math.min(255, parseInt(tokens[i + 2], 10) || 0))
            if (n === 38) this.style.fg = `38;5;${idx}`
            else if (n === 48) this.style.bg = `48;5;${idx}`
            i += 2
          } else if (kind === 2 && i + 4 < tokens.length) {
            const r = Math.max(0, Math.min(255, parseInt(tokens[i + 2], 10) || 0))
            const g = Math.max(0, Math.min(255, parseInt(tokens[i + 3], 10) || 0))
            const b = Math.max(0, Math.min(255, parseInt(tokens[i + 4], 10) || 0))
            if (n === 38) this.style.fg = `38;2;${r};${g};${b}`
            else if (n === 48) this.style.bg = `48;2;${r};${g};${b}`
            i += 4
          } else if (kind === 5 || kind === 2) {
            // Incomplete color operands: consume the remainder so the partial
            // params aren't reinterpreted as separate SGR codes.
            i = tokens.length
          }
          break
        }
        default:
          if ((n >= 30 && n <= 37) || (n >= 90 && n <= 97)) {
            this.style.fg = String(n)
          } else if ((n >= 40 && n <= 47) || (n >= 100 && n <= 107)) {
            this.style.bg = String(n)
          }
          break
      }
    }
    this.styleKey = computeStyleKey(this.style)
  }

  private applyExtendedColor(base: number, args: number[]) {
    if (base !== 38 && base !== 48) return
    const kind = args[0]
    if (kind === 5 && args.length >= 2) {
      const idx = Math.max(0, Math.min(255, args[1]))
      if (base === 38) this.style.fg = `38;5;${idx}`
      else this.style.bg = `48;5;${idx}`
    } else if (kind === 2) {
      // ISO 8613-6 may include a color-space id: 38:2:<cs>:r:g:b or 38:2:r:g:b
      const offset = args.length >= 5 ? 2 : 1
      if (args.length >= offset + 3) {
        const r = Math.max(0, Math.min(255, args[offset]))
        const g = Math.max(0, Math.min(255, args[offset + 1]))
        const b = Math.max(0, Math.min(255, args[offset + 2]))
        if (base === 38) this.style.fg = `38;2;${r};${g};${b}`
        else this.style.bg = `48;2;${r};${g};${b}`
      }
    }
  }

  /** Returns visible grid lines as plain text (used for secret-prompt detection). */
  visiblePlainText(): string {
    return this.grid.map((row) => rowToPlain(row)).join('\n')
  }

  /**
   * Renders scrollback (when on main screen) plus the visible grid as SGR lines,
   * optionally inverting the active cursor cell in interactive mode.
   */
  renderSgrText(opts: { includeScrollback?: boolean; maxScrollback?: number; showCursor?: boolean } = {}): string {
    const lines: string[] = []
    if (!this.altScreen && opts.includeScrollback !== false && this.scrollback.length > 0) {
      const cap = opts.maxScrollback ?? 300
      const start = Math.max(0, this.scrollback.length - cap)
      for (let i = start; i < this.scrollback.length; i++) {
        lines.push(this.scrollback[i])
      }
    }

    const highlightCursor = Boolean(opts.showCursor && this.cursorVisible)
    // Trim trailing completely blank lines on main screen when cursor is above them,
    // while keeping the full grid height on alt-screen full-screen TUIs.
    let lastRow = this.rows - 1
    if (!this.altScreen) {
      while (lastRow > this.cursorRow && rowToPlain(this.grid[lastRow]) === '' && this.rowHasNoStyle(this.grid[lastRow])) {
        lastRow--
      }
    }

    for (let r = 0; r <= lastRow; r++) {
      if (highlightCursor && r === this.cursorRow) {
        lines.push(this.rowWithCursorSgr(this.grid[r], this.cursorCol))
      } else {
        lines.push(rowToSgr(this.grid[r]))
      }
    }
    return lines.join('\n')
  }

  private rowHasNoStyle(row: VtCell[]): boolean {
    for (let c = 0; c < row.length; c++) {
      if (row[c].styleKey !== '') return false
    }
    return true
  }

  private rowWithCursorSgr(row: VtCell[], col: number): string {
    const copy = row.slice()
    let i = col
    // A cursor parked on a wide continuation highlights the leading cell.
    if (i >= 0 && i < copy.length && copy[i].width === 0 && i > 0) i--
    if (i >= 0 && i < copy.length) {
      const cur = copy[i]
      // Canonical keys emit SGR 1-4 first, then 7, then strike/colors — a
      // bare `includes('7')` would match a `38;5;7` palette index.
      const inverted = cur.styleKey
        ? /^(?:[1-4];)*7(?:;|$)/.test(cur.styleKey)
          ? `${cur.styleKey};27` // toggle an already-inverse cell back off
          : `${cur.styleKey};7`
        : '7'
      copy[i] = { ...cur, styleKey: inverted }
    }
    return rowToSgr(copy, false).replace(/ +$/, '')
  }
}

/** Encodes a Uint8Array into standard base64 safely (chunked to avoid stack limits). */
export function bytesToBase64(bytes: Uint8Array): string {
  let binary = ''
  const chunk = 0x8000
  for (let i = 0; i < bytes.length; i += chunk) {
    binary += String.fromCharCode(...bytes.subarray(i, i + chunk))
  }
  return btoa(binary)
}

/** Decodes a standard base64 string into a Uint8Array. */
export function base64ToBytes(b64: string): Uint8Array {
  if (!b64) return new Uint8Array(0)
  const binary = atob(b64)
  const out = new Uint8Array(binary.length)
  for (let i = 0; i < binary.length; i++) {
    out[i] = binary.charCodeAt(i) & 0xff
  }
  return out
}

const utf8Encoder = new TextEncoder()

/** Encodes a named shortcut key button into raw VT bytes for interactive attach. */
export function encodeKeyNameToVt(key: string, appCursorKeys = false): Uint8Array {
  const k = key.trim().toLowerCase()
  const arrowPrefix = appCursorKeys ? '\x1bO' : '\x1b['
  switch (k) {
    case 'enter':
    case 'return':
      return new Uint8Array([0x0d])
    case 'esc':
    case 'escape':
      return new Uint8Array([0x1b])
    case 'tab':
      return new Uint8Array([0x09])
    case 'shift+tab':
      return utf8Encoder.encode('\x1b[Z')
    case 'backspace':
      return new Uint8Array([0x7f])
    case 'delete':
      return utf8Encoder.encode('\x1b[3~')
    case 'up':
      return utf8Encoder.encode(`${arrowPrefix}A`)
    case 'down':
      return utf8Encoder.encode(`${arrowPrefix}B`)
    case 'right':
      return utf8Encoder.encode(`${arrowPrefix}C`)
    case 'left':
      return utf8Encoder.encode(`${arrowPrefix}D`)
    case 'home':
      return utf8Encoder.encode(`${arrowPrefix}H`)
    case 'end':
      return utf8Encoder.encode(`${arrowPrefix}F`)
    case 'pageup':
      return utf8Encoder.encode('\x1b[5~')
    case 'pagedown':
      return utf8Encoder.encode('\x1b[6~')
    case 'space':
      return new Uint8Array([0x20])
    default:
      if (k.startsWith('ctrl+') && k.length === 6) {
        const ch = k.charCodeAt(5)
        if (ch >= 0x61 && ch <= 0x7a) {
          return new Uint8Array([ch - 0x60])
        }
      }
      if (k.startsWith('alt+') && k.length === 5) {
        return utf8Encoder.encode(`\x1b${k[4]}`)
      }
      return utf8Encoder.encode(key)
  }
}

/**
 * Encodes a browser KeyboardEvent into raw VT bytes for interactive attach.
 * Returns null when the event is a bare modifier or browser shortcut that
 * should not be sent to the PTY.
 */
export function encodeKeyboardEventToVt(e: KeyboardEvent, appCursorKeys = false): Uint8Array | null {
  if (e.isComposing || e.metaKey) return null
  const key = e.key
  if (key === 'Shift' || key === 'Control' || key === 'Alt' || key === 'Meta' || key === 'CapsLock') {
    return null
  }
  const arrowPrefix = appCursorKeys ? '\x1bO' : '\x1b['

  if (e.ctrlKey && !e.altKey) {
    if (key.length === 1) {
      const lower = key.toLowerCase()
      const code = lower.charCodeAt(0)
      if (code >= 0x61 && code <= 0x7a) {
        // Keep browser copy/paste if Shift is also held (Ctrl+Shift+C/V)
        if (e.shiftKey && (lower === 'c' || lower === 'v')) return null
        return new Uint8Array([code - 0x60])
      }
      if (key === '[') return new Uint8Array([0x1b])
      if (key === '\\') return new Uint8Array([0x1c])
      if (key === ']') return new Uint8Array([0x1d])
      if (key === ' ') return new Uint8Array([0x00])
    }
    return null
  }

  switch (key) {
    case 'Enter':
      return new Uint8Array([0x0d])
    case 'Backspace':
      return new Uint8Array([0x7f])
    case 'Tab':
      return e.shiftKey ? utf8Encoder.encode('\x1b[Z') : new Uint8Array([0x09])
    case 'Escape':
      return new Uint8Array([0x1b])
    case 'ArrowUp':
      return utf8Encoder.encode(`${arrowPrefix}A`)
    case 'ArrowDown':
      return utf8Encoder.encode(`${arrowPrefix}B`)
    case 'ArrowRight':
      return utf8Encoder.encode(`${arrowPrefix}C`)
    case 'ArrowLeft':
      return utf8Encoder.encode(`${arrowPrefix}D`)
    case 'Home':
      return utf8Encoder.encode(`${arrowPrefix}H`)
    case 'End':
      return utf8Encoder.encode(`${arrowPrefix}F`)
    case 'Delete':
      return utf8Encoder.encode('\x1b[3~')
    case 'PageUp':
      return utf8Encoder.encode('\x1b[5~')
    case 'PageDown':
      return utf8Encoder.encode('\x1b[6~')
    default:
      break
  }

  if ([...key].length === 1) {
    // AltGraph produces a printable char that must not be ESC-prefixed; Ctrl+Alt
    // on some layouts is AltGraph, so skip the alt branch whenever Ctrl is held.
    if (e.altKey && !e.ctrlKey && !e.getModifierState?.('AltGraph')) return utf8Encoder.encode(`\x1b${key}`)
    return utf8Encoder.encode(key)
  }
  return null
}
