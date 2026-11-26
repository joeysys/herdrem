import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { mount } from '@vue/test-utils'
import { nextTick } from 'vue'
import CoreLiveTerminal from './CoreLiveTerminal.vue'
import { useCoreSessionsStore } from '../../stores/coreSessions'
import { bytesToBase64 } from '../../utils/vtEmulator'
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

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  vi.mocked(ws.send).mockClear()
})

describe('CoreLiveTerminal', () => {
  it('opens observe attach, applies RESIZE before replacement paint, and blocks typing', async () => {
    const core = useCoreSessionsStore()
    const w = mount(CoreLiveTerminal, {
      props: { sessionId: 'core:local:local:t1', mode: 'observe', initialCols: 80, initialRows: 24 },
    })

    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_attach_open',
      session_id: 'core:local:local:t1',
      mode: 'observe',
    }))
    const openReq = vi.mocked(ws.send).mock.calls[0][0] as { req_id?: string }

    core.applyAttachOpened({
      type: 'core_attach_opened',
      attach_id: 'att-obs',
      session_id: 'core:local:local:t1',
      mode: 'observe',
      cols: 120,
      rows: 40,
      resize_notifications: true,
      automatic_input: true,
      req_id: openReq.req_id,
    })
    core.applyAttachResize({
      type: 'core_attach_resize',
      attach_id: 'att-obs',
      session_id: 'core:local:local:t1',
      cols: 132,
      rows: 45,
    })
    core.applyAttachData({
      type: 'core_attach_data',
      attach_id: 'att-obs',
      session_id: 'core:local:local:t1',
      data_b64: bytesToBase64(new TextEncoder().encode('\x18\x1b[2J\x1b[1;1HObserved live output')),
    })
    await nextTick()

    expect(w.text()).toContain('132×45')
    expect(w.text()).toContain('Observed live output')

    // Typing in observe mode sends ZERO core_attach_input messages.
    vi.mocked(ws.send).mockClear()
    await w.find('.core-live-viewport').trigger('keydown', { key: 'a' })
    expect(ws.send).not.toHaveBeenCalled()

    // Unmount cleanly detaches the attach stream.
    w.unmount()
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_attach_close',
      attach_id: 'att-obs',
    }))
  })

  it('sends raw VT keyboard bytes, focus events, and resumed reconnect in interactive mode', async () => {
    const core = useCoreSessionsStore()
    const w = mount(CoreLiveTerminal, {
      props: { sessionId: 'core:local:local:t2', mode: 'interactive', initialCols: 90, initialRows: 30 },
    })
    const openReq = vi.mocked(ws.send).mock.calls[0][0] as { req_id?: string }

    core.applyAttachOpened({
      type: 'core_attach_opened',
      attach_id: 'att-live',
      session_id: 'core:local:local:t2',
      mode: 'interactive',
      cols: 90,
      rows: 30,
      resize_notifications: false,
      automatic_input: true,
      req_id: openReq.req_id,
    })
    core.applyAttachData({
      type: 'core_attach_data',
      attach_id: 'att-live',
      session_id: 'core:local:local:t2',
      data_b64: bytesToBase64(new TextEncoder().encode('\x1b[?1h\x1b[?2004h$ ')),
    })
    await nextTick()
    vi.mocked(ws.send).mockClear()

    const vp = w.find('.core-live-viewport')
    await vp.trigger('focus')
    expect(ws.send).toHaveBeenCalledWith({
      type: 'core_attach_focus',
      attach_id: 'att-live',
      focused: true,
    })

    // ArrowUp under DECCKM (?1h) encodes to ESC O A.
    vi.mocked(ws.send).mockClear()
    await vp.trigger('keydown', { key: 'ArrowUp' })
    expect(ws.send).toHaveBeenCalledWith({
      type: 'core_attach_input',
      attach_id: 'att-live',
      data_b64: bytesToBase64(new TextEncoder().encode('\x1bOA')),
      automatic: undefined,
    })

    // Simulate stream drop and click Reconnect -> sends resumed: true.
    core.applyAttachClosed({
      type: 'core_attach_closed',
      attach_id: 'att-live',
      session_id: 'core:local:local:t2',
      reason: 'disconnected',
    })
    await nextTick()
    vi.mocked(ws.send).mockClear()
    await w.find('.live-reconnect-btn').trigger('click')
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_attach_open',
      session_id: 'core:local:local:t2',
      mode: 'interactive',
      resumed: true,
    }))
    w.unmount()
  })
})
