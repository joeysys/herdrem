import { afterEach, describe, it, expect, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import '../../styles/base.css'
import '../../styles/themes.css'
import AnsiStream from './AnsiStream.vue'
import { useTheme } from '../../composables/useTheme'

afterEach(async () => {
  useTheme().setTheme('dark')
  await nextTick()
})

describe('AnsiStream', () => {
  it('renders ansi color as styled span', () => {
    const w = mount(AnsiStream, { props: { raw: '\x1b[31mred\x1b[0m plain' } })
    expect(w.text()).toContain('red')
    expect(w.text()).toContain('plain')
    expect(w.html()).toContain('color:')
  })

  it('renders a file link and emits openFile with path+line', async () => {
    const w = mount(AnsiStream, { props: { raw: 'error in src/app.ts:42 now' } })
    const link = w.find('a.term-file-link')
    expect(link.exists()).toBe(true)
    await link.trigger('click')
    const ev = w.emitted('openFile')
    expect(ev).toBeTruthy()
    expect(ev![0][0]).toEqual({ path: 'src/app.ts', line: 42 })
  })

  it('emits null line for paths without a line number', async () => {
    const w = mount(AnsiStream, { props: { raw: 'open README.md' } })
    const link = w.find('a.term-file-link')
    expect(link.exists()).toBe(true)
    await link.trigger('click')
    expect(w.emitted('openFile')![0][0]).toEqual({ path: 'README.md', line: null })
  })

  it('links the first ANSI segment of a path wrapped before its extension', async () => {
    const w = mount(AnsiStream, {
      props: {
        raw: '\x1b[33msrc/store/menus.store\x1b[0m\n\x1b[33m.ts\x1b[0m',
        validPaths: ['src/store/menus.store.ts'],
      },
    })
    const link = w.find('a.term-file-link')
    expect(link.exists()).toBe(true)
    await link.trigger('click')
    expect(w.emitted('openFile')![0][0]).toEqual({ path: 'src/store/menus.store.ts', line: null })
  })
})

describe('AnsiStream search highlight', () => {
  it('wraps matches across colour spans and reports the hit count', async () => {
    const w = mount(AnsiStream, { props: { raw: 'run \x1b[31mfa\x1b[0mil then fail again' } })
    await w.setProps({ highlight: 'fail' })
    expect(w.findAll('mark.term-hit').length).toBe(3) // 2 pieces + 1 piece
    expect(w.emitted('hits')!.at(-1)).toEqual([2])
    expect(w.text()).toBe('run fail then fail again')
  })

  it('moves the active emphasis with setActiveHit', async () => {
    const w = mount(AnsiStream, { props: { raw: 'x one x two x', highlight: 'x' } })
    await w.vm.$nextTick()
    const vm = w.vm as unknown as { setActiveHit: (i: number, scroll?: boolean) => void }
    vm.setActiveHit(2, false)
    const marks = w.findAll('mark.term-hit')
    expect(marks.map((m) => m.classes().includes('active'))).toEqual([false, false, true])
  })

  it('re-applies highlights when the output changes and clears them with the query', async () => {
    const w = mount(AnsiStream, { props: { raw: 'one err', highlight: 'err' } })
    await w.vm.$nextTick()
    expect(w.findAll('mark.term-hit')).toHaveLength(1)
    await w.setProps({ raw: 'one err two err' })
    expect(w.findAll('mark.term-hit')).toHaveLength(2)
    expect(w.emitted('hits')!.at(-1)).toEqual([2])
    await w.setProps({ highlight: '' })
    expect(w.findAll('mark.term-hit')).toHaveLength(0)
    expect(w.emitted('hits')!.at(-1)).toEqual([0])
  })

  it('does not emit hits when no query was ever set', async () => {
    const w = mount(AnsiStream, { props: { raw: 'plain' } })
    await w.setProps({ raw: 'plain more' })
    expect(w.emitted('hits')).toBeUndefined()
  })
})

describe('AnsiStream theme font-weight & font-load remeasurement', () => {
  it('re-measures character width when switching theme or when document.fonts finishes loading', async () => {
    const handlers: { ready?: () => void } = {}
    let fontLoaded = false
    const origFonts = Object.getOwnPropertyDescriptor(document, 'fonts')
    const origClientWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientWidth')
    Object.defineProperty(document, 'fonts', {
      configurable: true,
      value: {
        ready: Promise.resolve(),
        addEventListener: vi.fn((ev: string, cb: () => void) => {
          if (ev === 'loadingdone') handlers.ready = cb
        }),
        removeEventListener: vi.fn(),
      },
    })
    Object.defineProperty(HTMLElement.prototype, 'clientWidth', {
      configurable: true,
      get() {
        return (this as HTMLElement).classList?.contains('ansi-stream') ? 150 : 0
      },
    })

    const rectSpy = vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) {
      if (this.tagName === 'SPAN' && this.textContent === 'M'.repeat(50)) {
        const isEinkDom = document.documentElement.dataset.theme === 'e-ink'
        const perChar = fontLoaded ? 10 : isEinkDom ? 8 : 6
        return { width: perChar * 50, height: 16, top: 0, left: 0, right: perChar * 50, bottom: 16, x: 0, y: 0, toJSON: () => ({}) } as DOMRect
      }
      return { width: 0, height: 0, top: 0, left: 0, right: 0, bottom: 0, x: 0, y: 0, toJSON: () => ({}) } as DOMRect
    })

    try {
      useTheme().setTheme('dark')
      await nextTick()
      const sep = '─'.repeat(40)
      const w = mount(AnsiStream, { props: { raw: sep }, attachTo: document.body })
      await nextTick()
      await Promise.resolve()
      await nextTick()
      // (150 - 30) / 6 = 20 chars in dark mode
      expect(w.text().length).toBe(20)

      // Switch to e-ink without changing raw or zoom -> charWidth becomes 8 -> (150 - 30) / 8 = 15 chars
      useTheme().setTheme('e-ink')
      await nextTick()
      await nextTick()
      expect(w.text().length).toBe(15)

      // Delayed webfont load completes -> charWidth becomes 10 -> (150 - 30) / 10 = 12 chars
      fontLoaded = true
      handlers.ready?.()
      await nextTick()
      expect(w.text().length).toBe(12)

      w.unmount()
    } finally {
      rectSpy.mockRestore()
      if (origClientWidth) Object.defineProperty(HTMLElement.prototype, 'clientWidth', origClientWidth)
      else delete (HTMLElement.prototype as { clientWidth?: unknown }).clientWidth
      if (origFonts) Object.defineProperty(document, 'fonts', origFonts)
      else delete (document as { fonts?: unknown }).fonts
    }
  })

  it('scopes the e-paper file-link color override to the block it sits on', async () => {
    for (const themeId of ['e-ink', 'e-ink-color'] as const) {
      useTheme().setTheme(themeId)
      await nextTick()
      const w = mount(AnsiStream, {
        props: {
          raw: '\x1b[97;46mopen src/main.ts:10\x1b[0m\n\x1b[30;47mlight src/lib.ts:3\x1b[0m\nplain src/app.ts:5',
          validPaths: ['src/main.ts', 'src/lib.ts', 'src/app.ts'],
        },
        attachTo: document.body,
      })
      await nextTick()
      const blocks = w.findAll('.has-bg')
      expect(blocks).toHaveLength(2)
      // Dark block: link color override present and the link lives inside it.
      // e-ink desaturates 97;46 to white-on-#1a1a1a; e-ink-color keeps the
      // #11a8cd block, where black (7.4:1) beats both --blue and white.
      const dark = blocks[0].element as HTMLElement
      expect(dark.style.getPropertyValue('--term-link-fg'))
        .toBe(themeId === 'e-ink' ? 'rgb(255,255,255)' : 'rgb(0,0,0)')
      expect(dark.querySelector('a.term-file-link')).not.toBeNull()
      // Light block: theme link color is already readable, no override.
      const light = blocks[1].element as HTMLElement
      expect(light.style.getPropertyValue('--term-link-fg')).toBe('')
      expect(light.querySelector('a.term-file-link')).not.toBeNull()
      // Canvas link is not inside any block.
      expect(w.findAll('a.term-file-link')).toHaveLength(3)
      w.unmount()
    }
  })

  it('truncates plain and rounded box separators using the wider box-drawing glyph width (mobile CJK fallback)', async () => {
    const origClientWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientWidth')
    Object.defineProperty(HTMLElement.prototype, 'clientWidth', {
      configurable: true,
      get() {
        return (this as HTMLElement).classList?.contains('ansi-stream') ? 362 : 0
      },
    })
    const rectSpy = vi.spyOn(HTMLElement.prototype, 'getBoundingClientRect').mockImplementation(function (this: HTMLElement) {
      if (this.tagName === 'SPAN' && this.textContent === 'M'.repeat(50)) {
        return { width: 7.5 * 50, height: 20, top: 0, left: 0, right: 375, bottom: 20, x: 0, y: 0, toJSON: () => ({}) } as DOMRect
      }
      if (this.tagName === 'SPAN' && this.textContent === '─'.repeat(50)) {
        return { width: 12.5 * 50, height: 20, top: 0, left: 0, right: 625, bottom: 20, x: 0, y: 0, toJSON: () => ({}) } as DOMRect
      }
      return { width: 0, height: 0, top: 0, left: 0, right: 0, bottom: 0, x: 0, y: 0, toJSON: () => ({}) } as DOMRect
    })

    try {
      const raw = `${'─'.repeat(48)}\n╭${'─'.repeat(46)}╮\nhello world`
      const w = mount(AnsiStream, { props: { raw, paddingReserve: 2 }, attachTo: document.body })
      await nextTick()
      await nextTick()
      const lines = w.text().split('\n')
      // floor((362 - 2) / 12.5) = 28 chars for both plain and rounded box lines; normal text untouched.
      expect(lines[0]).toBe('─'.repeat(28))
      expect(lines[1]).toBe(`╭${'─'.repeat(27)}`)
      expect(lines[2]).toBe('hello world')
      w.unmount()
    } finally {
      rectSpy.mockRestore()
      if (origClientWidth) Object.defineProperty(HTMLElement.prototype, 'clientWidth', origClientWidth)
      else delete (HTMLElement.prototype as { clientWidth?: unknown }).clientWidth
    }
  })
})
