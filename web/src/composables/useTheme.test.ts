import { describe, expect, it } from 'vitest'
import { EINK_TERM_POLL_MS, isEinkTheme, termPollMsForTheme } from './useTheme'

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
