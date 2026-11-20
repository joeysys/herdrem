// ansi.ts — render ANSI-escaped terminal text to HTML.
//
// Supports 16/256/truecolor SGR colors plus
// bold/dim/italic/underline/strikethrough/inverse. Non-SGR
// sequences (CSI cursor movement, OSC, single-char escapes) are dropped.
//
// The renderer can also decorate each plain-text segment (e.g. linkify file
// paths) before it is wrapped in a style span, via ansiToHtmlWith.

export type AnsiPaletteMode =
  | 'dark'
  | 'light'
  | 'modern-light'
  | 'modern-light-fullscreen'
  | 'modern-light-fullscreen-underlay'
  | 'e-ink'
  | 'e-ink-color'

export interface AnsiRenderOptions {
  mode?: AnsiPaletteMode
}

export interface AnsiState {
  fg: string | null
  bg: string | null
  bold: boolean
  dim: boolean
  italic: boolean
  underline: boolean
  strike: boolean
  inverse: boolean
}

type RgbTuple = [number, number, number]

// VS Code terminal default 16-color palette (theme-overridable via --ansi-0..15).
export const DEFAULT_ANSI_COLORS = [
  '#000000', '#cd3131', '#0dbc79', '#e5e510',
  '#2472c8', '#bc3fbc', '#11a8cd', '#e5e5e5',
  '#666666', '#f14c4c', '#23d18b', '#f5f543',
  '#3b8eea', '#d670d6', '#29b8db', '#ffffff',
] as const

export const STANDARD_COLORS = DEFAULT_ANSI_COLORS.map(
  (hex, i) => `var(--ansi-${i}, ${hex})`,
)

const RAW_BY_STD = new Map<string, string>(
  STANDARD_COLORS.map((v, i) => [v, DEFAULT_ANSI_COLORS[i]]),
)

const STD_INDEX_BY_TOKEN = new Map<string, number>(
  STANDARD_COLORS.map((v, i) => [v, i]),
)

function toRawAnsi(color: string): string {
  return RAW_BY_STD.get(color) ?? color
}

function isChromaticStdIndex(idx: number): boolean {
  return (idx >= 1 && idx <= 6) || (idx >= 9 && idx <= 14)
}

// Conservative composite canvas luminance lower bounds for light themes.
const LIGHT_CANVAS_MIN_L: Record<
  'light' | 'modern-light' | 'modern-light-fullscreen' | 'modern-light-fullscreen-underlay',
  number
> = {
  light: 0.96592649,
  'modern-light': 0.78327896,
  'modern-light-fullscreen': 0.85846811,
  'modern-light-fullscreen-underlay': 0.77967243,
}

function srgbChannelToLinear(c8: number): number {
  const v = c8 / 255
  return v <= 0.04045 ? v / 12.92 : Math.pow((v + 0.055) / 1.055, 2.4)
}

function relativeLuminance(rgb: readonly [number, number, number]): number {
  return (
    0.2126 * srgbChannelToLinear(rgb[0]) +
    0.7152 * srgbChannelToLinear(rgb[1]) +
    0.0722 * srgbChannelToLinear(rgb[2])
  )
}

function contrastRatio(l1: number, l2: number): number {
  const hi = Math.max(l1, l2)
  const lo = Math.min(l1, l2)
  return (hi + 0.05) / (lo + 0.05)
}

function parseCssRgb(color: string): RgbTuple | null {
  if (color.startsWith('#') && color.length === 7) {
    const n = parseInt(color.slice(1), 16)
    if (Number.isNaN(n)) return null
    return [(n >> 16) & 255, (n >> 8) & 255, n & 255]
  }
  const m = /^rgb\(\s*(\d+)\s*,\s*(\d+)\s*,\s*(\d+)\s*\)$/.exec(color)
  if (!m) return null
  return [Number(m[1]) & 255, Number(m[2]) & 255, Number(m[3]) & 255]
}

function formatRgb(rgb: RgbTuple): string {
  return `rgb(${rgb[0]},${rgb[1]},${rgb[2]})`
}

