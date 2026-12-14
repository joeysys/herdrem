import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent } from 'vue'
import { mount } from '@vue/test-utils'
import { syncVisualViewport, useVisualViewport } from './useVisualViewport'

interface MockVisualViewport extends EventTarget {
  height: number
  width: number
  offsetTop: number
  offsetLeft: number
  scale: number
}

function makeVisualViewport(init: Partial<MockVisualViewport> = {}): MockVisualViewport {
  const target = new EventTarget() as MockVisualViewport
  target.height = init.height ?? 844
  target.width = init.width ?? 390
  target.offsetTop = init.offsetTop ?? 0
  target.offsetLeft = init.offsetLeft ?? 0
  target.scale = init.scale ?? 1
  return target
}

function setCoarsePointer(coarse: boolean) {
  Object.defineProperty(window, 'matchMedia', {
    configurable: true,
    writable: true,
    value: vi.fn((query: string) => ({
      matches: query === '(pointer: coarse)' ? coarse : false,
      media: query,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    })),
  })
}

const origInnerWidth = window.innerWidth
const origInnerHeight = window.innerHeight
const origVisualViewport = window.visualViewport
const origMatchMedia = window.matchMedia
const origScrollTo = window.scrollTo

beforeEach(() => {
  document.documentElement.classList.remove('vv-active')
  document.documentElement.style.removeProperty('--vvh')
  document.documentElement.style.removeProperty('--vv-top')
  document.documentElement.style.removeProperty('--bg-h')
  Object.defineProperty(window, 'innerWidth', { configurable: true, value: 390 })
  Object.defineProperty(window, 'innerHeight', { configurable: true, value: 844 })
  Object.defineProperty(window, 'scrollY', { configurable: true, value: 0 })
  window.scrollTo = vi.fn()
  setCoarsePointer(false)
  syncVisualViewport()
  setCoarsePointer(true)
})

afterEach(() => {
  document.documentElement.classList.remove('vv-active')
  document.documentElement.style.removeProperty('--vvh')
  document.documentElement.style.removeProperty('--vv-top')
  document.documentElement.style.removeProperty('--bg-h')
  Object.defineProperty(window, 'innerWidth', { configurable: true, value: origInnerWidth })
  Object.defineProperty(window, 'innerHeight', { configurable: true, value: origInnerHeight })
  Object.defineProperty(window, 'visualViewport', { configurable: true, value: origVisualViewport })
  Object.defineProperty(window, 'matchMedia', { configurable: true, value: origMatchMedia })
  window.scrollTo = origScrollTo
})

