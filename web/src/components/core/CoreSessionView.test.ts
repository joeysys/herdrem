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

// Live-terminal paints are coalesced through requestAnimationFrame — wait one
// frame plus a Vue tick before asserting on live screen state.
async function waitPaint() {
  await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()))
  await nextTick()
}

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

  it('shows verified quick-approval bar ONLY when server returns approval prompt, and sends prompt_id', async () => {
    const conn = useConnectionStore()
    conn.setHello('0.2.0', ['core-sessions', 'core-approval'], 'boot-xyz')
    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({ agent_state: 'blocked', turn: 3 })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })

    const w = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
    await nextTick()
    // Blocked WITHOUT server-verified approval must NOT guess y/n buttons.
    expect(w.find('.core-approve-bar').exists()).toBe(false)

    // Deliver server-verified approval prompt with prompt_id.
    core.applyContent({
      type: 'core_session_content',
      session_id: 'core:local:local:t1',
      text: '1. Yes\n2. No\n',
      how: 'screen',
      complete: false,
      why: 'blocked',
      approval: {
        prompt_id: 'sha256-prompt-1',
        turn: 3,
        kind: 'numbered',
        options: [
          { index: 0, label: 'Yes', full: 'Yes', tone: 'yes', action: 'keys' },
          { index: 1, label: 'No', full: 'No', tone: 'no', action: 'keys' },
        ],
      },
    })
    await nextTick()
    expect(w.find('.core-approve-bar').exists()).toBe(true)
    expect(w.find('.qa-verified-badge').text()).toBe('Verified')

    vi.mocked(ws.send).mockClear()
    await w.findAll('.core-appr-btn')[0].trigger('click')
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_session_approve',
      session_id: 'core:local:local:t1',
      prompt_id: 'sha256-prompt-1',
      option_index: 0,
      boot_id: 'boot-xyz',
    }))
    w.unmount()
  })

  it('supports Live interactive attach pre-fill and verified password input', async () => {
    const conn = useConnectionStore()
    conn.setHello('0.2.0', ['core-sessions', 'core-attach'])
    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({ capabilities: { read: true, send: true, keys: true, attach: true, files: false, git: false } })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })

    const w = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
    await nextTick()
    const modeBtns = w.findAll('.mode-btn')
    expect(modeBtns.map((b) => b.text())).toEqual(['Text', 'Observe', 'Live'])

    vi.mocked(ws.send).mockClear()
    await modeBtns[2].trigger('click') // Switch to Live interactive
    const openCall = vi.mocked(ws.send).mock.calls.find((c) => (c[0] as { type: string }).type === 'core_attach_open')
    expect(openCall).toBeTruthy()
    const openReq = openCall![0] as { req_id?: string }

    core.applyAttachOpened({
      type: 'core_attach_opened',
      attach_id: 'att-1',
      session_id: 'core:local:local:t1',
      mode: 'interactive',
      cols: 80,
      rows: 24,
      resize_notifications: false,
      automatic_input: true,
      req_id: openReq.req_id,
    })
    await nextTick()

    // 1. Multi-line pre-fill stays local with zero WS frames and an explanatory button hint.
    await w.find('textarea.core-draft-input').setValue('line A\nline B')
    await nextTick()
    expect(w.find('.core-prefill-btn').attributes('title')).toContain('Multi-line pre-fill is not supported')
    vi.mocked(ws.send).mockClear()
    await w.find('.core-prefill-btn').trigger('click')
    await nextTick()
    expect(ws.send).not.toHaveBeenCalled()
    expect((w.find('textarea.core-draft-input').element as HTMLTextAreaElement).value).toBe('line A\nline B')
    expect(w.find('.core-send-note').text()).toBe('Multi-line pre-fill stays in your local draft. Use Send to submit it.')

    // Single-line pre-fill before ?2004h sends paste=false, submit=false.
    await w.find('textarea.core-draft-input').setValue('single line')
    await nextTick()
    vi.mocked(ws.send).mockClear()
    await w.find('.core-prefill-btn').trigger('click')
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_attach_input',
      attach_id: 'att-1',
      text: 'single line',
      paste: false,
      submit: false,
    }))

    // 2. Even after ?2004h mode-on output, multi-line pre-fill STILL stays local with zero WS frames.
    core.applyAttachData({
      type: 'core_attach_data',
      attach_id: 'att-1',
      session_id: 'core:local:local:t1',
      data_b64: btoa('\x1b[?2004h'),
    })
    await waitPaint()
    await w.find('textarea.core-draft-input').setValue('line A\nline B')
    await nextTick()
    vi.mocked(ws.send).mockClear()
    await w.find('.core-prefill-btn').trigger('click')
    await nextTick()
    expect(ws.send).not.toHaveBeenCalled()
    expect((w.find('textarea.core-draft-input').element as HTMLTextAreaElement).value).toBe('line A\nline B')
    expect(w.find('.core-send-note').text()).toBe('Multi-line pre-fill stays in your local draft. Use Send to submit it.')

    // Single-line pre-fill after ?2004h wraps with paste=true, submit=false.
    await w.find('textarea.core-draft-input').setValue('single wrapped')
    await nextTick()
    vi.mocked(ws.send).mockClear()
    await w.find('.core-prefill-btn').trigger('click')
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_attach_input',
      attach_id: 'att-1',
      text: 'single wrapped',
      paste: true,
      submit: false,
    }))

    // When a password prompt appears on the live VT screen, switch to verified password input.
    core.applyAttachData({
      type: 'core_attach_data',
      attach_id: 'att-1',
      session_id: 'core:local:local:t1',
      data_b64: btoa('[sudo] password for user:'),
    })
    await waitPaint()
    const pwInput = w.find('input.core-secret-input')
    expect(pwInput.exists()).toBe(true)
    await pwInput.setValue('my-secret')
    vi.mocked(ws.send).mockClear()
    await w.find('form.core-secret-form').trigger('submit')
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_attach_input',
      attach_id: 'att-1',
      text: 'my-secret',
      secret: true,
      submit: true,
      expect_tail: '[sudo] password for user:',
    }))
    // Password field clears immediately after submit.
    expect((pwInput.element as HTMLInputElement).value).toBe('')

    // 3. A half-typed secret is wiped when the live attach drops; while the
    //    stream is down the banner explains how to reconnect instead of
    //    offering a no-op "Switch to Live Attach" button.
    await pwInput.setValue('partial-secret')
    core.applyAttachClosed({
      type: 'core_attach_closed',
      attach_id: 'att-1',
      session_id: 'core:local:local:t1',
      reason: 'disconnected',
    })
    await nextTick()
    const banner = w.find('.core-banner.secret')
    expect(banner.exists()).toBe(true)
    expect(banner.text()).toContain('Live Attach is not connected. Reconnect to continue securely.')
    expect(banner.find('.secret-switch-btn').exists()).toBe(false)

    // Re-opening the stream brings the secret form back with an empty value.
    vi.mocked(ws.send).mockClear()
    core.openAttach('core:local:local:t1', 'interactive', 80, 24)
    const reopenReq = vi.mocked(ws.send).mock.calls[0][0] as { req_id?: string }
    core.applyAttachOpened({
      type: 'core_attach_opened',
      attach_id: 'att-2',
      session_id: 'core:local:local:t1',
      mode: 'interactive',
      cols: 80,
      rows: 24,
      resize_notifications: false,
      automatic_input: true,
      req_id: reopenReq.req_id,
    })
    // The fresh stream re-prints the prompt; the secret form must come back
    // empty — the half-typed value was wiped when the attach dropped.
    core.applyAttachData({
      type: 'core_attach_data',
      attach_id: 'att-2',
      session_id: 'core:local:local:t1',
      data_b64: btoa('[sudo] password for user:'),
    })
    await waitPaint()
    const pwInput2 = w.find('input.core-secret-input')
    expect(pwInput2.exists()).toBe(true)
    expect((pwInput2.element as HTMLInputElement).value).toBe('')
    w.unmount()
  })

  it('drops back to text on finish and stops all reads once the session is removed', async () => {
    const conn = useConnectionStore()
    conn.setHello('0.2.0', ['core-sessions', 'core-attach'])
    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({ capabilities: { read: true, send: true, keys: true, attach: true, files: false, git: false } })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })

    vi.useFakeTimers()
    const w = mount(CoreSessionView, {
      props: { sessionId: 'core:local:local:t1' },
      global: { stubs: { CoreLiveTerminal: true } },
    })
    await nextTick()

    // Enter Observe mode (terminal stubbed), then the session finishes.
    await w.findAll('.mode-btn')[1].trigger('click')
    vi.mocked(ws.send).mockClear()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({ terminal_state: 'finished', capabilities: { read: true, send: true, keys: true, attach: true, files: false, git: false } })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await nextTick()

    // canAttach dropped -> watcher forces text view and issues exactly one read.
    expect(w.find('.core-reader-wrap').exists()).toBe(true)
    const reads = vi.mocked(ws.send).mock.calls.filter((c) => (c[0] as { type: string }).type === 'core_session_read')
    expect(reads).toHaveLength(1)
    expect(w.text()).toContain('Terminal process exited')

    // The session then disappears from an authoritative snapshot: removed
    // banner shows, input is disabled, and no further reads are issued even
    // after the poll interval fires.
    vi.mocked(ws.send).mockClear()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await nextTick()
    expect(w.text()).toContain('This Core session was removed')
    expect(w.find('textarea.core-draft-input').attributes('disabled')).toBeDefined()

    vi.advanceTimersByTime(4000)
    await nextTick()
    expect(ws.send).not.toHaveBeenCalled()

    vi.useRealTimers()
    w.unmount()
  })
})
