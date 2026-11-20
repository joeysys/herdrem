import { describe, it, expect } from 'vitest'
import {
  ansiToHtml,
  ansiToHtmlWith,
  stripAnsi,
  ansi256ToCss,
  DEFAULT_ANSI_COLORS,
  STANDARD_COLORS,
  type AnsiPaletteMode,
} from './ansi'

describe('stripAnsi', () => {
  it('removes SGR sequences', () => {
    expect(stripAnsi('\x1b[31mred\x1b[0m')).toBe('red')
  })
  it('removes OSC sequences', () => {
    expect(stripAnsi('\x1b]0;title\x07text')).toBe('text')
  })
})

describe('ansi256ToCss', () => {
  it('maps standard colors through theme-overridable --ansi-0..15 CSS vars', () => {
    expect(ansi256ToCss(1)).toBe(STANDARD_COLORS[1])
    expect(STANDARD_COLORS[3]).toBe(`var(--ansi-3, ${DEFAULT_ANSI_COLORS[3]})`)
    expect(STANDARD_COLORS[15]).toBe(`var(--ansi-15, ${DEFAULT_ANSI_COLORS[15]})`)
  })
  it('maps color cube', () => {
    expect(ansi256ToCss(196)).toBe('rgb(255,0,0)') // 16 + 180 => r=255,g=0,b=0
  })
  it('maps grayscale', () => {
    expect(ansi256ToCss(255)).toBe('rgb(238,238,238)') // 8 + 23*10
  })
})

describe('ansiToHtml', () => {
  it('passes plain text through, escaping HTML', () => {
    expect(ansiToHtml('a <b> & c')).toBe('a &lt;b&gt; &amp; c')
  })

  it('renders 16-color foreground', () => {
    expect(ansiToHtml('\x1b[31mred\x1b[0m')).toBe(
      `<span style="color:${STANDARD_COLORS[1]}">red</span>`,
    )
  })

  it('renders bright foreground', () => {
    expect(ansiToHtml('\x1b[91mbright\x1b[0m')).toBe(
      `<span style="color:${STANDARD_COLORS[9]}">bright</span>`,
    )
  })

  it('renders bold', () => {
    expect(ansiToHtml('\x1b[1mbold\x1b[0m')).toBe('<span style="font-weight:700">bold</span>')
  })

  it('renders combined styles in one span', () => {
    const html = ansiToHtml('\x1b[1;32mgreenbold\x1b[0m')
    expect(html).toContain('color:' + STANDARD_COLORS[2])
    expect(html).toContain('font-weight:700')
    expect(html).toContain('greenbold')
  })

  it('renders 256-color', () => {
    expect(ansiToHtml('\x1b[38;5;196mred\x1b[0m')).toBe('<span style="color:rgb(255,0,0)">red</span>')
  })

  it('renders truecolor', () => {
    expect(ansiToHtml('\x1b[38;2;10;20;30mc\x1b[0m')).toBe('<span style="color:rgb(10,20,30)">c</span>')
  })

  it('handles inverse by swapping fg/bg', () => {
    const html = ansiToHtml('\x1b[7minv\x1b[0m')
    expect(html).toContain('background-color:var(--term-fg)')
    expect(html).toContain('color:var(--term-bg)')
  })

  it('marks background spans with the has-bg class', () => {
    const html = ansiToHtml('\x1b[41mred bg\x1b[0m')
    expect(html).toBe(`<span class="has-bg" style="background-color:${DEFAULT_ANSI_COLORS[1]}">red bg</span>`)
  })

  it('uses theme --ansi-* vars on the default canvas but keeps canonical hex for explicit fg/bg pairs and inverse', () => {
    // Foreground on default --term-bg canvas: adapts via --ansi-* CSS variables
    expect(ansiToHtml('\x1b[97mlight fg\x1b[0m')).toBe(
      `<span style="color:${STANDARD_COLORS[15]}">light fg</span>`,
    )
    // Explicit SGR fg+bg pair (white-on-black, black-on-silver): canonical hex so light themes do not collapse contrast
    expect(ansiToHtml('\x1b[97;40mreadable\x1b[0m')).toBe(
      `<span class="has-bg" style="color:${DEFAULT_ANSI_COLORS[15]};background-color:${DEFAULT_ANSI_COLORS[0]}">readable</span>`,
    )
    expect(ansiToHtml('\x1b[30;47mstatus\x1b[0m')).toBe(
      `<span class="has-bg" style="color:${DEFAULT_ANSI_COLORS[0]};background-color:${DEFAULT_ANSI_COLORS[7]}">status</span>`,
    )
    // Low-16 256-color indexed fg+bg pair follows the same rule, and SGR 49 returns fg to the canvas variable
    expect(ansiToHtml('\x1b[38;5;15;48;5;0mpair\x1b[49mcanvas\x1b[0m')).toBe(
      `<span class="has-bg" style="color:${DEFAULT_ANSI_COLORS[15]};background-color:${DEFAULT_ANSI_COLORS[0]}">pair</span><span style="color:${STANDARD_COLORS[15]}">canvas</span>`,
    )
    // Inverse over default canvas swaps --term-bg with the theme-adapted fg; inverse over an explicit pair swaps canonical hexes
    expect(ansiToHtml('\x1b[93;7mwarn\x1b[0m')).toBe(
      `<span class="has-bg" style="color:var(--term-bg);background-color:${STANDARD_COLORS[11]}">warn</span>`,
    )
    expect(ansiToHtml('\x1b[97;40;7minvpair\x1b[0m')).toBe(
      `<span class="has-bg" style="color:${DEFAULT_ANSI_COLORS[0]};background-color:${DEFAULT_ANSI_COLORS[15]}">invpair</span>`,
    )
  })

  it('marks inverse spans with the has-bg class', () => {
    const html = ansiToHtml('\x1b[7minv\x1b[0m')
    expect(html).toContain('class="has-bg"')
  })

  it('does not mark foreground-only spans', () => {
    const html = ansiToHtml('\x1b[31mred\x1b[0m')
    expect(html).not.toContain('has-bg')
  })

  it('drops cursor-movement and other non-SGR CSI', () => {
    expect(ansiToHtml('a\x1b[2Jb\x1b[Hc')).toBe('abc')
  })

  it('drops OSC sequences', () => {
    expect(ansiToHtml('\x1b]0;title\x07plain')).toBe('plain')
  })

  it('switches spans on style change without nesting', () => {
    const html = ansiToHtml('\x1b[31mred\x1b[32mgreen\x1b[0m')
    expect(html).toBe(
      `<span style="color:${STANDARD_COLORS[1]}">red</span><span style="color:${STANDARD_COLORS[2]}">green</span>`,
    )
  })

  it('keeps underline and strikethrough', () => {
    const html = ansiToHtml('\x1b[4;9mux\x1b[0m')
    expect(html).toContain('text-decoration:underline line-through')
  })
})

