import { describe, expect, it } from 'vitest'
import {
  VtEmulator,
  base64ToBytes,
  bytesToBase64,
  encodeKeyNameToVt,
  encodeKeyboardEventToVt,
} from './vtEmulator'

describe('VtEmulator', () => {
  it('renders cursor positioning, SGR colors, and erase sequences', () => {
    const vt = new VtEmulator(20, 4)
    vt.writeText('\x1b[1;32mHello\x1b[0m\r\nWorld\x1b[1;1H\x1b[31mHi\x1b[0m\x1b[K')
    const plain = vt.visiblePlainText().split('\n')
    expect(plain[0]).toBe('Hi')
    expect(plain[1]).toBe('World')

    const sgr = vt.renderSgrText({ includeScrollback: false })
    expect(sgr).toContain('\x1b[31mHi\x1b[0m')
    expect(sgr).toContain('World')
  })

  it('aborts incomplete escape sequences on CAN (0x18) before observer replacement paint', () => {
    const vt = new VtEmulator(20, 4)
    // Start an unfinished CSI sequence, then send CAN + clear + fresh paint.
    vt.writeText('old text\x1b[38;2;255')
    vt.writeBytes(new Uint8Array([0x18]))
    vt.writeText('\x1b[2J\x1b[1;1HFresh grid')
    expect(vt.visiblePlainText().split('\n')[0]).toBe('Fresh grid')
  })

  it('handles alternate screen (?1049h/l), bracketed paste (?2004h/l), and DECCKM (?1h/l)', () => {
    const vt = new VtEmulator(30, 5)
    vt.writeText('main prompt $ ')
    expect(vt.altScreen).toBe(false)
    expect(vt.bracketedPaste).toBe(false)
    expect(vt.appCursorKeys).toBe(false)

    vt.writeText('\x1b[?1049h\x1b[?2004h\x1b[?1h\x1b[1;1HFullscreen TUI')
    expect(vt.altScreen).toBe(true)
    expect(vt.bracketedPaste).toBe(true)
    expect(vt.appCursorKeys).toBe(true)
    expect(vt.visiblePlainText()).toContain('Fullscreen TUI')
    expect(vt.visiblePlainText()).not.toContain('main prompt')

    vt.writeText('\x1b[?1049l\x1b[?2004l\x1b[?1l')
    expect(vt.altScreen).toBe(false)
    expect(vt.bracketedPaste).toBe(false)
    expect(vt.appCursorKeys).toBe(false)
    expect(vt.visiblePlainText()).toContain('main prompt $')
  })

  it('decodes split UTF-8 multi-byte characters cleanly across chunks and handles wide CJK cells', () => {
    const vt = new VtEmulator(20, 3)
    const full = new TextEncoder().encode('にほんご')
    // Split right in the middle of a 3-byte UTF-8 sequence.
    vt.writeBytes(full.subarray(0, 2))
    vt.writeBytes(full.subarray(2, 5))
    vt.writeBytes(full.subarray(5))
    expect(vt.visiblePlainText().split('\n')[0]).toBe('にほんご')
    expect(vt.cursorCol).toBe(8) // 4 wide chars * 2 cells
  })

  it('captures scrollback on main screen and preserves OSC title without leaking OSC 7501', () => {
    const vt = new VtEmulator(20, 2, 10)
    vt.writeText('\x1b]2;Agent Title\x07\x1b]7501;state=working\x1b\\line1\r\nline2\r\nline3')
    expect(vt.title).toBe('Agent Title')
    expect(vt.visiblePlainText()).toBe('line2\nline3')
    expect(vt.renderSgrText({ includeScrollback: true })).toBe('line1\nline2\nline3')
  })

  it('round-trips base64 binary payloads and encodes keys honoring DECCKM', () => {
    const raw = new Uint8Array([0, 1, 24, 27, 91, 65, 255])
    expect([...base64ToBytes(bytesToBase64(raw))]).toEqual([...raw])

    expect(new TextDecoder().decode(encodeKeyNameToVt('up', false))).toBe('\x1b[A')
    expect(new TextDecoder().decode(encodeKeyNameToVt('up', true))).toBe('\x1bOA')
    expect([...encodeKeyNameToVt('ctrl+c')]).toEqual([3])

    const ev = new KeyboardEvent('keydown', { key: 'ArrowDown' })
    expect(new TextDecoder().decode(encodeKeyboardEventToVt(ev, true)!)).toBe('\x1bOB')
    const ctrlD = new KeyboardEvent('keydown', { key: 'd', ctrlKey: true })
    expect([...encodeKeyboardEventToVt(ctrlD, false)!]).toEqual([4])
  })

  it('clamps vertical cursor moves at scroll margins only inside the region', () => {
    const vt = new VtEmulator(20, 8)
    vt.writeText('\x1b[3;6r') // DECSTBM: rows 3..6 → scrollTop=2, scrollBottom=5

    // Cursor above the region clamps at the screen edge, not the top margin.
    vt.writeText('\x1b[2;4H\x1b[A')
    expect(vt.cursorRow).toBe(0)
    vt.writeText('\x1b[2;4H\x1b[F')
    expect(vt.cursorRow).toBe(0)

    // Cursor below the region clamps at the screen edge, not the bottom margin.
    vt.writeText('\x1b[7;4H\x1b[B')
    expect(vt.cursorRow).toBe(7)
    vt.writeText('\x1b[7;4H\x1b[E')
    expect(vt.cursorRow).toBe(7)

    // Cursor inside the region still stops at the margins.
    vt.writeText('\x1b[3;4H\x1b[2A')
    expect(vt.cursorRow).toBe(2)
    vt.writeText('\x1b[6;4H\x1b[2B')
    expect(vt.cursorRow).toBe(5)
    vt.writeText('\x1b[4;4H\x1b[5A')
    expect(vt.cursorRow).toBe(2)
    vt.writeText('\x1b[4;4H\x1b[5E')
    expect(vt.cursorRow).toBe(5)
  })

  it('ignores CSI sequences containing intermediate bytes instead of misparsing them', () => {
    const vt = new VtEmulator(20, 3)
    // CSI 1 SP G (intermediate byte before the final) must not run CHA —
    // the old path read the param and moved the cursor to col 0.
    vt.writeText('AB\x1b[1 GC')
    expect(vt.visiblePlainText().split('\n')[0]).toBe('ABC')
    // A valid CSI right after still works.
    vt.writeText('\x1b[1;1HZ')
    expect(vt.visiblePlainText().split('\n')[0]).toBe('ZBC')
  })

  it('recovers to ground after a DCS terminated across a repeated ESC', () => {
    const vt = new VtEmulator(20, 3)
    // DCS payload interrupted by ESC ESC \ : the doubled ESC must not eat the ST.
    vt.writeText('A\x1bPpayload\x1b\x1b\\B')
    expect(vt.visiblePlainText().split('\n')[0]).toBe('AB')
  })

  it('does not leak replacement characters when RIS lands mid-UTF-8 sequence', () => {
    const vt = new VtEmulator(20, 3)
    const encoder = new TextEncoder()
    vt.writeText('discard me')
    vt.writeBytes(encoder.encode('€').subarray(0, 2)) // incomplete 3-byte sequence held by the decoder
    vt.writeText('\x1bc') // RIS must clear the grid AND drop pending multibyte state
    vt.writeBytes(encoder.encode('ok'))
    expect(vt.visiblePlainText().split('\n')[0]).toBe('ok')
  })

  it('keeps combining marks on the base glyph cell without advancing columns', () => {
    const vt = new VtEmulator(20, 3)
    vt.writeText('e\u0301x') // e + combining acute + x
    expect(vt.visiblePlainText().split('\n')[0]).toBe('e\u0301x')
    expect(vt.cursorCol).toBe(2)
  })

  it('keeps a VS16 emoji variation selector on the base glyph cell', () => {
    const vt = new VtEmulator(20, 3)
    vt.writeText('✈️x')
    expect(vt.visiblePlainText().split('\n')[0]).toBe('✈️x')
    expect(vt.cursorCol).toBe(2)
  })

  it('maps SGR 4:n colon underline styles without touching colors', () => {
    const vt = new VtEmulator(20, 3)
    vt.writeText('\x1b[4:3mX\x1b[4:0mY')
    expect(vt.renderSgrText({ includeScrollback: false }).split('\n')[0]).toBe('\x1b[4mX\x1b[0mY')
  })

  it('highlights the leading cell when the cursor sits on a wide continuation', () => {
    const vt = new VtEmulator(10, 3)
    vt.writeText('AあB\x1b[3G')
    expect(vt.cursorCol).toBe(2)
    expect(vt.renderSgrText({ showCursor: true }).split('\n')[0]).toBe('A\x1b[7mあ\x1b[0mB')
  })

  it('highlights the cursor cell: 38;5;7 is not inverse, real inverse toggles off', () => {
    const vt = new VtEmulator(10, 2)
    vt.writeText('\x1b[38;5;7mX\x1b[0m \x1b[7mY')
    // Cursor on the palette-colored X: palette index 7 must not be mistaken
    // for SGR inverse, so ;7 is appended.
    vt.writeText('\x1b[1G')
    expect(vt.renderSgrText({ showCursor: true })).toContain('\x1b[38;5;7;7m')
    // Cursor on the genuinely inverse Y: ;27 appended to toggle it back off.
    vt.writeText('\x1b[3G')
    expect(vt.renderSgrText({ showCursor: true })).toContain('7;27m')
  })

  it('repairs wide-cell halves after DCH deletes across a CJK glyph', () => {
    const vt = new VtEmulator(10, 3)
    vt.writeText('AあB')
    // Cursor on B (col 3): delete it, leaving あ alone, then erase must not
    // leave a dangling continuation cell.
    vt.writeText('\x1b[4G\x1b[P')
    expect(vt.visiblePlainText().split('\n')[0]).toBe('Aあ')
    vt.writeText('\x1b[2G\x1b[P') // delete the あ lead cell
    const line = vt.visiblePlainText().split('\n')[0]
    expect(line).toBe('A')
    expect(vt.renderSgrText({ includeScrollback: false })).not.toContain('あ')
  })

  it('consumes SGR 58 underline-color operands without changing rendition', () => {
    const vt = new VtEmulator(20, 3)
    vt.writeText('\x1b[31;58;2;1;2;3mX\x1b[0m')
    const sgr = vt.renderSgrText({ includeScrollback: false })
    expect(sgr).toContain('\x1b[31mX')
    expect(sgr).not.toContain('58')
    // Incomplete operands are swallowed, not reinterpreted as SGRs.
    vt.reset()
    vt.writeText('\x1b[58;2mY')
    expect(vt.renderSgrText({ includeScrollback: false })).toContain('Y')
    expect(vt.renderSgrText({ includeScrollback: false })).not.toContain('\x1b[2mY')
  })

  it('encodes AltGraph output as the printable char and astral keys as UTF-8', () => {
    // AltGr on e.g. a German layout: key '@' with ctrl+alt (AltGraph) must NOT
    // become ESC@ — it is printable text.
    const altGr = new KeyboardEvent('keydown', { key: '@', ctrlKey: true, altKey: true })
    expect(new TextDecoder().decode(encodeKeyboardEventToVt(altGr, false)!)).toBe('@')

    // A plain Alt+x chord still sends ESC-prefixed x.
    const altX = new KeyboardEvent('keydown', { key: 'x', altKey: true })
    expect(new TextDecoder().decode(encodeKeyboardEventToVt(altX, false)!)).toBe('\x1bx')

    // Astral printable characters (surrogate pairs) go through as UTF-8.
    const emoji = new KeyboardEvent('keydown', { key: '😀' })
    expect(new TextDecoder().decode(encodeKeyboardEventToVt(emoji, false)!)).toBe('😀')
  })

  it('tracks DEC 2026 synchronized output (?2026h / ?2026l) and clears on CAN/reset', () => {
    const vt = new VtEmulator(40, 5)
    expect(vt.syncOutput).toBe(false)
    expect(vt.syncFrameSeq).toBe(0)

    // Unpaired ?2026l (e.g. Core initial paint header) does not bump syncFrameSeq.
    vt.writeText('\x1b[?2026lhello')
    expect(vt.syncOutput).toBe(false)
    expect(vt.syncFrameSeq).toBe(0)

    // ?2026h enters sync mode; ?2026l completes a frame and increments syncFrameSeq.
    vt.writeText('\x1b[?2026h\x1b[2J\x1b[1;1Hpartial')
    expect(vt.syncOutput).toBe(true)
    expect(vt.syncFrameSeq).toBe(0)

    vt.writeText(' done\x1b[?2026l')
    expect(vt.syncOutput).toBe(false)
    expect(vt.syncFrameSeq).toBe(1)
    expect(vt.visiblePlainText().split('\n')[0]).toBe('partial done')

    // CAN (0x18) aborts an open sync frame cleanly without hanging.
    vt.writeText('\x1b[?2026hmid-frame\x18recovered')
    expect(vt.syncOutput).toBe(false)
    expect(vt.syncFrameSeq).toBe(1)

    // reset() clears both syncOutput and syncFrameSeq.
    vt.writeText('\x1b[?2026h')
    vt.reset()
    expect(vt.syncOutput).toBe(false)
    expect(vt.syncFrameSeq).toBe(0)
  })
})