function rgbToHsl(r8: number, g8: number, b8: number): [number, number, number] {
  const r = r8 / 255
  const g = g8 / 255
  const b = b8 / 255
  const max = Math.max(r, g, b)
  const min = Math.min(r, g, b)
  const l = (max + min) / 2
  if (max === min) return [0, 0, l]
  const d = max - min
  const s = l > 0.5 ? d / (2 - max - min) : d / (max + min)
  let h = 0
  if (max === r) h = ((g - b) / d + (g < b ? 6 : 0)) / 6
  else if (max === g) h = ((b - r) / d + 2) / 6
  else h = ((r - g) / d + 4) / 6
  return [h, s, l]
}

function hue2rgb(p: number, q: number, t: number): number {
  let tt = t
  if (tt < 0) tt += 1
  if (tt > 1) tt -= 1
  if (tt < 1 / 6) return p + (q - p) * 6 * tt
  if (tt < 1 / 2) return q
  if (tt < 2 / 3) return p + (q - p) * (2 / 3 - tt) * 6
  return p
}

function hslToRgb8(h: number, s: number, l: number): RgbTuple {
  if (s === 0) {
    const v = Math.round(l * 255)
    return [v, v, v]
  }
  const q = l < 0.5 ? l * (1 + s) : l + s - l * s
  const p = 2 * l - q
  return [
    Math.round(hue2rgb(p, q, h + 1 / 3) * 255),
    Math.round(hue2rgb(p, q, h) * 255),
    Math.round(hue2rgb(p, q, h - 1 / 3) * 255),
  ]
}

/**
 * Binary-search HSL lightness `l' in [0, l]` (24 steps) evaluating `predicate`
 * directly on the rounded 8-bit integer tuple so serialized `rgb(r,g,b)` never
 * drifts below the target contrast floor after rounding.
 */
function clampRgbByLightness(
  rgb: RgbTuple,
  predicate: (cand: RgbTuple) => boolean,
): RgbTuple {
  if (predicate(rgb)) return rgb
  const [h, s, l] = rgbToHsl(rgb[0], rgb[1], rgb[2])
  let lo = 0
  let hi = l
  let best: RgbTuple = [0, 0, 0]
  for (let i = 0; i < 24; i++) {
    const mid = (lo + hi) / 2
    const cand = hslToRgb8(h, s, mid)
    if (predicate(cand)) {
      best = cand
      lo = mid
    } else {
      hi = mid
    }
  }
  return best
}

function einkNeutralInk(rgb: RgbTuple): string {
  const l = relativeLuminance(rgb)
  if (l < 0.08) return 'rgb(0,0,0)'
  if (l < 0.35) return 'rgb(26,26,26)'
  return 'rgb(38,38,38)'
}

// Color e-paper (Kaleido CFA / Gallery):
// - Low-chroma / low-saturation greys & slate tints collapse to pure R=G=B
//   deep ink (#000000..#262626, >= 15.13:1) so 300 PPI black microcapsules
//   render crisp strokes without 150 PPI subpixel halftone dithering.
// - Chromatic colors boost HSL saturation >= 0.85, warm-shift bright yellow
//   toward amber so darkening does not turn muddy olive, and clamp contrast
//   >= 8.5:1 on white (#ffffff).
const EINK_COLOR_MIN_CONTRAST = 8.5
const EINK_COLOR_MIN_SAT = 0.85

