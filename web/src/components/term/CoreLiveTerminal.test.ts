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

// Paints are coalesced through requestAnimationFrame — wait one frame plus a
// Vue tick before asserting on rendered output.
async function waitPaint() {
  await new Promise<void>((resolve) => requestAnimationFrame(() => resolve()))
  await nextTick()
}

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
    await waitPaint()

    // Status bar hides once stream is open; grid metadata remains exposed for verification.
    expect(w.find('.core-live-status').exists()).toBe(false)
    expect(w.get('.core-live-wrap').attributes('data-grid')).toBe('132×45')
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

  it('keeps multi-line viewport paste in local draft without sending even after ?2004h, while allowing single-line pre-fill', async () => {
    const core = useCoreSessionsStore()
    const sid = 'core:local:local:t-paste'
    const w = mount(CoreLiveTerminal, {
      props: { sessionId: sid, mode: 'interactive', initialCols: 80, initialRows: 24 },
    })
    const openReq = vi.mocked(ws.send).mock.calls[0][0] as { req_id?: string }
    core.applyAttachOpened({
      type: 'core_attach_opened',
      attach_id: 'att-paste',
      session_id: sid,
      mode: 'interactive',
      cols: 80,
      rows: 24,
      resize_notifications: false,
      automatic_input: true,
      req_id: openReq.req_id,
    })
    await nextTick()

    const vp = w.find('.core-live-viewport')
    const firePaste = async (text: string) => {
      await vp.trigger('paste', {
        clipboardData: { getData: (type: string) => (type === 'text/plain' ? text : '') },
      })
      await nextTick()
    }

    // 1. Before ?2004h: multi-line paste sends zero WS requests, retains draft, sets store note.
    vi.mocked(ws.send).mockClear()
    await firePaste('first line\nsecond line')
    expect(ws.send).not.toHaveBeenCalled()
    expect(core.getDraft(sid)).toBe('first line\nsecond line')
    expect(core.sendNote(sid)).toBe('Multi-line pre-fill stays in your local draft. Use Send to submit it.')

    // Single-line paste while bracketed paste is off sends paste=false, submit=false.
    vi.mocked(ws.send).mockClear()
    await firePaste('echo hi')
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_attach_input',
      attach_id: 'att-paste',
      text: 'echo hi',
      paste: false,
      submit: false,
    }))

    // 2. Even after ?2004h mode-on output, multi-line paste STILL sends zero WS requests
    //    and preserves existing draft without overwriting or duplicating.
    core.applyAttachData({
      type: 'core_attach_data',
      attach_id: 'att-paste',
      session_id: sid,
      data_b64: bytesToBase64(new TextEncoder().encode('\x1b[?2004h')),
    })
    await waitPaint()
    expect(w.get('.core-live-wrap').attributes('data-bracketed-paste')).toBe('true')

    vi.mocked(ws.send).mockClear()
    await firePaste('alpha\nbeta')
    expect(ws.send).not.toHaveBeenCalled()
    expect(core.getDraft(sid)).toBe('first line\nsecond line\nalpha\nbeta')
    expect(core.sendNote(sid)).toBe('Multi-line pre-fill stays in your local draft. Use Send to submit it.')

    // Re-pasting the same multiline text does not duplicate it.
    await firePaste('alpha\nbeta')
    expect(core.getDraft(sid)).toBe('first line\nsecond line\nalpha\nbeta')

    // Single-line paste with bracketed paste observed on sends paste=true, submit=false.
    vi.mocked(ws.send).mockClear()
    await firePaste('single wrapped')
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_attach_input',
      attach_id: 'att-paste',
      text: 'single wrapped',
      paste: true,
      submit: false,
    }))
    w.unmount()
  })

  it('measures browser viewport grid on initial interactive mount, syncs resize-during-open, and preserves resumed/observe semantics', async () => {
    const core = useCoreSessionsStore()
    let mockW = 824
    let mockH = 396
    const origW = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientWidth')
    const origH = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientHeight')
    Object.defineProperty(HTMLElement.prototype, 'clientWidth', { configurable: true, get: () => mockW })
    Object.defineProperty(HTMLElement.prototype, 'clientHeight', { configurable: true, get: () => mockH })
    // Cell metrics come from a real <pre class="ansi-stream"> probe: 40 chars
    // in a 360x20 box => 9px char, 20px line. Viewport padding 10/10/6/6.
    const probeSeen: string[] = []
    const zeroRect = { x: 0, y: 0, top: 0, left: 0, right: 0, bottom: 0, width: 0, height: 0, toJSON: () => ({}) }
    const rectSpy = vi
      .spyOn(HTMLElement.prototype, 'getBoundingClientRect')
      .mockImplementation(function (this: HTMLElement) {
        if (this.className === 'ansi-stream') {
          probeSeen.push(this.tagName)
          return { ...zeroRect, width: 360, height: 20 } as DOMRect
        }
        return zeroRect as DOMRect
      })
    const origGcs = window.getComputedStyle.bind(window)
    const gcsSpy = vi.spyOn(window, 'getComputedStyle').mockImplementation(
      (el: Element) =>
        new Proxy(origGcs(el), {
          get(target, prop) {
            if (prop === 'paddingLeft' || prop === 'paddingRight') return '10px'
            if (prop === 'paddingTop' || prop === 'paddingBottom') return '6px'
            return Reflect.get(target, prop)
          },
        }),
    )
    try {
      // 1. Initial interactive mount uses measured 89x19 grid instead of default 80x24:
      //    floor((824 - 20) / 9) = 89, floor((396 - 12) / 20) = 19.
      const w1 = mount(CoreLiveTerminal, {
        props: { sessionId: 'core:local:local:t-size', mode: 'interactive', initialCols: 80, initialRows: 24 },
      })
      const open1 = vi.mocked(ws.send).mock.calls[0][0] as { cols: number; rows: number; req_id: string }
      expect(open1.cols).toBe(89)
      expect(open1.rows).toBe(19)
      expect(probeSeen).toContain('PRE')

      // Viewport changes BEFORE core_attach_opened arrives -> opened triggers compensatory resize.
      mockW = 984 // floor((984 - 20) / 9) = 107
      mockH = 586 // floor((586 - 12) / 20) = 28
      vi.mocked(ws.send).mockClear()
      core.applyAttachOpened({
        type: 'core_attach_opened',
        attach_id: 'att-size-1',
        session_id: 'core:local:local:t-size',
        mode: 'interactive',
        cols: 100,
        rows: 20,
        resize_notifications: false,
        automatic_input: true,
        req_id: open1.req_id,
      })
      await nextTick()
      expect(ws.send).toHaveBeenCalledWith({
        type: 'core_attach_resize',
        attach_id: 'att-size-1',
        cols: 107,
        rows: 28,
      })
      expect(w1.get('.core-live-wrap').attributes('data-grid')).toBe('107×28')

      // 2. Resumed reconnect preserves Core's returned grid without pushing a browser resize on opened.
      core.applyAttachClosed({
        type: 'core_attach_closed',
        attach_id: 'att-size-1',
        session_id: 'core:local:local:t-size',
        reason: 'disconnected',
      })
      await nextTick()
      vi.mocked(ws.send).mockClear()
      await w1.find('.live-reconnect-btn').trigger('click')
      const openResumed = vi.mocked(ws.send).mock.calls[0][0] as { req_id: string; resumed?: boolean }
      expect(openResumed.resumed).toBe(true)
      vi.mocked(ws.send).mockClear()
      core.applyAttachOpened({
        type: 'core_attach_opened',
        attach_id: 'att-size-2',
        session_id: 'core:local:local:t-size',
        mode: 'interactive',
        cols: 88,
        rows: 26,
        resize_notifications: false,
        automatic_input: true,
        req_id: openResumed.req_id,
      })
      await nextTick()
      expect(ws.send).not.toHaveBeenCalledWith(expect.objectContaining({ type: 'core_attach_resize' }))
      expect(w1.get('.core-live-wrap').attributes('data-grid')).toBe('88×26')
      w1.unmount()

      // 3. Observe mode keeps initialCols/Rows on open and follows Core's returned grid.
      vi.mocked(ws.send).mockClear()
      const wObs = mount(CoreLiveTerminal, {
        props: { sessionId: 'core:local:local:t-obs', mode: 'observe', initialCols: 80, initialRows: 24 },
      })
      const openObs = vi.mocked(ws.send).mock.calls[0][0] as { cols: number; rows: number; req_id: string }
      expect(openObs.cols).toBe(80)
      expect(openObs.rows).toBe(24)
      vi.mocked(ws.send).mockClear()
      core.applyAttachOpened({
        type: 'core_attach_opened',
        attach_id: 'att-obs-size',
        session_id: 'core:local:local:t-obs',
        mode: 'observe',
        cols: 70,
        rows: 22,
        resize_notifications: true,
        automatic_input: true,
        req_id: openObs.req_id,
      })
      await nextTick()
      expect(ws.send).not.toHaveBeenCalledWith(expect.objectContaining({ type: 'core_attach_resize' }))
      expect(wObs.get('.core-live-wrap').attributes('data-grid')).toBe('70×22')
      wObs.unmount()
    } finally {
      rectSpy.mockRestore()
      gcsSpy.mockRestore()
      if (origW) Object.defineProperty(HTMLElement.prototype, 'clientWidth', origW)
      else delete (HTMLElement.prototype as unknown as Record<string, unknown>).clientWidth
      if (origH) Object.defineProperty(HTMLElement.prototype, 'clientHeight', origH)
      else delete (HTMLElement.prototype as unknown as Record<string, unknown>).clientHeight
    }
  })

  it('binds --term-zoom immediately, re-measures cols on zoom change, and preserves painted output across reconnect', async () => {
    vi.useFakeTimers()
    const core = useCoreSessionsStore()
    const origW = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientWidth')
    const origH = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientHeight')
    Object.defineProperty(HTMLElement.prototype, 'clientWidth', { configurable: true, get: () => 400 })
    Object.defineProperty(HTMLElement.prototype, 'clientHeight', { configurable: true, get: () => 500 })

    const zeroRect = { x: 0, y: 0, width: 0, height: 0, top: 0, right: 0, bottom: 0, left: 0, toJSON: () => ({}) }
    let curCharW = 8
    let curLineH = 20
    const rectSpy = vi
      .spyOn(HTMLElement.prototype, 'getBoundingClientRect')
      .mockImplementation(function (this: HTMLElement) {
        if (this.className === 'ansi-stream') {
          return { ...zeroRect, width: curCharW * 40, height: curLineH } as DOMRect
        }
        return zeroRect as DOMRect
      })
    const origGcs = window.getComputedStyle.bind(window)
    const gcsSpy = vi.spyOn(window, 'getComputedStyle').mockImplementation(
      (el: Element) =>
        new Proxy(origGcs(el), {
          get(target, prop) {
            if (prop === 'paddingLeft' || prop === 'paddingRight') return '14px'
            if (prop === 'paddingTop' || prop === 'paddingBottom') return '10px'
            return Reflect.get(target, prop)
          },
        }),
    )

    try {
      const w = mount(CoreLiveTerminal, {
        props: { sessionId: 'core:local:local:t-zoom', mode: 'interactive', zoom: 1.25 },
      })
      // --term-zoom is applied directly on .core-live-viewport from frame 1.
      expect(w.get('.core-live-viewport').attributes('style')).toContain('--term-zoom: 1.250')
      const openReq = vi.mocked(ws.send).mock.calls[0][0] as { cols: number; rows: number; req_id: string }
      // floor((400 - 28) / 8) = 46, floor((500 - 20) / 20) = 24
      expect(openReq.cols).toBe(46)
      expect(openReq.rows).toBe(24)

      core.applyAttachOpened({
        type: 'core_attach_opened',
        attach_id: 'att-zoom',
        session_id: 'core:local:local:t-zoom',
        mode: 'interactive',
        cols: 46,
        rows: 24,
        resize_notifications: false,
        automatic_input: true,
        req_id: openReq.req_id,
      })
      core.applyAttachData({
        type: 'core_attach_data',
        attach_id: 'att-zoom',
        session_id: 'core:local:local:t-zoom',
        data_b64: bytesToBase64(new TextEncoder().encode('Stable screen text')),
      })
      vi.advanceTimersByTime(100)
      await nextTick()
      expect(w.text()).toContain('Stable screen text')

      // Zoom out -> smaller glyphs -> re-measures wider cols and sends core_attach_resize.
      curCharW = 6
      curLineH = 15
      vi.mocked(ws.send).mockClear()
      await w.setProps({ zoom: 0.75 })
      await nextTick()
      vi.advanceTimersByTime(160)
      await nextTick()
      // floor((400 - 28) / 6) = 62, floor((500 - 20) / 15) = 32
      expect(ws.send).toHaveBeenCalledWith({
        type: 'core_attach_resize',
        attach_id: 'att-zoom',
        cols: 62,
        rows: 32,
      })
      expect(w.get('.core-live-wrap').attributes('data-grid')).toBe('62×32')

      // Stream drop + reconnect preserves painted screen across opening and opened (no blank flash).
      core.applyAttachClosed({
        type: 'core_attach_closed',
        attach_id: 'att-zoom',
        session_id: 'core:local:local:t-zoom',
        reason: 'disconnected',
      })
      await nextTick()
      vi.mocked(ws.send).mockClear()
      await w.find('.live-reconnect-btn').trigger('click')
      await nextTick()
      expect(w.text()).toContain('Stable screen text')

      const reopenReq = vi.mocked(ws.send).mock.calls[0][0] as { req_id: string; resumed?: boolean }
      expect(reopenReq.resumed).toBe(true)
      core.applyAttachOpened({
        type: 'core_attach_opened',
        attach_id: 'att-zoom-2',
        session_id: 'core:local:local:t-zoom',
        mode: 'interactive',
        cols: 62,
        rows: 32,
        resize_notifications: false,
        automatic_input: true,
        req_id: reopenReq.req_id,
      })
      await nextTick()
      expect(w.text()).toContain('Stable screen text')
      w.unmount()
    } finally {
      vi.useRealTimers()
      rectSpy.mockRestore()
      gcsSpy.mockRestore()
      if (origW) Object.defineProperty(HTMLElement.prototype, 'clientWidth', origW)
      else delete (HTMLElement.prototype as unknown as Record<string, unknown>).clientWidth
      if (origH) Object.defineProperty(HTMLElement.prototype, 'clientHeight', origH)
      else delete (HTMLElement.prototype as unknown as Record<string, unknown>).clientHeight
    }
  })

  it('ignores virtual keyboard height-only resizes on touch devices and buffers DEC 2026 redraws + initial width-change settle', async () => {
    vi.useFakeTimers()
    const core = useCoreSessionsStore()
    const origW = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientWidth')
    const origH = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientHeight')
    const origMatchMedia = window.matchMedia
    const origRO = globalThis.ResizeObserver

    let mockW = 400
    let mockH = 600
    Object.defineProperty(HTMLElement.prototype, 'clientWidth', { configurable: true, get: () => mockW })
    Object.defineProperty(HTMLElement.prototype, 'clientHeight', { configurable: true, get: () => mockH })

    // Simulate mobile touch device (pointer: coarse, hover: none).
    window.matchMedia = vi.fn((query: string) => ({
      matches: query.includes('pointer: coarse') || query.includes('hover: none'),
      media: query,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(() => false),
    })) as unknown as typeof window.matchMedia

    const roCallbacks: Array<() => void> = []
    class FakeResizeObserver {
      cb: () => void
      constructor(cb: () => void) {
        this.cb = cb
        roCallbacks.push(cb)
      }
      observe() {}
      disconnect() {}
    }
    globalThis.ResizeObserver = FakeResizeObserver as unknown as typeof ResizeObserver

    const zeroRect = { x: 0, y: 0, width: 0, height: 0, top: 0, right: 0, bottom: 0, left: 0, toJSON: () => ({}) }
    const rectSpy = vi
      .spyOn(HTMLElement.prototype, 'getBoundingClientRect')
      .mockImplementation(function (this: HTMLElement) {
        if (this.className === 'ansi-stream') {
          return { ...zeroRect, width: 320, height: 20 } as DOMRect
        }
        return zeroRect as DOMRect
      })
    const origGcs = window.getComputedStyle.bind(window)
    const gcsSpy = vi.spyOn(window, 'getComputedStyle').mockImplementation(
      (el: Element) =>
        new Proxy(origGcs(el), {
          get(target, prop) {
            if (prop === 'paddingLeft' || prop === 'paddingRight') return '14px'
            if (prop === 'paddingTop' || prop === 'paddingBottom') return '10px'
            return Reflect.get(target, prop)
          },
        }),
    )

    try {
      // Opening a 160-col desktop session on a 400px phone (46x29):
      const w = mount(CoreLiveTerminal, {
        props: { sessionId: 'core:local:local:t-mob', mode: 'interactive', initialCols: 160, initialRows: 44 },
      })
      const openReq = vi.mocked(ws.send).mock.calls[0][0] as { cols: number; rows: number; req_id: string }
      expect(openReq.cols).toBe(46)
      expect(openReq.rows).toBe(29)

      // Sibling TermInput fit() tweaks height slightly before opened arrives -> must NOT fire a 2nd resize on touch.
      mockH = 580
      vi.mocked(ws.send).mockClear()
      core.applyAttachOpened({
        type: 'core_attach_opened',
        attach_id: 'att-mob',
        session_id: 'core:local:local:t-mob',
        mode: 'interactive',
        cols: 46,
        rows: 29,
        resize_notifications: false,
        automatic_input: true,
        req_id: openReq.req_id,
      })
      await nextTick()
      expect(ws.send).not.toHaveBeenCalledWith(expect.objectContaining({ type: 'core_attach_resize' }))
      // Keeps loading skeleton instead of flashing "(Waiting for terminal paint…)" before DATA.
      expect(w.find('.term-loading').exists()).toBe(true)

      // 1. Core immediately pushes VT-reflow snapshot (unpaired ?2026l); held briefly (90ms settle)
      //    so TUI's SIGWINCH ?2026h..l redraw replaces it cleanly in ONE paint.
      core.applyAttachData({
        type: 'core_attach_data',
        attach_id: 'att-mob',
        session_id: 'core:local:local:t-mob',
        data_b64: bytesToBase64(new TextEncoder().encode('\x18\x1b[?2026lReflowed 160->46 snapshot')),
      })
      vi.advanceTimersByTime(30)
      await nextTick()
      expect(w.find('.term-loading').exists()).toBe(true)

      // 2. TUI sends SIGWINCH redraw wrapped in DEC 2026 (?2026h ... clear ... partial ... ?2026l).
      core.applyAttachData({
        type: 'core_attach_data',
        attach_id: 'att-mob',
        session_id: 'core:local:local:t-mob',
        data_b64: bytesToBase64(new TextEncoder().encode('\x1b[?2026h\x1b[2J\x1b[1;1HHalf-drawn')),
      })
      vi.advanceTimersByTime(40)
      await nextTick()
      // Still holding mid-sync frame — never paints half-drawn state.
      expect(w.text()).not.toContain('Half-drawn')

      core.applyAttachData({
        type: 'core_attach_data',
        attach_id: 'att-mob',
        session_id: 'core:local:local:t-mob',
        data_b64: bytesToBase64(new TextEncoder().encode(' complete 46-col UI\x1b[?2026l')),
      })
      vi.advanceTimersByTime(20)
      await nextTick()
      expect(w.text()).toContain('Half-drawn complete 46-col UI')

      // 3. Opening and closing virtual keyboard shrinks & restores height only -> ZERO core_attach_resize!
      vi.mocked(ws.send).mockClear()
      mockH = 280
      roCallbacks.forEach((cb) => cb())
      vi.advanceTimersByTime(250)
      await nextTick()
      expect(ws.send).not.toHaveBeenCalledWith(expect.objectContaining({ type: 'core_attach_resize' }))

      mockH = 600
      roCallbacks.forEach((cb) => cb())
      vi.advanceTimersByTime(250)
      await nextTick()
      expect(ws.send).not.toHaveBeenCalledWith(expect.objectContaining({ type: 'core_attach_resize' }))

      // 4. Phone rotation changes width -> DOES send a single core_attach_resize.
      mockW = 720
      mockH = 340
      roCallbacks.forEach((cb) => cb())
      vi.advanceTimersByTime(200)
      await nextTick()
      expect(ws.send).toHaveBeenCalledWith({
        type: 'core_attach_resize',
        attach_id: 'att-mob',
        cols: 86,
        rows: 16,
      })

      w.unmount()
    } finally {
      vi.useRealTimers()
      rectSpy.mockRestore()
      gcsSpy.mockRestore()
      window.matchMedia = origMatchMedia
      globalThis.ResizeObserver = origRO
      if (origW) Object.defineProperty(HTMLElement.prototype, 'clientWidth', origW)
      else delete (HTMLElement.prototype as unknown as Record<string, unknown>).clientWidth
      if (origH) Object.defineProperty(HTMLElement.prototype, 'clientHeight', origH)
      else delete (HTMLElement.prototype as unknown as Record<string, unknown>).clientHeight
    }
  })
})
