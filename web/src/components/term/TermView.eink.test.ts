import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import TermView from './TermView.vue'
import { useAgentsStore } from '../../stores/connection'
import { useTerminalStore } from '../../stores/terminal'
import { EINK_INPUT_ECHO_MS, EINK_TERM_PAINT_MS, EINK_TERM_POLL_MS, useTheme } from '../../composables/useTheme'
import '../../styles/themes.css'
import { ws } from '../../api/ws'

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

function mountView() {
  useAgentsStore().setAgents([
    { pane_id: 'p1', project: 'demo', cwd: '/tmp', host: 'local', status: 'idle', kind: 'agent' },
  ])
  wrapper = mount(TermView, { props: { paneId: 'p1' }, attachTo: document.body })
  return wrapper
}

async function flush() {
  await nextTick()
  await nextTick()
}

function paneReads() {
  return vi.mocked(ws.send).mock.calls
    .map((c) => c[0] as { type?: string; poll?: boolean })
    .filter((m) => m.type === 'read_pane' && m.poll === true)
}

const CLIENT_H = 400

/** jsdom has no layout: derive the scroller's height from the rendered lines. */
function fakeLayout(el: HTMLElement) {
  let top = 0
  const height = () => {
    const text = el.querySelector('.ansi-stream')?.textContent ?? ''
    return text.split('\n').length * 20
  }
  Object.defineProperty(el, 'scrollHeight', { configurable: true, get: height })
  Object.defineProperty(el, 'clientHeight', { configurable: true, get: () => CLIENT_H })
  Object.defineProperty(el, 'scrollTop', {
    configurable: true,
    get: () => top,
    set: (v: number) => { top = Math.max(0, Math.min(v, height() - CLIENT_H)) },
  })
}

beforeEach(() => {
  setActivePinia(createPinia())
  useTheme().setTheme('dark')
  vi.mocked(ws.send).mockClear()
  vi.useFakeTimers()
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  useTheme().setTheme('dark')
  vi.useRealTimers()
})