function einkColorInk(
  rgb: RgbTuple,
  bgLuminance = 1.0,
  minContrast = EINK_COLOR_MIN_CONTRAST,
): { css: string; chromatic: boolean } {
  const max = Math.max(rgb[0], rgb[1], rgb[2])
  const min = Math.min(rgb[0], rgb[1], rgb[2])
  const chroma = (max - min) / 255
  const [h, s, l] = rgbToHsl(rgb[0], rgb[1], rgb[2])
  if (chroma < 0.15 || s < 0.18) {
    return { css: einkNeutralInk(rgb), chromatic: false }
  }
  if (s >= EINK_COLOR_MIN_SAT && contrastRatio(bgLuminance, relativeLuminance(rgb)) >= minContrast) {
    return { css: formatRgb(rgb), chromatic: true }
  }
  // Bright yellows (42deg..72deg) turn murky olive when darkened at H=60deg;
  // shifting toward warm amber (~30deg) preserves clear hue identity on CFA.
  const hEff = h >= 42 / 360 && h <= 72 / 360 && l > 0.3 ? 30 / 360 : h
  const sEff = Math.max(s, EINK_COLOR_MIN_SAT)
  const lHigh = Math.min(l, 0.5)
  const startCand = hslToRgb8(hEff, sEff, lHigh)
  if (contrastRatio(bgLuminance, relativeLuminance(startCand)) >= minContrast) {
    return { css: formatRgb(startCand), chromatic: true }
  }
  let lo = 0
  let hi = lHigh
  let best: RgbTuple = [0, 0, 0]
  for (let i = 0; i < 24; i++) {
    const mid = (lo + hi) / 2
    const cand = hslToRgb8(hEff, sEff, mid)
    if (contrastRatio(bgLuminance, relativeLuminance(cand)) >= minContrast) {
      best = cand
      lo = mid
    } else {
      hi = mid
    }
  }
  return { css: formatRgb(best), chromatic: true }
}

function isAchromatic(rgb: RgbTuple): boolean {
  return rgb[0] === rgb[1] && rgb[1] === rgb[2]
}

/**
 * In monochrome `e-ink` mode, explicit fg/bg pairs that are already pure B/W or
 * greyscale (e.g. `97;40` `#ffffff` on `#000000`, `rgb(255,255,255)` on
 * `rgb(30,30,30)`) stay untouched; any pair carrying color is converted to
 * pure R=G=B greyscale with readable contrast so zero color leaks onto B/W theme.
 */
function einkMonochromeExplicitPair(
  rawFg: string | null,
  rawBg: string,
  inverse: boolean,
): { fgCss: string; bgCss: string } | null {
  const bgRgb = parseCssRgb(rawBg)
  const fgRgb = rawFg ? parseCssRgb(rawFg) : null
  if (!bgRgb) return null
  if (isAchromatic(bgRgb) && (!fgRgb || isAchromatic(fgRgb))) {
    return null
  }
  const paintBg = inverse ? (fgRgb ?? ([0, 0, 0] as RgbTuple)) : bgRgb
  const paintFg = inverse ? bgRgb : (fgRgb ?? ([0, 0, 0] as RgbTuple))
  const lOrigBg = relativeLuminance(paintBg)
  const lOrigFg = relativeLuminance(paintFg)

  // Avoid mid-grey backgrounds that halftone-dither on Carta e-paper and cap
  // contrast below 5:1: snap dark/medium colored fills to crisp dark ink
  // (#000000/#1a1a1a) with white text, and light colored fills to #e8e8e8 with
  // solid dark ink text (>= 14:1 contrast).
  if (lOrigBg < 0.35) {
    const gBg = lOrigBg < 0.08 ? 0 : 26
    const gFg = lOrigFg > 0.7 ? 255 : 242
    return { fgCss: `rgb(${gFg},${gFg},${gFg})`, bgCss: `rgb(${gBg},${gBg},${gBg})` }
  }
  const gBg = lOrigBg > 0.85 ? 245 : 232
  const gFg = lOrigFg < 0.08 ? 0 : 26
  return { fgCss: `rgb(${gFg},${gFg},${gFg})`, bgCss: `rgb(${gBg},${gBg},${gBg})` }
}

const ANSI_RE = /\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|.)/g

/** stripAnsi removes all ANSI escape sequences (used for previews/parsing). */
export function stripAnsi(raw: string): string {
  return raw.replace(ANSI_RE, '')
}