describe('ansiToHtmlWith', () => {
  it('decorates escaped text segments', () => {
    const link = (s: string) => s.replace(/foo/g, '<b>foo</b>')
    const html = ansiToHtmlWith('\x1b[31mfoo bar\x1b[0m', link)
    expect(html).toBe(`<span style="color:${STANDARD_COLORS[1]}"><b>foo</b> bar</span>`)
  })
})

function parseRgbAttr(html: string, prop: 'color' | 'background-color'): [number, number, number] {
  const re = new RegExp(`${prop}:rgb\\((\\d+),(\\d+),(\\d+)\\)`)
  const m = re.exec(html)
  if (!m) throw new Error(`missing ${prop}:rgb(...) in ${html}`)
  return [Number(m[1]), Number(m[2]), Number(m[3])]
}

function srgbLum([r, g, b]: [number, number, number]): number {
  const lin = (v: number) => {
    const c = v / 255
    return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4
  }
  return 0.2126 * lin(r) + 0.7152 * lin(g) + 0.0722 * lin(b)
}

function ratioL(l1: number, l2: number): number {
  return (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05)
}

describe('ansiToHtml palette modes', () => {
  it('clamps light and modern-light layout modes against their composite canvas bounds', () => {
    const raw73 = '\x1b[38;2;115;115;115m#737373\x1b[0m'
    expect(ansiToHtml(raw73, { mode: 'light' })).toContain('color:rgb(115,115,115)')
    expect(ansiToHtml(raw73, { mode: 'modern-light' })).toContain('color:rgb(102,102,102)')
    expect(ansiToHtml(raw73, { mode: 'modern-light-fullscreen' })).toContain('color:rgb(108,108,108)')
    expect(ansiToHtml(raw73, { mode: 'modern-light-fullscreen-underlay' })).toContain('color:rgb(102,102,102)')

    const raw67 = '\x1b[38;2;103;103;103m#676767\x1b[0m'
    expect(ansiToHtml(raw67, { mode: 'modern-light-fullscreen' })).toContain('color:rgb(103,103,103)')
    expect(ansiToHtml(raw67, { mode: 'modern-light' })).toContain('color:rgb(102,102,102)')
    expect(ansiToHtml(raw67, { mode: 'modern-light-fullscreen-underlay' })).toContain('color:rgb(102,102,102)')

    const raw242 = '\x1b[38;5;242mg242\x1b[0m'
    expect(ansiToHtml(raw242, { mode: 'modern-light-fullscreen' })).toContain('color:rgb(108,108,108)')
    expect(ansiToHtml(raw242, { mode: 'modern-light' })).toContain('color:rgb(102,102,102)')
    expect(ansiToHtml(raw242, { mode: 'modern-light-fullscreen-underlay' })).toContain('color:rgb(102,102,102)')

    const raw160 = '\x1b[38;5;160mr160\x1b[0m'
    expect(ansiToHtml(raw160, { mode: 'modern-light-fullscreen' })).toContain('color:rgb(215,0,0)')
    expect(ansiToHtml(raw160, { mode: 'modern-light' })).toContain('color:rgb(208,0,0)')
    expect(ansiToHtml(raw160, { mode: 'modern-light-fullscreen-underlay' })).toContain('color:rgb(208,0,0)')

    const rawSky = '\x1b[38;2;96;165;250msky\x1b[0m'
    expect(ansiToHtml(rawSky, { mode: 'modern-light' })).toContain('color:rgb(7,98,211)')
    expect(ansiToHtml(rawSky, { mode: 'modern-light-fullscreen' })).toContain('color:rgb(7,103,222)')
    expect(ansiToHtml(rawSky, { mode: 'modern-light-fullscreen-underlay' })).toContain('color:rgb(7,98,210)')

    // Verify both gradient center (min L) and flat area (max L) achieve >= 4.5:1
    const bounds: Array<[AnsiPaletteMode, number, number]> = [
      ['light', 0.96592649, 1.0],
      ['modern-light', 0.78327896, 0.91056],
      ['modern-light-fullscreen', 0.85846811, 0.912471],
      ['modern-light-fullscreen-underlay', 0.77967243, 0.912471],
    ]
    for (const [mode, lMin, lMax] of bounds) {
      const rgb = parseRgbAttr(ansiToHtml(rawSky, { mode }), 'color')
      expect(ratioL(lMin, srgbLum(rgb))).toBeGreaterThanOrEqual(4.5)
      expect(ratioL(lMax, srgbLum(rgb))).toBeGreaterThanOrEqual(4.5)
    }
  })

  it('clamps implicit SGR 7 inverse boxes accounting for translucent modern-light text', () => {
    expect(ansiToHtml('\x1b[38;2;118;118;118;7minv\x1b[0m', { mode: 'light' }))
      .toContain('background-color:rgb(118,118,118)')
    for (const mode of ['modern-light', 'modern-light-fullscreen', 'modern-light-fullscreen-underlay'] as const) {
      expect(ansiToHtml('\x1b[38;2;102;102;102;7minv\x1b[0m', { mode }))
        .toContain('background-color:rgb(88,88,88)')
    }
  })

  it('converts ALL colored terminal output to pure R=G=B monochrome in e-ink mode', () => {
    // 256-color and truecolor canvas foregrounds become pure R=G=B >= 15.13:1
    for (const seq of [
      '\x1b[38;5;196mred\x1b[0m',
      '\x1b[38;5;82mgreen\x1b[0m',
      '\x1b[38;2;125;211;252msky\x1b[0m',
      '\x1b[38;2;253;224;71myellow\x1b[0m',
      '\x1b[38;5;252mgrey\x1b[0m',
    ]) {
      const html = ansiToHtml(seq, { mode: 'e-ink' })
      const [r, g, b] = parseRgbAttr(html, 'color')
      expect(r).toBe(g)
      expect(g).toBe(b)
      expect(ratioL(1.0, srgbLum([r, g, b]))).toBeGreaterThanOrEqual(15.13)
    }

    // Colored explicit fg/bg pairs (e.g. green-on-black, white-on-blue, green diff block)
    // are also desaturated to pure R=G=B monochrome with readable contrast
    for (const seq of [
      '\x1b[32;40mgreen-on-black\x1b[0m',
      '\x1b[97;44mwhite-on-blue\x1b[0m',
      '\x1b[38;2;134;239;172;48;2;20;45;30m+ added\x1b[0m',
    ]) {
      const html = ansiToHtml(seq, { mode: 'e-ink' })
      const fg = parseRgbAttr(html, 'color')
      const bg = parseRgbAttr(html, 'background-color')
      expect(fg[0]).toBe(fg[1])
      expect(fg[1]).toBe(fg[2])
      expect(bg[0]).toBe(bg[1])
      expect(bg[1]).toBe(bg[2])
      expect(ratioL(srgbLum(fg), srgbLum(bg))).toBeGreaterThanOrEqual(7.0)
    }
  })

  it('deepens light/pastel colors to >= 8.5:1 + 600 weight and snaps pale greys to neutral ink in e-ink-color', () => {
    // Standard chromatic slots gain font-weight:600; neutral slots (0,7,8,15) do not
    expect(ansiToHtml('\x1b[36mcyan\x1b[0m', { mode: 'e-ink-color' }))
      .toBe(`<span style="color:${STANDARD_COLORS[6]};font-weight:600">cyan</span>`)
    expect(ansiToHtml('\x1b[90mgrey\x1b[0m', { mode: 'e-ink-color' }))
      .toBe(`<span style="color:${STANDARD_COLORS[8]}">grey</span>`)

    // Faint pastel colors from CLI agents become >= 8.5:1 deep saturated colors + font-weight:600
    for (const seq of [
      '\x1b[38;2;125;211;252msky\x1b[0m',
      '\x1b[38;2;134;239;172mmint\x1b[0m',
      '\x1b[38;2;253;224;71myellow\x1b[0m',
      '\x1b[38;2;252;165;165mpink\x1b[0m',
      '\x1b[38;2;216;180;254mlavender\x1b[0m',
      '\x1b[38;5;226mbright-yellow\x1b[0m',
    ]) {
      const html = ansiToHtml(seq, { mode: 'e-ink-color' })
      const rgb = parseRgbAttr(html, 'color')
      expect(ratioL(1.0, srgbLum(rgb))).toBeGreaterThanOrEqual(8.5)
      expect(html).toContain('font-weight:600')
    }

    // Yellow warm-shifts toward amber (R > G > B) instead of murky olive (R == G)
    const yellowRgb = parseRgbAttr(ansiToHtml('\x1b[38;5;226my\x1b[0m', { mode: 'e-ink-color' }), 'color')
    expect(yellowRgb[0]).toBeGreaterThan(yellowRgb[1])

    // Tinted slate greys and 256 light greys collapse to pure R=G=B neutral ink (>= 15.13:1)
    for (const seq of [
      '\x1b[38;2;148;163;184mslate400\x1b[0m',
      '\x1b[38;2;226;232;240mslate200\x1b[0m',
      '\x1b[38;5;250mgrey250\x1b[0m',
    ]) {
      const html = ansiToHtml(seq, { mode: 'e-ink-color' })
      const [r, g, b] = parseRgbAttr(html, 'color')
      expect(r).toBe(g)
      expect(g).toBe(b)
      expect(ratioL(1.0, srgbLum([r, g, b]))).toBeGreaterThanOrEqual(15.13)
      expect(html).not.toContain('font-weight:600')
    }

    // Faint pastel text over a light explicit TUI box (e.g. 48;5;255) is also darkened >= 7.0:1
    const lightBoxHtml = ansiToHtml('\x1b[38;2;125;211;252;48;5;255mbox\x1b[0m', { mode: 'e-ink-color' })
    const boxFg = parseRgbAttr(lightBoxHtml, 'color')
    const boxBg = parseRgbAttr(lightBoxHtml, 'background-color')
    expect(ratioL(srgbLum(boxBg), srgbLum(boxFg))).toBeGreaterThanOrEqual(7.0)
  })

  it('replaces dim opacity:.62 with solid ink on e-ink themes and preserves achromatic explicit pairs across all modes', () => {
    expect(ansiToHtml('\x1b[2mdim\x1b[0m', { mode: 'light' })).toBe('<span style="opacity:.62">dim</span>')
    expect(ansiToHtml('\x1b[2;38;2;240;240;240mdimfg\x1b[0m', { mode: 'light' }))
      .toBe('<span style="color:rgb(116,116,116);opacity:.62">dimfg</span>')

    for (const mode of ['e-ink', 'e-ink-color'] as const) {
      const dimPlain = ansiToHtml('\x1b[2mdim\x1b[0m', { mode })
      expect(dimPlain).toBe('<span style="color:var(--term-dim)">dim</span>')
      expect(dimPlain).not.toContain('opacity')

      const dimColor = ansiToHtml('\x1b[2;36mdimcyan\x1b[0m', { mode })
      expect(dimColor).not.toContain('opacity')
    }

    const allModes: AnsiPaletteMode[] = [
      'dark',
      'light',
      'modern-light',
      'modern-light-fullscreen',
      'modern-light-fullscreen-underlay',
      'e-ink',
      'e-ink-color',
    ]
    for (const mode of allModes) {
      // On e-paper the dark pair blocks additionally carry a link color that
      // stays readable on that block; the fg/bg pair itself is untouched.
      const darkLink = mode === 'e-ink' || mode === 'e-ink-color' ? ';--term-link-fg:rgb(255,255,255)' : ''
      expect(ansiToHtml('\x1b[97;40mpair\x1b[0m', { mode })).toBe(
        `<span class="has-bg" style="color:${DEFAULT_ANSI_COLORS[15]};background-color:${DEFAULT_ANSI_COLORS[0]}${darkLink}">pair</span>`,
      )
      expect(ansiToHtml('\x1b[38;2;255;255;255;48;2;30;30;30mpair\x1b[0m', { mode })).toBe(
        `<span class="has-bg" style="color:rgb(255,255,255);background-color:rgb(30,30,30)${darkLink}">pair</span>`,
      )
      expect(ansiToHtml('\x1b[97;40;7minvpair\x1b[0m', { mode })).toBe(
        `<span class="has-bg" style="color:${DEFAULT_ANSI_COLORS[0]};background-color:${DEFAULT_ANSI_COLORS[15]}">invpair</span>`,
      )
    }
  })

  it('picks an e-paper file-link color readable on the actual explicit background block', () => {
    const linkOf = (html: string): [number, number, number] | null => {
      const m = /--term-link-fg:rgb\((\d+),(\d+),(\d+)\)/.exec(html)
      return m ? [Number(m[1]), Number(m[2]), Number(m[3])] : null
    }
    const cases: Array<[string, AnsiPaletteMode]> = [
      ['\x1b[97;46mx\x1b[0m', 'e-ink'], // desaturated to dark block
      ['\x1b[40mx\x1b[0m', 'e-ink'], // no explicit fg on black
      ['\x1b[97;47mx\x1b[0m', 'e-ink'], // white on #e5e5e5 (preserved pair)
      ['\x1b[97;48;2;0;205;0mx\x1b[0m', 'e-ink-color'], // white on bright green
      ['\x1b[97;40mx\x1b[0m', 'e-ink-color'],
      ['\x1b[30;47mx\x1b[0m', 'e-ink-color'],
      ['\x1b[7mx\x1b[0m', 'e-ink'], // implicit inverse on --term-fg
      ['\x1b[2;7mx\x1b[0m', 'e-ink-color'], // dim inverse on --term-dim
    ]
    const themeLink: Record<'e-ink' | 'e-ink-color', [number, number, number]> = {
      'e-ink': [0, 0, 0],
      'e-ink-color': [0, 56, 168],
    }
    const termBg = (v: string, mode: 'e-ink' | 'e-ink-color'): [number, number, number] => {
      if (v === 'var(--term-fg)') return [0, 0, 0]
      if (v === 'var(--term-dim)') return mode === 'e-ink' ? [38, 38, 38] : [36, 36, 36]
      const hex = /^#([0-9a-f]{6})$/i.exec(v)
      if (hex) {
        const n = parseInt(hex[1], 16)
        return [(n >> 16) & 255, (n >> 8) & 255, n & 255]
      }
      const m = /^rgb\((\d+),(\d+),(\d+)\)$/.exec(v)!
      return [Number(m[1]), Number(m[2]), Number(m[3])]
    }
    for (const [seq, mode] of cases) {
      const html = ansiToHtml(seq, { mode })
      const bgValue = /background-color:([^;"]+)/.exec(html)![1]
      const bg = termBg(bgValue, mode as 'e-ink' | 'e-ink-color')
      const link = linkOf(html) ?? themeLink[mode as 'e-ink' | 'e-ink-color']
      expect(ratioL(srgbLum(bg), srgbLum(link))).toBeGreaterThanOrEqual(4.5)
    }
    // Light blocks keep the theme link color (no override emitted).
    expect(ansiToHtml('\x1b[97;47mx\x1b[0m', { mode: 'e-ink' })).not.toContain('--term-link-fg')
    expect(ansiToHtml('\x1b[30;47mx\x1b[0m', { mode: 'e-ink-color' })).not.toContain('--term-link-fg')
    // Non-e-paper modes never emit it.
    expect(ansiToHtml('\x1b[97;40mx\x1b[0m', { mode: 'light' })).not.toContain('--term-link-fg')
  })
})
