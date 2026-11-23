import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import CoreSessionView from './CoreSessionView.vue'
import { useCoreSessionsStore } from '../../stores/coreSessions'
import { useConnectionStore } from '../../stores/connection'
import { ws } from '../../api/ws'
import type { CoreSession } from '../../api/types'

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

function mkSession(overrides: Partial<CoreSession> = {}): CoreSession {
  return {
    session_id: 'core:local:local:t1',
    source: 'core',
    instance_id: 'local',
    machine_id: 'local',
    native_address: 't1',
    cwd: '/srv/app',
    terminal_state: 'live',
    agent_state: 'idle',
    turn: 1,
    created_ms: 1000,
    capabilities: { read: true, send: true, keys: true, files: false, git: false },
    ...overrides,
  }
}

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  vi.mocked(ws.send).mockClear()
})

describe('CoreSessionView', () => {
  it('hides Files/Git buttons when capabilities are false and shows them when true', async () => {
    const conn = useConnectionStore()
    conn.setHello('0.2.0', ['core-sessions', 'files', 'git-diff'])
    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({ capabilities: { read: true, send: true, keys: true, files: false, git: false } })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })

    const w = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
    expect(w.find('[aria-label="Browse files"]').exists()).toBe(false)
    expect(w.find('[aria-label="Git diff"]').exists()).toBe(false)

    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({ capabilities: { read: true, send: true, keys: true, files: true, git: true } })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await nextTick()
    expect(w.find('[aria-label="Browse files"]').exists()).toBe(true)
    expect(w.find('[aria-label="Git diff"]').exists()).toBe(true)
    w.unmount()
  })

  it('keeps draft local while typing, sends once on Enter, and sends bare Enter key when empty', async () => {
    const conn = useConnectionStore()
    conn.setHello('0.2.0', ['core-sessions'])
    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession()],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })

    const w = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
    vi.mocked(ws.send).mockClear() // clear initial core_session_read

    const ta = w.find('textarea.core-draft-input')
    // Empty input + Enter -> core_session_keys ['enter']
    await ta.trigger('keydown', { key: 'Enter' })
    expect(ws.send).toHaveBeenCalledTimes(1)
    expect(vi.mocked(ws.send).mock.calls[0][0]).toMatchObject({
      type: 'core_session_keys',
      session_id: 'core:local:local:t1',
      keys: ['enter'],
    })

    vi.mocked(ws.send).mockClear()
    // Editing draft sends NOTHING remotely.
    await ta.setValue('ls -la')
    expect(ws.send).not.toHaveBeenCalled()

    // Pressing Enter submits draft once via core_session_send (submit=true).
    await ta.trigger('keydown', { key: 'Enter' })
    expect(ws.send).toHaveBeenCalledTimes(1)
    expect(vi.mocked(ws.send).mock.calls[0][0]).toMatchObject({
      type: 'core_session_send',
      session_id: 'core:local:local:t1',
      text: 'ls -la',
      submit: true,
    })
    w.unmount()
  })

  it('shows password guidance banner and partial-output warning when appropriate', async () => {
    const conn = useConnectionStore()
    conn.setHello('0.2.0', ['core-sessions'])
    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession()],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    core.applyContent({
      type: 'core_session_content',
      session_id: 'core:local:local:t1',
      text: 'sudo apt update\n[sudo] password for user:',
      how: 'stitched',
      complete: false,
      why: 'blocked',
    })

    const w = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
    await nextTick()
    expect(w.text()).toContain('Showing partial or stitched output')
    expect(w.text()).toContain('hc attach t1')
    expect(w.text()).toContain('herdr-app')
    w.unmount()
  })
})