/** ansi256ToCss maps a 256-palette index to a CSS color. */
export function ansi256ToCss(n: number): string {
  if (n < 0) n = 0
  if (n > 255) n = 255
  if (n < 16) return STANDARD_COLORS[n]
  if (n < 232) {
    const idx = n - 16
    const levels = [0, 95, 135, 175, 215, 255]
    const r = levels[Math.floor(idx / 36)]
    const g = levels[Math.floor((idx % 36) / 6)]
    const b = levels[idx % 6]
    return `rgb(${r},${g},${b})`
  }
  const v = 8 + (n - 232) * 10
  return `rgb(${v},${v},${v})`
}

function esc(s: string): string {
  return s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
}

function resetState(s: AnsiState): void {
  s.fg = null
  s.bg = null
  s.bold = false
  s.dim = false
  s.italic = false
  s.underline = false
  s.strike = false
  s.inverse = false
}

function clampModernLightInverseBox(rgb: RgbTuple): string {
  // In modern-light, var(--term-bg) is #f5f5f5c0 (alpha = 192/255) drawn over
  // the opaque inverse span background box.
  const alpha = 192 / 255
  const clamped = clampRgbByLightness(rgb, (box) => {
    const textRgb: [number, number, number] = [
      245 * alpha + box[0] * (1 - alpha),
      245 * alpha + box[1] * (1 - alpha),
      245 * alpha + box[2] * (1 - alpha),
    ]
    return contrastRatio(relativeLuminance(textRgb), relativeLuminance(box)) >= 4.5
  })
  return formatRgb(clamped)
}

/**
 * Resolved e-paper theme colors used to pick a readable file-link color inside
 * explicit ANSI background blocks. Keep in sync with themes.css
 * (`useTheme.test.ts` asserts these against the computed theme tokens).
 */
export const EINK_THEME_COLORS: Record<'e-ink' | 'e-ink-color', {
  ansi: readonly string[]
  termFg: string
  termBg: string
  termDim: string
  link: string
}> = {
  'e-ink': {
    ansi: [
      '#000000', '#000000', '#141414', '#1f1f1f', '#000000', '#141414', '#1f1f1f', '#1f1f1f',
      '#262626', '#000000', '#141414', '#1f1f1f', '#000000', '#141414', '#1f1f1f', '#000000',
    ],
    termFg: '#000000',
    termBg: '#ffffff',
    termDim: '#262626',
    link: '#000000',
  },
  'e-ink-color': {
    ansi: [
      '#000000', '#8f0000', '#005221', '#732d00', '#0038a8', '#6b007b', '#004d5c', '#1a1a1a',
      '#262626', '#990000', '#005623', '#7d2d00', '#003eb3', '#7a008c', '#005060', '#000000',
    ],
    termFg: '#000000',
    termBg: '#ffffff',
    termDim: '#242424',
    link: '#0038a8',
  },
}

const LINK_MIN_CONTRAST = 4.5

function resolveEinkCssColor(value: string, mode: 'e-ink' | 'e-ink-color'): RgbTuple | null {
  const theme = EINK_THEME_COLORS[mode]
  const v = value.trim()
  if (v === 'var(--term-fg)') return parseCssRgb(theme.termFg)
  if (v === 'var(--term-bg)') return parseCssRgb(theme.termBg)
  if (v === 'var(--term-dim)') return parseCssRgb(theme.termDim)
  const std = STD_INDEX_BY_TOKEN.get(v)
  if (std !== undefined) return parseCssRgb(theme.ansi[std])
  return parseCssRgb(v)
}

/**
 * Inside an explicit ANSI background block, linkified file paths must stay
 * readable against THAT block — not against the canvas the theme link color
 * (`--blue`) was designed for. Keep the theme link color when it already
 * reaches 4.5:1 on the block; otherwise use the block's own text color when
 * that is readable, and fall back to pure black or white. Returns null when no
 * override is needed (no background, or the theme link color already works).
 */