describe('TermView e-ink refresh', () => {
  it.each(['e-ink', 'e-ink-color'] as const)(
    'does not poll at the 6s default while %s is on, then polls at 15s',
    async (id) => {
      useTheme().setTheme(id)
      mountView()
      vi.mocked(ws.send).mockClear()
      await vi.advanceTimersByTimeAsync(6_000)
      expect(paneReads()).toHaveLength(0)
      await vi.advanceTimersByTimeAsync(EINK_TERM_POLL_MS - 6_000)
      expect(paneReads().length).toBeGreaterThanOrEqual(1)
    },
  )

  it.each(['e-ink', 'e-ink-color'] as const)(
    'paints the first chunk immediately and coalesces later %s updates',
    async (id) => {
      useTheme().setTheme(id)
      const w = mountView()
      const term = useTerminalStore()
      term.content = 'hello\n'
      await flush()
      expect(w.get('.ansi-stream').text()).toContain('hello')

      term.content = 'hello\nworld\n'
      await flush()
      expect(w.get('.ansi-stream').text()).not.toContain('world')

      await vi.advanceTimersByTimeAsync(EINK_TERM_PAINT_MS)
      await flush()
      expect(w.get('.ansi-stream').text()).toContain('world')
    },
  )

  it('paints immediately on a non-eink theme', async () => {
    useTheme().setTheme('dark')
    const w = mountView()
    useTerminalStore().content = 'fast\n'
    await flush()
    expect(w.get('.ansi-stream').text()).toContain('fast')
    useTerminalStore().content = 'fast\nnow\n'
    await flush()
    expect(w.get('.ansi-stream').text()).toContain('now')
  })

  it.each(['e-ink', 'e-ink-color'] as const)(
    'follows the bottom when the delayed %s paint lands',
    async (id) => {
      useTheme().setTheme(id)
      const w = mountView()
      const term = useTerminalStore()
      const el = w.get('.term-scroll').element as HTMLElement
      fakeLayout(el)
      term.content = Array.from({ length: 50 }, (_, i) => `line ${i}`).join('\n')
      await flush()
      expect(el.scrollTop).toBe(el.scrollHeight - CLIENT_H)

      // Streamed output sits in the merge window; only the paint grows the DOM.
      term.content += 'tail line\n'
      await flush()
      expect(el.textContent).not.toContain('tail line')
      await vi.advanceTimersByTimeAsync(EINK_TERM_PAINT_MS)
      await flush()
      await flush() // the follow watcher awaits its own nextTick
      expect(el.textContent).toContain('tail line')
      expect(el.scrollTop).toBe(el.scrollHeight - CLIENT_H)
    },
  )

  it.each(['e-ink', 'e-ink-color'] as const)(
    'freezes the painted baseline when scrolling up inside the %s merge window',
    async (id) => {
      useTheme().setTheme(id)
      const w = mountView()
      const term = useTerminalStore()
      const el = w.get('.term-scroll').element as HTMLElement
      fakeLayout(el)
      term.content = Array.from({ length: 50 }, (_, i) => `line ${i}`).join('\n')
      await flush()

      term.content += 'unpainted\n'
      await flush()
      // user scrolls up while the new line is still waiting for its paint
      el.dispatchEvent(new WheelEvent('wheel', { deltaY: -100 }))
      el.scrollTop = el.scrollHeight - CLIENT_H - 100
      el.dispatchEvent(new Event('scroll'))
      await flush()
      await flush()

      expect(term.stickBottom).toBe(false)
      expect(el.textContent).not.toContain('unpainted') // froze painted, not the raw buffer
      expect(w.find('.new-output').exists()).toBe(true)
    },
  )

  it.each(['e-ink', 'e-ink-color'] as const)(
    'paints a cached pane immediately when the view switches to it under %s',
    async (id) => {
      useTheme().setTheme(id)
      const term = useTerminalStore()
      // Seed p2's cache, then clear the live buffer so the p1 mount starts
      // clean — the real reuse path keeps the component mounted with p1's
      // paint while the store swaps content on the pane switch.
      term.activePane = 'p2'
      term.setContent('p2', 'p2 output\n')
      term.activePane = ''
      term.content = ''
      const w = mountView()
      term.setContent('p1', 'p1 output\n')
      await flush()
      expect(w.get('.ansi-stream').text()).toContain('p1 output')

      await w.setProps({ paneId: 'p2' })
      await flush()
      expect(w.get('.ansi-stream').text()).toContain('p2 output')
      expect(w.get('.ansi-stream').text()).not.toContain('p1 output')
    },
  )

  it.each(['e-ink', 'e-ink-color'] as const)(
    'flushes the first echo chunk immediately after local input on %s, then coalesces later stream chunks',
    async (id) => {
      useTheme().setTheme(id)
      const w = mountView()
      const term = useTerminalStore()
      term.content = 'prompt$ '
      await flush()
      expect(w.get('.ansi-stream').text()).toContain('prompt$')

      // Local input arms one immediate echo within EINK_INPUT_ECHO_MS.
      term.sendText('ls', true)
      await vi.advanceTimersByTimeAsync(120)
      term.content = 'prompt$ ls\nfile1.txt\n'
      await flush()
      expect(w.get('.ansi-stream').text()).toContain('file1.txt')

      // Subsequent streaming chunks still coalesce to EINK_TERM_PAINT_MS.
      term.content = 'prompt$ ls\nfile1.txt\nfile2.txt\n'
      await flush()
      expect(w.get('.ansi-stream').text()).not.toContain('file2.txt')

      await vi.advanceTimersByTimeAsync(EINK_TERM_PAINT_MS)
      await flush()
      expect(w.get('.ansi-stream').text()).toContain('file2.txt')

      // An input whose echo window expired does not bypass coalescing for later background output.
      term.sendKey('Right')
      await vi.advanceTimersByTimeAsync(EINK_INPUT_ECHO_MS + 100)
      term.content += 'late background\n'
      await flush()
      expect(w.get('.ansi-stream').text()).not.toContain('late background')
    },
  )

  it.each(['e-ink', 'e-ink-color'] as const)(
    'overrides the .approve-bar gradient with flat var(--red-soft) on blocked agent and shell panes under %s',
    async (id) => {
      // Blocked agent pane (TermInput): verify dark uses linear-gradient, then e-ink overrides to flat var(--red-soft)
      useTheme().setTheme('dark')
      useAgentsStore().setAgents([
        { pane_id: 'p1', project: 'demo', cwd: '/tmp', host: 'local', status: 'blocked', kind: 'agent', prompt: 'Allow?' },
      ])
      wrapper = mount(TermView, { props: { paneId: 'p1' }, attachTo: document.body })
      await flush()
      const agentBar = wrapper.get('.term-input .approve-bar').element
      expect(getComputedStyle(agentBar).getPropertyValue('background')).toContain('linear-gradient')

      useTheme().setTheme(id)
      await flush()
      expect(getComputedStyle(agentBar).getPropertyValue('background').trim()).toBe('var(--red-soft)')
      wrapper.unmount()

      // Blocked shell pane (ShellKeys): verify dark uses linear-gradient, then e-ink overrides to flat var(--red-soft)
      useTheme().setTheme('dark')
      await flush()
      useAgentsStore().setAgents([
        { pane_id: 'p1', project: 'demo', cwd: '/tmp', host: 'local', status: 'blocked', kind: 'shell', options: ['y', 'n'] },
      ])
      wrapper = mount(TermView, { props: { paneId: 'p1' }, attachTo: document.body })
      await flush()
      const shellBar = wrapper.get('.term-input .approve-bar').element
      expect(getComputedStyle(shellBar).getPropertyValue('background')).toContain('linear-gradient')

      useTheme().setTheme(id)
      await flush()
      expect(getComputedStyle(shellBar).getPropertyValue('background').trim()).toBe('var(--red-soft)')
    },
  )
})
