import { afterEach, describe, expect, it } from 'vitest'
import { nextTick } from 'vue'
import '../styles/themes.css'
import {
  EINK_TERM_POLL_MS,
  ansiPaletteModeForTheme,
  isEinkTheme,
  termPollMsForTheme,
  useTheme,
} from './useTheme'
import { EINK_THEME_COLORS } from '../utils/ansi'

afterEach(async () => {
  useTheme().setTheme('dark')
  await nextTick()
})

describe('isEinkTheme', () => {
  it('covers the B/W and color e-paper themes', () => {
    expect(isEinkTheme('e-ink')).toBe(true)
    expect(isEinkTheme('e-ink-color')).toBe(true)
    expect(isEinkTheme('light')).toBe(false)
    expect(isEinkTheme('dark')).toBe(false)
  })
})

describe('termPollMsForTheme', () => {
  it('keeps the relay poll on ordinary themes', () => {
    expect(termPollMsForTheme(6000, 'dark')).toBe(6000)
    expect(termPollMsForTheme(3000, 'modern-light')).toBe(3000)
    expect(termPollMsForTheme(6000, 'light')).toBe(6000)
  })

  it.each(['e-ink', 'e-ink-color'] as const)(
    'floors %s at 15s without slowing an already-slower pref',
    (id) => {
      expect(termPollMsForTheme(6000, id)).toBe(EINK_TERM_POLL_MS)
      expect(termPollMsForTheme(0, id)).toBe(EINK_TERM_POLL_MS)
      expect(termPollMsForTheme(30000, id)).toBe(30000)
    },
  )
})

function srgbLum(hex: string): number {
  const raw = hex.replace('#', '').slice(0, 6)
  const channels = [0, 2, 4].map((i) => {
    const c = parseInt(raw.slice(i, i + 2), 16) / 255
    return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4
  })
  return 0.2126 * channels[0] + 0.7152 * channels[1] + 0.0722 * channels[2]
}

function contrast(a: string, b: string): number {
  const l1 = srgbLum(a)
  const l2 = srgbLum(b)
  return (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05)
}

describe('light-ground diff line-number tokens', () => {
  it.each([
    ['light', '#ffffff', '#1a9e6c', '#d64545'],
    ['modern-light', '#eef0f7', '#059669', '#e11d48'],
  ] as const)(
    'gives %s >= 4.5:1 diff add/del line numbers without altering shared --green/--red',
    async (id, worstLightBg, expectedGreen, expectedRed) => {
      useTheme().setTheme(id)
      await nextTick()
      const cs = getComputedStyle(document.documentElement)
      const addLn = cs.getPropertyValue('--diff-add-ln').trim()
      const delLn = cs.getPropertyValue('--diff-del-ln').trim()
      expect(addLn).toBe('#166534')
      expect(delLn).toBe('#b91c1c')
      expect(contrast(addLn, '#ffffff')).toBeGreaterThanOrEqual(4.5)
      expect(contrast(delLn, '#ffffff')).toBeGreaterThanOrEqual(4.5)
      expect(contrast(addLn, worstLightBg)).toBeGreaterThanOrEqual(4.5)
      expect(contrast(delLn, worstLightBg)).toBeGreaterThanOrEqual(4.5)
      expect(cs.getPropertyValue('--green').trim()).toBe(expectedGreen)
      expect(cs.getPropertyValue('--red').trim()).toBe(expectedRed)
    },
  )
})

describe('ansiPaletteModeForTheme', () => {
  it('maps themes and modern-light layout states into the 7 palette modes', () => {
    expect(ansiPaletteModeForTheme('e-ink')).toBe('e-ink')
    expect(ansiPaletteModeForTheme('e-ink-color')).toBe('e-ink-color')
    expect(ansiPaletteModeForTheme('light')).toBe('light')
    expect(ansiPaletteModeForTheme('light', { fullscreen: true, underlayOverlap: true })).toBe('light')
    expect(ansiPaletteModeForTheme('modern-light')).toBe('modern-light')
    expect(ansiPaletteModeForTheme('modern-light', { fullscreen: false, underlayOverlap: true })).toBe('modern-light')
    expect(ansiPaletteModeForTheme('modern-light', { fullscreen: true, underlayOverlap: false })).toBe('modern-light-fullscreen')
    expect(ansiPaletteModeForTheme('modern-light', { fullscreen: true, underlayOverlap: true })).toBe('modern-light-fullscreen-underlay')
    for (const darkId of ['dark', 'modern-dark', 'herdr', 'sand', 'clay', 'dune', 'nord', 'rose', 'dracula', 'kanagawa', 'midnight']) {
      expect(ansiPaletteModeForTheme(darkId)).toBe('dark')
    }
  })
})

