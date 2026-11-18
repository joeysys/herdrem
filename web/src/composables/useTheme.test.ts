import { afterEach, describe, expect, it } from 'vitest'
import { nextTick } from 'vue'
import '../styles/themes.css'
import { EINK_TERM_POLL_MS, isEinkTheme, termPollMsForTheme, useTheme } from './useTheme'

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
    ['e-ink-color', '#ffffff', '#0f7b52', '#b91c1c'],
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
