import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import TermView from './TermView.vue'
import { useAgentsStore } from '../../stores/connection'
import { useTerminalStore } from '../../stores/terminal'
import { useTheme } from '../../composables/useTheme'
import { useLayoutMode } from '../../composables/useLayoutMode'

vi.mock('../../api/ws', () => ({
  ws: {
    send: vi.fn(() => true),
    connect: vi.fn(),
    disconnect: vi.fn(),
    onMessage: vi.fn(() => () => {}),
    onStatus: vi.fn(() => () => {}),
    status: 'connected',
  },
}))

let wrapper: VueWrapper | null = null
let currentFs: Element | null = null
const request = vi.fn(async function (this: Element) {
  currentFs = this
})
const exit = vi.fn(async () => {
  currentFs = null
})
const originalRequest = HTMLElement.prototype.requestFullscreen
const originalExit = document.exitFullscreen
const originalFsEl = Object.getOwnPropertyDescriptor(Document.prototype, 'fullscreenElement')
  ?? Object.getOwnPropertyDescriptor(document, 'fullscreenElement')

function mountView() {
  useAgentsStore().setAgents([
    { pane_id: 'p1', project: 'demo', cwd: '/tmp', host: 'local', status: 'idle', kind: 'agent' },
  ])
  wrapper = mount(TermView, { props: { paneId: 'p1' }, attachTo: document.body })
  return wrapper
}

async function toggleViaPhoneMenu(w: VueWrapper) {
  await w.get('.mobile-only button[aria-label="More actions"]').trigger('click')
  await w.get('.head-menu [aria-label="Toggle fullscreen"]').trigger('click')
}

// The flag→browser-API mirror in the store resolves over several microtasks:
// a macrotask turn lets the request promise and the change-listener arming settle.
function flushFs() {
  return new Promise((r) => setTimeout(r, 0))
}

