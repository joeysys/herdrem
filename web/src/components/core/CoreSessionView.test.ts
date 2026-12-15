import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { flushPromises, mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import CoreSessionView from './CoreSessionView.vue'
import { useCoreSessionsStore } from '../../stores/coreSessions'
import { useConnectionStore } from '../../stores/connection'
import { useCmdHistoryStore } from '../../stores/cmdHistory'
import { usePrefsStore } from '../../stores/prefs'
import { useTerminalStore } from '../../stores/terminal'
import { useLayoutMode } from '../../composables/useLayoutMode'
import { resetKeyRowState } from '../../composables/useKeyRowConfig'
import { safeStorage } from '../../utils/storage'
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
    reported: true,
    raw_status: { state: 'idle', app: 'antigravity' },
    turn: 1,
    created_ms: 1000,
    capabilities: { read: true, send: true, keys: true, files: false, git: false },
    ...overrides,
  }
}

function dispatchEnter(el: Element) {
  el.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', cancelable: true, bubbles: true }))
  el.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true }))
}

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  safeStorage.removeItem('herdrem_key_row_agent')
  safeStorage.removeItem('herdrem_key_row_shell')
  safeStorage.removeItem('herdrem_core_view_mode')
  safeStorage.removeItem('herdrem_cmd_history')
  resetKeyRowState()
  vi.mocked(ws.send).mockClear()
})

// Live-terminal paints are coalesced through requestAnimationFrame — wait one
// frame plus a Vue tick before asserting on live screen state.
async function waitPaint() {
  await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()))
  await nextTick()
}