describe('e-paper ink density palettes', () => {
  it.each(['e-ink', 'e-ink-color'] as const)('keeps ansi.ts EINK_THEME_COLORS in sync with %s theme tokens', async (id) => {
    useTheme().setTheme(id)
    await nextTick()
    const cs = getComputedStyle(document.documentElement)
    const expected = EINK_THEME_COLORS[id]
    expected.ansi.forEach((hex, i) => {
      expect(cs.getPropertyValue(`--ansi-${i}`).trim().toLowerCase()).toBe(hex)
    })
    expect(cs.getPropertyValue('--term-fg').trim().toLowerCase()).toBe(expected.termFg)
    expect(cs.getPropertyValue('--term-bg').trim().toLowerCase()).toBe(expected.termBg)
    expect(cs.getPropertyValue('--term-dim').trim().toLowerCase()).toBe(expected.termDim)
    expect(cs.getPropertyValue('--blue').trim().toLowerCase()).toBe(expected.link)
  })
  it('gives e-ink pure R=G=B neutral tokens at >= 14.16:1 on white', async () => {
    useTheme().setTheme('e-ink')
    await nextTick()
    const cs = getComputedStyle(document.documentElement)
    const tokens = [
      '--text', '--text-dim', '--muted', '--faint', '--term-fg', '--term-dim',
      ...Array.from({ length: 16 }, (_, i) => `--ansi-${i}`),
      '--syn-comment', '--syn-keyword', '--syn-type', '--syn-string', '--syn-diff-string',
      '--syn-number', '--syn-title', '--syn-var', '--syn-regexp',
    ]
    for (const name of tokens) {
      const hex = cs.getPropertyValue(name).trim()
      expect(hex).toMatch(/^#[0-9a-f]{6}$/i)
      expect(hex.slice(1, 3)).toBe(hex.slice(3, 5))
      expect(hex.slice(3, 5)).toBe(hex.slice(5, 7))
      expect(contrast(hex, '#ffffff')).toBeGreaterThanOrEqual(14.16)
    }
  })

  it('gives e-ink-color pure R=G=B neutrals >= 14.16:1 and deep CFA colors >= 8.80:1 on white', async () => {
    useTheme().setTheme('e-ink-color')
    await nextTick()
    const cs = getComputedStyle(document.documentElement)
    for (const neutral of ['--text', '--text-dim', '--muted', '--faint', '--term-fg', '--term-dim', '--border', '--ansi-0', '--ansi-7', '--ansi-8', '--ansi-15', '--syn-comment']) {
      const hex = cs.getPropertyValue(neutral).trim()
      expect(hex.slice(1, 3)).toBe(hex.slice(3, 5))
      expect(hex.slice(3, 5)).toBe(hex.slice(5, 7))
      expect(contrast(hex, '#ffffff')).toBeGreaterThanOrEqual(14.16)
    }
    const softBgs = ['#ffffff', '#eef7f2', '#fdeeee', '#fdf3e7', '#edf2fd', '#fef6e6']
    const colorTokens = [
      '--blocked-name', '--green', '--red', '--orange', '--blue', '--amber',
      '--ansi-1', '--ansi-2', '--ansi-3', '--ansi-4', '--ansi-5', '--ansi-6',
      '--ansi-9', '--ansi-10', '--ansi-11', '--ansi-12', '--ansi-13', '--ansi-14',
      '--syn-keyword', '--syn-type', '--syn-string', '--syn-diff-string',
      '--syn-number', '--syn-title', '--syn-var', '--syn-regexp',
      '--diff-add-ln', '--diff-del-ln',
    ]
    for (const name of colorTokens) {
      const hex = cs.getPropertyValue(name).trim()
      expect(contrast(hex, '#ffffff')).toBeGreaterThanOrEqual(8.8)
      for (const bg of softBgs) {
        expect(contrast(hex, bg)).toBeGreaterThanOrEqual(7.5)
      }
    }
  })

  it('scopes --eink-*-bg surface overrides exclusively to e-ink themes so non-eink fallback rgba literals stay intact', async () => {
    for (const nonEink of ['dark', 'modern-dark', 'light', 'modern-light', 'herdr', 'nord', 'dracula'] as const) {
      useTheme().setTheme(nonEink)
      await nextTick()
      const cs = getComputedStyle(document.documentElement)
      expect(cs.getPropertyValue('--eink-green-bg').trim()).toBe('')
      expect(cs.getPropertyValue('--eink-amber-bg').trim()).toBe('')
      expect(cs.getPropertyValue('--eink-red-bg').trim()).toBe('')
    }
    for (const eink of ['e-ink', 'e-ink-color'] as const) {
      useTheme().setTheme(eink)
      await nextTick()
      const cs = getComputedStyle(document.documentElement)
      expect(cs.getPropertyValue('--eink-green-bg').trim()).not.toBe('')
      expect(cs.getPropertyValue('--eink-amber-bg').trim()).not.toBe('')
      expect(cs.getPropertyValue('--eink-red-bg').trim()).not.toBe('')
    }
  })
})