beforeEach(() => {
  setActivePinia(createPinia())
  currentFs = null
  request.mockClear()
  exit.mockClear()
  HTMLElement.prototype.requestFullscreen = request
  document.exitFullscreen = exit
  Object.defineProperty(document, 'fullscreenElement', {
    configurable: true,
    get: () => currentFs,
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  if (originalRequest) HTMLElement.prototype.requestFullscreen = originalRequest
  else delete (HTMLElement.prototype as { requestFullscreen?: unknown }).requestFullscreen
  if (originalExit) document.exitFullscreen = originalExit
  if (originalFsEl) Object.defineProperty(document, 'fullscreenElement', originalFsEl)
  else {
    Object.defineProperty(document, 'fullscreenElement', {
      configurable: true,
      get: () => null,
    })
  }
})

describe('TermView fullscreen', () => {
  it('the phone header only shows More; fullscreen lives in the menu', async () => {
    const w = mountView()
    const actions = w.get('.head-actions.mobile-only')
    const headerBtns = actions.findAll('button')
      .filter((b) => !b.element.closest('.head-menu'))
      .map((b) => b.attributes('aria-label'))
    expect(headerBtns).toEqual(['More actions'])
    await w.get('.mobile-only button[aria-label="More actions"]').trigger('click')
    expect(w.find('.head-menu [aria-label="Toggle fullscreen"]').exists()).toBe(true)
  })

  it('clicking fullscreen in the phone menu applies the overlay and requests the browser API on the document root', async () => {
    const w = mountView()
    await toggleViaPhoneMenu(w)
    const section = w.get('[aria-label="Terminal"]')
    expect(section.classes()).toContain('fullscreen')
    expect(useTerminalStore().fullscreen).toBe(true)
    expect(request).toHaveBeenCalledTimes(1)
    expect(request).toHaveBeenCalledWith({ navigationUI: 'hide' })
    // The document root — not the <section> — must hold browser fullscreen:
    // a sub-element target puts teleported panels behind the Top Layer.
    expect(request.mock.contexts[0]).toBe(document.documentElement)
    expect(section.get('.desktop-only button[aria-label="Toggle fullscreen"]').attributes('aria-pressed')).toBe('true')
  })

  it('the phone menu item is a menuitemcheckbox reflecting the flag', async () => {
    const w = mountView()
    await w.get('.mobile-only button[aria-label="More actions"]').trigger('click')
    const item = w.get('.head-menu [aria-label="Toggle fullscreen"]')
    expect(item.attributes('role')).toBe('menuitemcheckbox')
    expect(item.attributes('aria-checked')).toBe('false')
    expect(item.attributes('aria-pressed')).toBeUndefined()
    await item.trigger('click')
    await w.get('.mobile-only button[aria-label="More actions"]').trigger('click')
    expect(w.get('.head-menu [aria-label="Toggle fullscreen"]').attributes('aria-checked')).toBe('true')
  })

  it('clicking again in the phone menu leaves overlay and browser fullscreen', async () => {
    const w = mountView()
    await toggleViaPhoneMenu(w)
    await toggleViaPhoneMenu(w)
    expect(w.get('[aria-label="Terminal"]').classes()).not.toContain('fullscreen')
    expect(useTerminalStore().fullscreen).toBe(false)
    expect(exit).toHaveBeenCalledTimes(1)
  })

  it('keeps the overlay when the browser API rejects', async () => {
    request.mockRejectedValueOnce(new Error('denied'))
    request.mockRejectedValueOnce(new Error('denied'))
    const w = mountView()
    await w.get('.desktop-only button[aria-label="Toggle fullscreen"]').trigger('click')
    await Promise.resolve()
    await Promise.resolve()
    expect(w.get('[aria-label="Terminal"]').classes()).toContain('fullscreen')
    expect(useTerminalStore().fullscreen).toBe(true)
  })

  it('keeps browser fullscreen and the flag across an unmount (split-mode pane switch remounts)', async () => {
    const w = mountView()
    await toggleViaPhoneMenu(w)
    expect(currentFs).toBe(document.documentElement)
    w.unmount()
    wrapper = null
    expect(exit).not.toHaveBeenCalled()
    expect(useTerminalStore().fullscreen).toBe(true)
  })

  it('clears the flag when the browser itself exits fullscreen (Esc / gesture)', async () => {
    const w = mountView()
    await toggleViaPhoneMenu(w)
    await flushFs()
    expect(currentFs).toBe(document.documentElement)
    // Browser-initiated exit bypasses onToggleFullscreen entirely.
    currentFs = null
    document.dispatchEvent(new Event('fullscreenchange'))
    expect(useTerminalStore().fullscreen).toBe(false)
    await nextTick()
    expect(w.get('[aria-label="Terminal"]').classes()).not.toContain('fullscreen')
  })

  it('releases browser fullscreen when the flag is cleared (terminal close path)', async () => {
    const w = mountView()
    await toggleViaPhoneMenu(w)
    await flushFs()
    useTerminalStore().toggleFullscreen(false)
    await flushFs()
    expect(exit).toHaveBeenCalledTimes(1)
  })

  it('switches modern-light ANSI clamping between non-fullscreen, clean fullscreen, and overlapping underlay fullscreen', async () => {
    const resizeCallbacks: Array<() => void> = []
    const origRO = globalThis.ResizeObserver
    globalThis.ResizeObserver = class {
      cb: () => void
      constructor(cb: () => void) {
        this.cb = cb
        resizeCallbacks.push(cb)
      }
      observe() {}
      unobserve() {}
      disconnect() {}
    } as unknown as typeof ResizeObserver

    const swBanner = document.createElement('div')
    document.body.appendChild(swBanner)
    let scrollBottom = 700
    let swTop = 740
    swBanner.getBoundingClientRect = () =>
      ({ left: 0, top: swTop, right: 800, bottom: 800, width: 800, height: 800 - swTop, x: 0, y: swTop, toJSON: () => ({}) }) as DOMRect

    try {
      useTheme().setTheme('modern-light')
      await nextTick()
      useAgentsStore().setAgents([
        { pane_id: 'p1', project: 'demo', cwd: '/tmp', host: 'local', status: 'idle', kind: 'agent' },
      ])
      const term = useTerminalStore()
      wrapper = mount(TermView, {
        props: { paneId: 'p1', underlayEls: [swBanner] },
        attachTo: document.body,
      })
      term.content = '\x1b[38;2;103;103;103m#676767\x1b[0m'
      const scrollDom = wrapper.get('.term-scroll').element as HTMLElement
      scrollDom.getBoundingClientRect = () =>
        ({ left: 0, top: 53, right: 800, bottom: scrollBottom, width: 800, height: scrollBottom - 53, x: 0, y: 53, toJSON: () => ({}) }) as DOMRect

      await nextTick()
      // 1) Non-fullscreen modern-light clamps #676767 -> rgb(102,102,102)
      expect(wrapper.get('.ansi-stream').html()).toContain('color:rgb(102,102,102)')

      // 2) Fullscreen where swBanner is below .term-scroll (700 <= 740): preserves rgb(103,103,103)
      term.toggleFullscreen(true)
      await nextTick()
      await nextTick()
      expect(wrapper.get('.ansi-stream').html()).toContain('color:rgb(103,103,103)')

      // 3) swBanner wraps taller into .term-scroll (swTop = 680 < 700): clamps to rgb(102,102,102)
      swTop = 680
      resizeCallbacks.forEach((cb) => cb())
      await nextTick()
      expect(wrapper.get('.ansi-stream').html()).toContain('color:rgb(102,102,102)')

      // 4) TermInput grows so .term-scroll shrinks above swBanner (scrollBottom = 640 <= 680): restores rgb(103,103,103)
      scrollBottom = 640
      resizeCallbacks.forEach((cb) => cb())
      await nextTick()
      expect(wrapper.get('.ansi-stream').html()).toContain('color:rgb(103,103,103)')
    } finally {
      swBanner.remove()
      useTheme().setTheme('dark')
      useTerminalStore().toggleFullscreen(false)
      globalThis.ResizeObserver = origRO
    }
  })

  it('hides Open settings in desktop mode and shows it in mobile mode', async () => {
    const layout = useLayoutMode()
    try {
      layout.setPreference('desktop')
      const w = mountView()
      await nextTick()
      expect(w.find('button[aria-label="Open settings"]').exists()).toBe(false)
      await w.get('.mobile-only button[aria-label="More actions"]').trigger('click')
      await nextTick()
      expect(w.find('.head-menu button[aria-label="Open settings"]').exists()).toBe(false)

      layout.setPreference('mobile')
      await nextTick()
      expect(w.find('.head-menu button[aria-label="Open settings"]').exists()).toBe(true)
    } finally {
      layout.setPreference('auto')
    }
  })
})