describe('CoreSessionView', () => {
  it('defaults to colored Observe mode when live & attachable and persists manual view switches', async () => {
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
    expect(modeBtns.map((b) => b.text())).toEqual(['Observe', 'Live', 'Text'])
    expect(modeBtns[0].classes()).toContain('active')
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_attach_open',
      session_id: 'core:local:local:t1',
      mode: 'observe',
    }))

    // Switching to Text persists preference across remounts.
    await modeBtns[2].trigger('click')
    await nextTick()
    expect(modeBtns[2].classes()).toContain('active')
    expect(w.find('.core-reader-wrap').exists()).toBe(true)
    w.unmount()

    vi.mocked(ws.send).mockClear()
    const w2 = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
    await nextTick()
    expect(w2.findAll('.mode-btn')[2].classes()).toContain('active')
    expect(ws.send).not.toHaveBeenCalledWith(expect.objectContaining({ type: 'core_attach_open' }))
    w2.unmount()
  })

  it('auto-switches between ShellKeys and TermInput when a Core shell launches and exits an agent', async () => {
    const conn = useConnectionStore()
    conn.setHello('0.2.0', ['core-sessions'])
    const prefs = usePrefsStore()
    prefs.setSkills([{ label: 'Review', template: '{prefix}review' }])
    const core = useCoreSessionsStore()

    // 1. Plain shell session -> ShellKeys with default-open input box.
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({
        argv: ['/usr/bin/fish'],
        foreground_name: 'fish',
        agent_state: 'no_agent',
        reported: false,
        raw_status: undefined,
      })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })

    const w = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
    await nextTick()
    expect(w.find('[aria-label="Shell commands"]').exists()).toBe(true)
    expect(w.find('[aria-label="Skills"]').exists()).toBe(false)
    expect(w.find('textarea[aria-label="Command to send to shell"]').exists()).toBe(true)

    // Keep an unsent draft across mode switch.
    await w.get('textarea.cmd').setValue('draft text')

    // 2. User runs agy inside that terminal -> switches to Agent TermInput.
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({
        argv: ['/usr/bin/fish'],
        foreground_name: 'mgraftcp',
        agent_state: 'idle',
        reported: true,
        raw_status: { state: 'idle', app: 'antigravity' },
      })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await nextTick()
    expect(w.find('[aria-label="Skills"]').exists()).toBe(true)
    expect(w.find('[aria-label="Agent commands"]').exists()).toBe(true)
    expect(w.find('[aria-label="Shell commands"]').exists()).toBe(false)
    expect(w.get('textarea.cmd').attributes('aria-label')).toBe('Command to send to pane')
    expect(w.get('button.send-btn').text()).toBe('send')
    expect((w.get('textarea.cmd').element as HTMLTextAreaElement).value).toBe('draft text')

    // 3. Agent exits back to shell -> switches back to ShellKeys.
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({
        argv: ['/usr/bin/fish'],
        foreground_name: 'fish',
        agent_state: 'recovered_shell',
        reported: true,
        raw_status: undefined,
      })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await nextTick()
    expect(w.find('[aria-label="Shell commands"]').exists()).toBe(true)
    expect(w.find('[aria-label="Skills"]').exists()).toBe(false)
    w.unmount()
  })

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

  it('keeps draft local while typing, sends once on Enter, records history on ack, and sends bare Enter key when empty', async () => {
    const conn = useConnectionStore()
    conn.setHello('0.2.0', ['core-sessions'])
    const core = useCoreSessionsStore()
    const history = useCmdHistoryStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession()],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })

    const w = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
    vi.mocked(ws.send).mockClear() // clear initial core_session_read

    const ta = w.get('textarea.cmd')
    // Empty input + Enter -> core_session_keys ['enter']
    dispatchEnter(ta.element)
    await nextTick()
    expect(ws.send).toHaveBeenCalledTimes(1)
    expect(vi.mocked(ws.send).mock.calls[0][0]).toMatchObject({
      type: 'core_session_keys',
      session_id: 'core:local:local:t1',
      keys: ['enter'],
    })

    vi.mocked(ws.send).mockClear()
    // Editing draft sends NOTHING remotely.
    await ta.setValue('explain the core adapter')
    expect(ws.send).not.toHaveBeenCalled()

    // Pressing Enter submits draft once via core_session_send (submit=true).
    dispatchEnter(ta.element)
    await nextTick()
    expect(ws.send).toHaveBeenCalledTimes(1)
    const sentMsg = vi.mocked(ws.send).mock.calls[0][0] as { type: string; request_id: string }
    expect(sentMsg).toMatchObject({
      type: 'core_session_send',
      session_id: 'core:local:local:t1',
      text: 'explain the core adapter',
      submit: true,
    })
    // History is recorded only after ack.
    expect(history.entries).toHaveLength(0)

    core.applyAck({
      type: 'core_session_ack',
      op: 'core_session_send',
      session_id: 'core:local:local:t1',
      turn: 2,
      request_id: sentMsg.request_id,
    })
    await flushPromises()
    expect(history.entries).toHaveLength(1)
    expect(history.entries[0]).toMatchObject({
      c: 'explain the core adapter',
      k: 'ag',
      a: 'agy',
    })
    expect((ta.element as HTMLTextAreaElement).value).toBe('')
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
    expect(w.find('.approve-bar').exists()).toBe(false)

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
    expect(w.find('.approve-bar').exists()).toBe(true)
    expect(w.find('.qa-checked').text()).toBe('Verified')

    vi.mocked(ws.send).mockClear()
    await w.findAll('.appr-btn')[0].trigger('click')
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_session_approve',
      session_id: 'core:local:local:t1',
      prompt_id: 'sha256-prompt-1',
      option_index: 0,
      boot_id: 'boot-xyz',
    }))
    w.unmount()
  })

  it('supports Live interactive two-phase fill->send (single-line), atomic send (multi-line), and verified password input', async () => {
    const conn = useConnectionStore()
    conn.setHello('0.2.0', ['core-sessions', 'core-attach'])
    const core = useCoreSessionsStore()
    const history = useCmdHistoryStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({ capabilities: { read: true, send: true, keys: true, attach: true, files: false, git: false } })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })

    const w = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
    await nextTick()
    const modeBtns = w.findAll('.mode-btn')
    expect(modeBtns.map((b) => b.text())).toEqual(['Observe', 'Live', 'Text'])
    // Observe mode uses single-phase send.
    expect(w.get('button.send-btn').text()).toBe('send')

    vi.mocked(ws.send).mockClear()
    await modeBtns[1].trigger('click') // Switch to Live interactive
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

    // Live Agent mode switches primary button to two-phase `fill` (no redundant pre-fill button).
    expect(w.get('button.send-btn').text()).toBe('fill')
    expect(w.find('.prefill-btn').exists()).toBe(false)

    // 1. Single-line fill before ?2004h sends core_attach_input paste=false, submit=false,
    //    then arms green `send` on ack, and 2nd submit sends CR over live attach + records history.
    await w.get('textarea.cmd').setValue('single line')
    await nextTick()
    expect(w.get('button.send-btn').text()).toBe('fill')
    vi.mocked(ws.send).mockClear()
    await w.get('form.input-row').trigger('submit')
    const fillMsg1 = vi.mocked(ws.send).mock.calls[0][0] as { request_id: string }
    expect(fillMsg1).toMatchObject({
      type: 'core_attach_input',
      attach_id: 'att-1',
      text: 'single line',
      paste: false,
      submit: false,
    })
    expect(history.entries).toHaveLength(0)

    core.applyAck({
      type: 'core_session_ack',
      op: 'core_attach_input',
      session_id: 'core:local:local:t1',
      turn: 1,
      request_id: fillMsg1.request_id,
    })
    await flushPromises()
    expect(w.get('button.send-btn').text()).toBe('send')
    expect(w.get('button.send-btn').classes()).toContain('armed')
    expect((w.get('textarea.cmd').element as HTMLTextAreaElement).value).toBe('')

    vi.mocked(ws.send).mockClear()
    await w.get('form.input-row').trigger('submit')
    await flushPromises()
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_attach_input',
      attach_id: 'att-1',
      data_b64: btoa('\r'),
    }))
    expect(history.entries.map((e) => e.c)).toEqual(['single line'])
    expect(w.get('button.send-btn').text()).toBe('fill')

    // 2. After ?2004h mode-on output, single-line fill wraps with paste=true, submit=false.
    core.applyAttachData({
      type: 'core_attach_data',
      attach_id: 'att-1',
      session_id: 'core:local:local:t1',
      data_b64: btoa('\x1b[?2004h'),
    })
    await waitPaint()
    await w.get('textarea.cmd').setValue('single wrapped')
    await nextTick()
    vi.mocked(ws.send).mockClear()
    await w.get('form.input-row').trigger('submit')
    const fillMsg2 = vi.mocked(ws.send).mock.calls[0][0] as { request_id: string }
    expect(fillMsg2).toMatchObject({
      type: 'core_attach_input',
      attach_id: 'att-1',
      text: 'single wrapped',
      paste: true,
      submit: false,
    })
    core.applyAck({
      type: 'core_session_ack',
      op: 'core_attach_input',
      session_id: 'core:local:local:t1',
      turn: 1,
      request_id: fillMsg2.request_id,
    })
    await flushPromises()

    // 3. Multi-line text in Live mode seamlessly switches primary button to atomic `send`
    //    (via core_session_send) instead of failing multi-line attach pre-fill.
    await w.get('textarea.cmd').setValue('line A\nline B')
    await nextTick()
    expect(w.get('button.send-btn').text()).toBe('send')
    expect(w.get('button.send-btn').classes()).not.toContain('armed')
    vi.mocked(ws.send).mockClear()
    await w.get('form.input-row').trigger('submit')
    const multiMsg = vi.mocked(ws.send).mock.calls[0][0] as { request_id: string }
    expect(multiMsg).toMatchObject({
      type: 'core_session_send',
      session_id: 'core:local:local:t1',
      text: 'line A\nline B',
      submit: true,
    })
    core.applyAck({
      type: 'core_session_ack',
      op: 'core_session_send',
      session_id: 'core:local:local:t1',
      turn: 2,
      request_id: multiMsg.request_id,
    })
    await flushPromises()
    expect((w.get('textarea.cmd').element as HTMLTextAreaElement).value).toBe('')

    // 4. When a password prompt appears on the live VT screen, switch to verified password input.
    core.applyAttachData({
      type: 'core_attach_data',
      attach_id: 'att-1',
      session_id: 'core:local:local:t1',
      data_b64: btoa('[sudo] password for user:'),
    })
    await waitPaint()
    const pwInput = w.find('input[type="password"]')
    expect(pwInput.exists()).toBe(true)
    await pwInput.setValue('my-secret')
    vi.mocked(ws.send).mockClear()
    await w.get('form.input-row').trigger('submit')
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

    // 5. A half-typed secret is wiped when the live attach drops; while the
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
    core.applyAttachData({
      type: 'core_attach_data',
      attach_id: 'att-2',
      session_id: 'core:local:local:t1',
      data_b64: btoa('[sudo] password for user:'),
    })
    await waitPaint()
    const pwInput2 = w.find('input[type="password"]')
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

    // Starts in Observe mode (terminal stubbed), then the session finishes.
    expect(w.findAll('.mode-btn')[0].classes()).toContain('active')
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
    expect(w.get('textarea.cmd').attributes('disabled')).toBeDefined()

    vi.advanceTimersByTime(4000)
    await nextTick()
    expect(ws.send).not.toHaveBeenCalled()

    vi.useRealTimers()
    w.unmount()
  })

  it('aligns top-right header buttons with TermView (Files/Diff/Todo/Search/History/Fullscreen/Refresh) and hides Settings in desktop mode', async () => {
    const layout = useLayoutMode()
    const conn = useConnectionStore()
    conn.setHello('0.2.0', ['core-sessions', 'files', 'git-diff'])
    const core = useCoreSessionsStore()
    const term = useTerminalStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({
        space_label: 'herdrem-v2',
        branch: 'feat/tasks-v2',
        capabilities: { read: true, send: true, keys: true, attach: true, files: true, git: true },
      })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    conn.setHello('0.2.0', ['core-sessions', 'core-attach', 'files', 'git-diff'])
    core.applyContent({
      type: 'core_session_content',
      session_id: 'core:local:local:t1',
      text: 'hello core\nmatch needle here\n',
      how: 'history',
      complete: true,
    })

    layout.setPreference('desktop')
    const w = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
    try {
      await nextTick()
      const desktopLabels = w.findAll('.head-actions.desktop-only > button').map((b) => b.attributes('aria-label'))
      expect(desktopLabels).toEqual([
        'Browse files',
        'Git diff',
        'Todo notes',
        'Search output',
        'Input history',
        'Toggle fullscreen',
        'Refresh output',
      ])
      // Desktop mode must NEVER render the Settings button in the terminal header.
      expect(w.find('button[aria-label="Open settings"]').exists()).toBe(false)
      // Header mirrors TermView: single-line title + subtitle + status-badge; mode switch lives inside .desktop-only.
      expect(w.find('.term-title .name').text()).toBeTruthy()
      expect(w.find('.term-title .pane-id').text()).toBe('herdrem-v2 · ⎇ feat/tasks-v2 · t1')
      expect(w.find('.status-badge').text().toLowerCase()).toContain('idle')
      expect(w.find('.head-actions.desktop-only .core-mode-switch').exists()).toBe(true)
      expect(w.find('.term-head > .core-mode-switch').exists()).toBe(false)

      // Todo panel opens from header.
      await w.get('.desktop-only button[aria-label="Todo notes"]').trigger('click')
      await nextTick()
      expect(w.find('.todo-panel').exists()).toBe(true)

      // Search opens FindBar.
      await w.get('.desktop-only button[aria-label="Search output"]').trigger('click')
      await nextTick()
      expect(w.find('.find-bar').exists()).toBe(true)

      // Fullscreen toggles overlay class & store flag.
      await w.get('.desktop-only button[aria-label="Toggle fullscreen"]').trigger('click')
      await nextTick()
      expect(term.fullscreen).toBe(true)
      expect(w.get('.core-view').classes()).toContain('fullscreen')
      term.toggleFullscreen(false)

      // Mobile mode collapses mode switching + Settings into the More dropdown menu.
      layout.setPreference('mobile')
      await nextTick()
      await w.get('.mobile-only button[aria-label="More actions"]').trigger('click')
      await nextTick()
      const mobileModes = w.findAll('.head-menu .menu-mode-btn')
      expect(mobileModes.map((b) => b.text())).toEqual(['Observe', 'Live', 'Text'])
      expect(mobileModes[0].classes()).toContain('active')
      await mobileModes[2].trigger('click')
      await nextTick()
      expect(w.find('.head-menu').exists()).toBe(false)
      expect(w.find('.core-reader-wrap').exists()).toBe(true)

      // Re-open menu and verify Settings action works.
      await w.get('.mobile-only button[aria-label="More actions"]').trigger('click')
      await nextTick()
      expect(w.findAll('.head-menu .menu-mode-btn')[2].classes()).toContain('active')
      const mobileSettings = w.find('.head-menu button[aria-label="Open settings"]')
      expect(mobileSettings.exists()).toBe(true)
      await mobileSettings.trigger('click')
      expect(w.emitted('openSettings')).toHaveLength(1)
    } finally {
      layout.setPreference('auto')
      w.unmount()
    }
  })

  it('linkifies file paths and emits openFile when authorized, and disables links when unauthorized', async () => {
    const conn = useConnectionStore()
    conn.setHello('0.2.0', ['core-sessions', 'files'])
    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({ capabilities: { read: true, send: true, keys: true, files: true, git: false } })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    core.applyContent({
      type: 'core_session_content',
      session_id: 'core:local:local:t1',
      text: 'Failed at web/src/App.vue:42\n',
      how: 'history',
      complete: true,
    })

    const w = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
    await nextTick()
    const link = w.find('a.term-file-link')
    expect(link.exists()).toBe(true)
    await link.trigger('click')
    expect(w.emitted('openFile')).toEqual([[{ path: 'web/src/App.vue', line: 42, sessionId: 'core:local:local:t1' }]])

    // Revoking files capability removes clickable file links immediately.
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({ capabilities: { read: true, send: true, keys: true, files: false, git: false } })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await nextTick()
    expect(w.find('a.term-file-link').exists()).toBe(false)
    w.unmount()
  })

  it('shows done badge aligned with TUI, marks idle on click, and auto-marks after autoMarkReadMs', async () => {
    vi.useFakeTimers()
    try {
      const conn = useConnectionStore()
      conn.setHello('0.2.0', ['core-sessions', 'core-mark-read'])
      const core = useCoreSessionsStore()
      core.applySnapshot({
        type: 'core_sessions',
        sessions: [mkSession({ agent_state: 'done', raw_status: { state: 'done', app: 'antigravity' } })],
        sources: [{ instance_id: 'local', health: 'ready' }],
      })

      const w = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
      await nextTick()

      const badge = w.get('.status-badge')
      expect(badge.text().trim()).toBe('done')
      expect(badge.classes()).toContain('clickable')
      expect(badge.attributes('title')).toBe('Click to mark as idle')

      // Manual click on done badge sends core_session_mark_read
      vi.mocked(ws.send).mockClear()
      await badge.trigger('click')
      expect(ws.send).toHaveBeenCalledWith({
        type: 'core_session_mark_read',
        session_id: 'core:local:local:t1',
      })

      // Auto-mark fires after default 10s when still viewing a done session
      vi.mocked(ws.send).mockClear()
      vi.advanceTimersByTime(10_000)
      await nextTick()
      expect(ws.send).toHaveBeenCalledWith({
        type: 'core_session_mark_read',
        session_id: 'core:local:local:t1',
      })

      w.unmount()
    } finally {
      vi.useRealTimers()
    }
  })

  it('keeps CoreLiveTerminal mounted across transient WS disconnect and resumes in-place without flashing Text mode or blanking', async () => {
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
    // Switch to Live interactive mode.
    vi.mocked(ws.send).mockClear()
    await w.findAll('.mode-btn')[1].trigger('click')
    await nextTick()
    const open1 = vi.mocked(ws.send).mock.calls
      .map((c) => c[0] as { type: string; req_id?: string })
      .find((m) => m.type === 'core_attach_open')!
    core.applyAttachOpened({
      type: 'core_attach_opened',
      attach_id: 'att-live-1',
      session_id: 'core:local:local:t1',
      mode: 'interactive',
      cols: 80,
      rows: 24,
      resize_notifications: false,
      automatic_input: true,
      req_id: open1.req_id,
    })
    core.applyAttachData({
      type: 'core_attach_data',
      attach_id: 'att-live-1',
      session_id: 'core:local:local:t1',
      data_b64: btoa('Live painted output before drop'),
    })
    await waitPaint()
    expect(w.find('.core-live-wrap').exists()).toBe(true)
    expect(w.text()).toContain('Live painted output before drop')

    // Simulate transient WebSocket disconnect (features cleared, hasLiveHello=false, attach marked closed).
    vi.mocked(ws.send).mockClear()
    conn.features = []
    conn.hasLiveHello = false
    core.noteDisconnect()
    await nextTick()

    // Must stay mounted in Live mode — NEVER fall back to Text mode or clear painted text.
    expect(w.find('.core-live-wrap').exists()).toBe(true)
    expect(w.find('.core-reader-wrap').exists()).toBe(false)
    expect(w.text()).toContain('Live painted output before drop')
    expect(ws.send).not.toHaveBeenCalled()

    // Reconnect hello arrives -> auto-resumes in-place with resumed: true and zero blanking.
    conn.setHello('0.2.0', ['core-sessions', 'core-attach'])
    await nextTick()
    const openCalls = vi.mocked(ws.send).mock.calls
      .map((c) => c[0] as { type: string; resumed?: boolean; req_id?: string })
      .filter((m) => m.type === 'core_attach_open')
    expect(openCalls).toHaveLength(1)
    expect(openCalls[0].resumed).toBe(true)
    expect(w.text()).toContain('Live painted output before drop')

    // core_attach_opened preserves last painted screen until DATA arrives and sends no extra resize.
    vi.mocked(ws.send).mockClear()
    core.applyAttachOpened({
      type: 'core_attach_opened',
      attach_id: 'att-live-2',
      session_id: 'core:local:local:t1',
      mode: 'interactive',
      cols: 80,
      rows: 24,
      resize_notifications: false,
      automatic_input: true,
      req_id: openCalls[0].req_id,
    })
    await nextTick()
    expect(w.text()).toContain('Live painted output before drop')
    expect(ws.send).not.toHaveBeenCalledWith(expect.objectContaining({ type: 'core_attach_resize' }))

    // Snapshot arriving afterwards does NOT trigger a duplicate reconnect.
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkSession({ capabilities: { read: true, send: true, keys: true, attach: true, files: false, git: false } })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await nextTick()
    expect(ws.send).not.toHaveBeenCalledWith(expect.objectContaining({ type: 'core_attach_open' }))

    // Fresh DATA replaces painted output seamlessly.
    core.applyAttachData({
      type: 'core_attach_data',
      attach_id: 'att-live-2',
      session_id: 'core:local:local:t1',
      data_b64: btoa('Refreshed after reconnect'),
    })
    await waitPaint()
    expect(w.text()).toContain('Refreshed after reconnect')

    // If a subsequent live hello removes core-attach, fall back cleanly to Text mode.
    conn.setHello('0.2.0', ['core-sessions'])
    await nextTick()
    expect(w.find('.core-reader-wrap').exists()).toBe(true)
    expect(w.find('.core-live-wrap').exists()).toBe(false)
    w.unmount()
  })

  it('labels exited sessions as exited (not finished) and lets users delete them from the banner', async () => {
    const conn = useConnectionStore()
    conn.setHello('0.2.0', ['core-sessions'])
    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [
        mkSession({
          terminal_state: 'finished',
          agent_state: 'finished',
          exit_code: 0,
          capabilities: { read: true, send: false, keys: false, files: false, git: false, remove: true },
        }),
      ],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })

    const w = mount(CoreSessionView, { props: { sessionId: 'core:local:local:t1' } })
    await nextTick()
    expect(w.get('.status-badge').text().trim()).toBe('exited (0)')
    expect(w.get('.status-badge').classes()).toContain('exited')

    vi.mocked(ws.send).mockClear()
    const delBtn = w.get('.banner-danger-btn')
    expect(delBtn.text()).toBe('Delete session')
    await delBtn.trigger('click')
    const sent = vi.mocked(ws.send).mock.calls[0][0] as { type: string; session_id: string; req_id: string }
    expect(sent).toMatchObject({ type: 'core_session_remove', session_id: 'core:local:local:t1' })

    core.applySnapshot({
      type: 'core_sessions',
      rev: 2,
      req_id: sent.req_id,
      sessions: [],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await flushPromises()
    expect(w.emitted('back')).toHaveLength(1)
    w.unmount()
  })
})