function einkLinkColorFor(css: string[], mode: AnsiPaletteMode): string | null {
  if (mode !== 'e-ink' && mode !== 'e-ink-color') return null
  const bgDecl = css.find((d) => d.startsWith('background-color:'))
  if (!bgDecl) return null
  const bg = resolveEinkCssColor(bgDecl.slice('background-color:'.length), mode)
  if (!bg) return null
  const lBg = relativeLuminance(bg)
  const theme = EINK_THEME_COLORS[mode]
  const link = parseCssRgb(theme.link)!
  if (contrastRatio(lBg, relativeLuminance(link)) >= LINK_MIN_CONTRAST) return null
  const fgDecl = css.find((d) => d.startsWith('color:'))
  const fgValue = fgDecl ? fgDecl.slice('color:'.length) : 'var(--term-fg)'
  const fg = resolveEinkCssColor(fgValue, mode)
  if (fg && contrastRatio(lBg, relativeLuminance(fg)) >= LINK_MIN_CONTRAST) return formatRgb(fg)
  return contrastRatio(lBg, 0) >= contrastRatio(lBg, 1) ? 'rgb(0,0,0)' : 'rgb(255,255,255)'
}

function styleAttr(s: AnsiState, mode: AnsiPaletteMode): string {
  const css: string[] = []
  const isEink = mode === 'e-ink' || mode === 'e-ink-color'
  let needsColorWeight = false

  if (s.bg !== null) {
    // Explicit ANSI background: keep canonical 16-color values on both sides so
    // explicit fg/bg pairs (e.g. 97;40 white-on-black, 30;47 black-on-silver)
    // retain contrast.
    const rawBg = toRawAnsi(s.bg)
    const rawFg = s.fg ? toRawAnsi(s.fg) : null

    if (mode === 'e-ink') {
      const mono = einkMonochromeExplicitPair(rawFg, rawBg, s.inverse)
      if (mono) {
        css.push(`color:${mono.fgCss}`)
        css.push(`background-color:${mono.bgCss}`)
      } else if (s.inverse) {
        css.push(`color:${rawBg}`)
        css.push(`background-color:${rawFg ?? 'var(--term-fg)'}`)
      } else {
        if (rawFg) {
          css.push(`color:${rawFg}`)
        } else {
          const bgRgb = parseCssRgb(rawBg)
          if (bgRgb && relativeLuminance(bgRgb) < 0.18) {
            css.push('color:#ffffff')
          }
        }
        css.push(`background-color:${rawBg}`)
      }
    } else if (mode === 'e-ink-color') {
      const bgRgb = parseCssRgb(rawBg)
      const fgRgb = rawFg ? parseCssRgb(rawFg) : null
      const paintBg = s.inverse ? fgRgb : bgRgb
      const paintFg = s.inverse ? bgRgb : fgRgb
      if (paintBg && paintFg) {
        const lBg = relativeLuminance(paintBg)
        const lFg = relativeLuminance(paintFg)
        if (lBg >= 0.5 && contrastRatio(lBg, lFg) < 7.0) {
          const darkened = einkColorInk(paintFg, lBg, 7.0)
          css.push(`color:${darkened.css}`)
          css.push(`background-color:${s.inverse ? rawFg! : rawBg}`)
          if (!s.bold && darkened.chromatic) needsColorWeight = true
        } else if (s.inverse) {
          css.push(`color:${rawBg}`)
          css.push(`background-color:${rawFg ?? 'var(--term-fg)'}`)
        } else {
          if (rawFg) css.push(`color:${rawFg}`)
          css.push(`background-color:${rawBg}`)
        }
      } else if (s.inverse) {
        css.push(`color:${rawBg}`)
        css.push(`background-color:${rawFg ?? 'var(--term-fg)'}`)
      } else {
        if (rawFg) {
          css.push(`color:${rawFg}`)
        } else if (bgRgb && relativeLuminance(bgRgb) < 0.18) {
          css.push('color:#ffffff')
        }
        css.push(`background-color:${rawBg}`)
      }
    } else if (s.inverse) {
      css.push(`color:${rawBg}`)
      css.push(`background-color:${rawFg ?? 'var(--term-fg)'}`)
    } else {
      if (rawFg) css.push(`color:${rawFg}`)
      css.push(`background-color:${rawBg}`)
    }
  } else if (s.inverse) {
    // Implicit canvas inverse (s.bg === null && s.inverse)
    css.push('color:var(--term-bg)')
    if (!s.fg) {
      css.push(`background-color:${s.dim && isEink ? 'var(--term-dim)' : 'var(--term-fg)'}`)
    } else if (mode === 'dark' || STD_INDEX_BY_TOKEN.has(s.fg)) {
      css.push(`background-color:${s.fg}`)
    } else {
      const rgb = parseCssRgb(s.fg)
      if (!rgb) {
        css.push(`background-color:${s.fg}`)
      } else if (mode === 'e-ink') {
        css.push(`background-color:${einkNeutralInk(rgb)}`)
      } else if (mode === 'e-ink-color') {
        css.push(`background-color:${einkColorInk(rgb).css}`)
      } else if (mode === 'light') {
        const clamped = clampRgbByLightness(rgb, (box) => contrastRatio(1.0, relativeLuminance(box)) >= 4.5)
        css.push(`background-color:${formatRgb(clamped)}`)
      } else {
        css.push(`background-color:${clampModernLightInverseBox(rgb)}`)
      }
    }
  } else {
    // Normal canvas foreground (s.bg === null && !s.inverse)
    if (!s.fg) {
      if (s.dim && isEink) {
        css.push('color:var(--term-dim)')
      }
    } else {
      const stdIdx = STD_INDEX_BY_TOKEN.get(s.fg)
      if (stdIdx !== undefined) {
        css.push(`color:${s.fg}`)
        if (mode === 'e-ink-color' && !s.bold && isChromaticStdIndex(stdIdx)) {
          needsColorWeight = true
        }
      } else if (mode === 'dark') {
        css.push(`color:${s.fg}`)
      } else {
        const rgb = parseCssRgb(s.fg)
        if (!rgb) {
          css.push(`color:${s.fg}`)
        } else if (mode === 'e-ink') {
          css.push(`color:${einkNeutralInk(rgb)}`)
        } else if (mode === 'e-ink-color') {
          const res = einkColorInk(rgb)
          css.push(`color:${res.css}`)
          if (!s.bold && res.chromatic) {
            needsColorWeight = true
          }
        } else {
          const lCanvas = LIGHT_CANVAS_MIN_L[mode]
          const clamped = clampRgbByLightness(
            rgb,
            (cand) => contrastRatio(lCanvas, relativeLuminance(cand)) >= 4.5,
          )
          css.push(`color:${formatRgb(clamped)}`)
        }
      }
    }
  }

  if (s.bold) css.push('font-weight:700')
  else if (needsColorWeight) css.push('font-weight:600')
  if (isEink) {
    const linkFg = einkLinkColorFor(css, mode)
    if (linkFg) css.push(`--term-link-fg:${linkFg}`)
  }
  if (s.dim && !isEink) css.push('opacity:.62')
  if (s.italic) css.push('font-style:italic')
  const deco: string[] = []
  if (s.underline) deco.push('underline')
  if (s.strike) deco.push('line-through')
  if (deco.length) css.push(`text-decoration:${deco.join(' ')}`)
  return css.join(';')
}

