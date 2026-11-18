import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import TermView from './TermView.vue'
import { useAgentsStore } from '../../stores/connection'
import { useTerminalStore } from '../../stores/terminal'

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

  it('clicking fullscreen in the phone menu applies the overlay and requests the browser API', async () => {
    const w = mountView()
    await toggleViaPhoneMenu(w)
    const section = w.get('[aria-label="Terminal"]')
    expect(section.classes()).toContain('fullscreen')
    expect(useTerminalStore().fullscreen).toBe(true)
    expect(request).toHaveBeenCalledTimes(1)
    expect(request).toHaveBeenCalledWith({ navigationUI: 'hide' })
    expect(request.mock.contexts[0]).toBe(section.element)
    expect(section.get('.desktop-only button[aria-label="Toggle fullscreen"]').attributes('aria-pressed')).toBe('true')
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

  it('exits browser fullscreen when the terminal unmounts while held', async () => {
    const w = mountView()
    await toggleViaPhoneMenu(w)
    expect(currentFs).toBe(w.get('[aria-label="Terminal"]').element)
    w.unmount()
    wrapper = null
    expect(exit).toHaveBeenCalledTimes(1)
  })
})
