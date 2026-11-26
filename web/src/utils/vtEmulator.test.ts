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
})