function applySgr(s: AnsiState, params: string): void {
  if (params === '') {
    resetState(s)
    return
  }
  const codes = params.split(';').map((p) => {
    const n = parseInt(p, 10)
    return p === '' || isNaN(n) ? 0 : n
  })
  for (let k = 0; k < codes.length; k++) {
    const c = codes[k]
    if (c === 0) resetState(s)
    else if (c === 1) s.bold = true
    else if (c === 2) s.dim = true
    else if (c === 3) s.italic = true
    else if (c === 4) s.underline = true
    else if (c === 7) s.inverse = true
    else if (c === 9) s.strike = true
    else if (c === 22) { s.bold = false; s.dim = false }
    else if (c === 23) s.italic = false
    else if (c === 24) s.underline = false
    else if (c === 27) s.inverse = false
    else if (c === 29) s.strike = false
    else if (c >= 30 && c <= 37) s.fg = STANDARD_COLORS[c - 30]
    else if (c === 38) {
      if (codes[k + 1] === 5) { s.fg = ansi256ToCss(codes[k + 2]); k += 2 }
      else if (codes[k + 1] === 2) { s.fg = `rgb(${codes[k + 2] & 255},${codes[k + 3] & 255},${codes[k + 4] & 255})`; k += 4 }
    } else if (c === 39) s.fg = null
    else if (c >= 40 && c <= 47) s.bg = STANDARD_COLORS[c - 40]
    else if (c >= 48 && c <= 48) {
      if (codes[k + 1] === 5) { s.bg = ansi256ToCss(codes[k + 2]); k += 2 }
      else if (codes[k + 1] === 2) { s.bg = `rgb(${codes[k + 2] & 255},${codes[k + 3] & 255},${codes[k + 4] & 255})`; k += 4 }
    } else if (c === 49) s.bg = null
    else if (c >= 90 && c <= 97) s.fg = STANDARD_COLORS[c - 90 + 8]
    else if (c >= 100 && c <= 107) s.bg = STANDARD_COLORS[c - 100 + 8]
  }
}