describe('useVisualViewport', () => {
  it('locks #app height and offsetTop when mobile keyboard shrinks visualViewport without resizing layout viewport', () => {
    const vv = makeVisualViewport({ height: 524, offsetTop: 320, scale: 1 })
    Object.defineProperty(window, 'visualViewport', { configurable: true, value: vv })

    expect(syncVisualViewport()).toBe(true)
    expect(document.documentElement.classList.contains('vv-active')).toBe(true)
    expect(document.documentElement.style.getPropertyValue('--vvh')).toBe('524px')
    expect(document.documentElement.style.getPropertyValue('--vv-top')).toBe('320px')

    // Closing the keyboard clears the override and resets any residual document scroll offset.
    vv.height = 844
    vv.offsetTop = 0
    Object.defineProperty(window, 'scrollY', { configurable: true, value: 120 })
    expect(syncVisualViewport()).toBe(false)
    expect(document.documentElement.classList.contains('vv-active')).toBe(false)
    expect(document.documentElement.style.getPropertyValue('--vvh')).toBe('')
    expect(document.documentElement.style.getPropertyValue('--vv-top')).toBe('')
    expect(window.scrollTo).toHaveBeenCalledWith(0, 0)
  })

  it('stays dormant when Android resizes-content already shrank window.innerHeight', () => {
    Object.defineProperty(window, 'innerHeight', { configurable: true, value: 524 })
    const vv = makeVisualViewport({ height: 524, offsetTop: 0, scale: 1 })
    Object.defineProperty(window, 'visualViewport', { configurable: true, value: vv })

    expect(syncVisualViewport()).toBe(false)
    expect(document.documentElement.classList.contains('vv-active')).toBe(false)
  })

  it('stays dormant on desktop (fine pointer) and during pinch-zoom', () => {
    const vv = makeVisualViewport({ height: 500, offsetTop: 100, scale: 1 })
    Object.defineProperty(window, 'visualViewport', { configurable: true, value: vv })

    setCoarsePointer(false)
    expect(syncVisualViewport()).toBe(false)
    expect(document.documentElement.classList.contains('vv-active')).toBe(false)

    setCoarsePointer(true)
    vv.scale = 1.5
    expect(syncVisualViewport()).toBe(false)
    expect(document.documentElement.classList.contains('vv-active')).toBe(false)
  })

  it('reacts to visualViewport resize/scroll events and cleans up on unmount', async () => {
    const vv = makeVisualViewport({ height: 844, offsetTop: 0, scale: 1 })
    Object.defineProperty(window, 'visualViewport', { configurable: true, value: vv })
    const rafSpy = vi.spyOn(window, 'requestAnimationFrame').mockImplementation((cb) => {
      cb(0)
      return 1
    })
    try {
      const Host = defineComponent({
        setup() {
          useVisualViewport()
          return () => null
        },
      })
      const w = mount(Host)
      expect(document.documentElement.classList.contains('vv-active')).toBe(false)

      vv.height = 500
      vv.offsetTop = 280
      vv.dispatchEvent(new Event('resize'))
      expect(document.documentElement.classList.contains('vv-active')).toBe(true)
      expect(document.documentElement.style.getPropertyValue('--vvh')).toBe('500px')
      expect(document.documentElement.style.getPropertyValue('--vv-top')).toBe('280px')

      vv.offsetTop = 0
      vv.dispatchEvent(new Event('scroll'))
      expect(document.documentElement.style.getPropertyValue('--vv-top')).toBe('0px')

      w.unmount()
      expect(document.documentElement.classList.contains('vv-active')).toBe(false)
      expect(document.documentElement.style.getPropertyValue('--vvh')).toBe('')
      expect(document.documentElement.style.getPropertyValue('--bg-h')).toBe('')
    } finally {
      rafSpy.mockRestore()
    }
  })

  it('freezes --bg-h while keyboard shrinks height on mobile and updates on orientation change', () => {
    const vv = makeVisualViewport({ height: 844, width: 390, offsetTop: 0, scale: 1 })
    Object.defineProperty(window, 'visualViewport', { configurable: true, value: vv })

    // Initial full portrait viewport captures stable background height.
    syncVisualViewport()
    expect(document.documentElement.style.getPropertyValue('--bg-h')).toBe('844px')

    // Android resizes-content keyboard shrinks innerHeight + vv.height at the same width:
    // --bg-h must stay frozen at 844px so background images do not rescale or jump.
    Object.defineProperty(window, 'innerHeight', { configurable: true, value: 524 })
    vv.height = 524
    syncVisualViewport()
    expect(document.documentElement.style.getPropertyValue('--bg-h')).toBe('844px')

    // Browser URL bar hides (taller at same width): --bg-h grows to avoid leaving an uncovered strip.
    Object.defineProperty(window, 'innerHeight', { configurable: true, value: 880 })
    vv.height = 880
    syncVisualViewport()
    expect(document.documentElement.style.getPropertyValue('--bg-h')).toBe('880px')

    // Device rotates to landscape (width changes): --bg-h re-anchors to the new orientation height.
    Object.defineProperty(window, 'innerWidth', { configurable: true, value: 844 })
    Object.defineProperty(window, 'innerHeight', { configurable: true, value: 390 })
    vv.width = 844
    vv.height = 390
    syncVisualViewport()
    expect(document.documentElement.style.getPropertyValue('--bg-h')).toBe('390px')

    // Desktop (fine pointer) clears --bg-h so CSS falls back to 100%.
    setCoarsePointer(false)
    syncVisualViewport()
    expect(document.documentElement.style.getPropertyValue('--bg-h')).toBe('')
  })
})
