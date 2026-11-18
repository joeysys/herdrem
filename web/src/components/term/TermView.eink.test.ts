import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import TermView from './TermView.vue'
import { useAgentsStore } from '../../stores/connection'
import { useTerminalStore } from '../../stores/terminal'
import { EINK_TERM_PAINT_MS, EINK_TERM_POLL_MS, useTheme } from '../../composables/useTheme'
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
})