/** ansiToHtml renders ANSI text to HTML spans (no link decoration). */
export function ansiToHtml(raw: string, options?: AnsiRenderOptions): string {
  return ansiToHtmlWith(raw, (escaped) => escaped, options)
}

/**
 * ansiToHtmlWith renders ANSI text to HTML, passing each HTML-escaped plain
 * text segment through decorateText (e.g. linkifyFilePaths) so links can be
 * injected without breaking style spans.
 */
export function ansiToHtmlWith(
  raw: string,
  decorateText: (escaped: string) => string,
  options?: AnsiRenderOptions,
): string {
  const mode: AnsiPaletteMode = options?.mode ?? 'dark'
  const state: AnsiState = {
    fg: null, bg: null, bold: false, dim: false,
    italic: false, underline: false, strike: false, inverse: false,
  }
  let out = ''
  let currentCss = ''
  let spanOpen = false

  const closeSpan = () => {
    if (spanOpen) { out += '</span>'; spanOpen = false }
  }
  const sync = () => {
    const css = styleAttr(state, mode)
    if (css === currentCss) return
    closeSpan()
    if (css) {
      // Spans carrying a background get a marker class so AnsiStream CSS can
      // extend the paint over the line-height leading (otherwise consecutive
      // background lines show gaps at line-height > 1).
      const cls = css.includes('background-color') ? ' class="has-bg"' : ''
      out += `<span${cls} style="${css}">`
      spanOpen = true
    }
    currentCss = css
  }
  const emitText = (text: string) => {
    if (text) out += decorateText(esc(text))
  }

  let i = 0
  let textStart = 0
  const n = raw.length
  while (i < n) {
    if (raw[i] === '\x1b') {
      emitText(raw.slice(textStart, i))
      if (raw[i + 1] === '[') {
        // CSI: read until final byte @-~
        let j = i + 2
        while (j < n && !(raw[j] >= '@' && raw[j] <= '~')) j++
        if (j >= n) { i = n; textStart = n; break }
        if (raw[j] === 'm') {
          applySgr(state, raw.slice(i + 2, j))
          sync()
        }
        i = j + 1
        textStart = i
      } else if (raw[i + 1] === ']') {
        // OSC: skip until BEL or ESC\
        let j = i + 2
        while (j < n) {
          if (raw[j] === '\x07') { j++; break }
          if (raw[j] === '\x1b' && raw[j + 1] === '\\') { j += 2; break }
          j++
        }
        i = j
        textStart = i
      } else {
        // single-char escape: skip ESC + next char
        i += 2
        textStart = i
      }
    } else {
      i++
    }
  }
  emitText(raw.slice(textStart))
  closeSpan()
  return out
}
