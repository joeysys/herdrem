import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { coreAgentStateMeta, coreSessionBucket, useCoreSessionsStore } from './coreSessions'
import { ws } from '../api/ws'
import type { CoreSession } from '../api/types'

vi.mock('../api/ws', () => ({
  ws: {
    send: vi.fn(() => true),
    connect: vi.fn(),
    disconnect: vi.fn(),
    onMessage: vi.fn(() => () => {}),
    onStatus: vi.fn(() => () => {}),
    status: 'connected',
  },
}))

function sampleSession(overrides: Partial<CoreSession> = {}): CoreSession {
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
    capabilities: { read: true, send: true, keys: true, files: true, git: true },
    ...overrides,
  }
}

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  vi.mocked(ws.send).mockClear()
})

describe('useCoreSessionsStore', () => {
  it('isolates Core content cache from legacy TUI pane cache', () => {
    localStorage.setItem('herdrem_term_cache', JSON.stringify({ '%1': { text: 'tui-data', ts: 1 } }))
    const store = useCoreSessionsStore()
    store.setRelayScope('ws://relay-a')
    store.applyContent({
      type: 'core_session_content',
      session_id: 'core:local:local:t1',
      text: 'core-data',
      how: 'history',
      complete: true,
    })

    expect(JSON.parse(localStorage.getItem('herdrem_term_cache') || '{}')['%1'].text).toBe('tui-data')
    expect(store.getContent('core:local:local:t1')?.text).toBe('core-data')
  })

  it('isolates Core cached outputs, drafts, and late reads across relay switches', () => {
    const store = useCoreSessionsStore()
    const sid = 'core:local:local:t1'

    store.setRelayScope('ws://relay-a')
    store.setDraft(sid, 'draft-on-a')
    store.requestRead(sid)
    const oldReqId = (vi.mocked(ws.send).mock.calls[0][0] as { req_id: string }).req_id
    store.applyContent({
      type: 'core_session_content',
      session_id: sid,
      text: 'output-from-a',
      how: 'history',
      complete: true,
    })

    // Switch to relay-b which happens to have the same session_id.
    store.setRelayScope('ws://relay-b')
    expect(store.getContent(sid)).toBeNull()
    expect(store.getDraft(sid)).toBe('')

    // A late read response from relay-a's request must not pollute relay-b.
    store.applyContent({
      type: 'core_session_content',
      session_id: sid,
      text: 'stale-output-from-a',
      how: 'history',
      complete: true,
      req_id: oldReqId,
    })
    expect(store.getContent(sid)).toBeNull()

    // clearAllCache wipes persisted Core cache and drafts.
    store.setDraft(sid, 'draft-on-b')
    store.applyContent({
      type: 'core_session_content',
      session_id: sid,
      text: 'output-from-b',
      how: 'history',
      complete: true,
    })
    store.clearAllCache()
    expect(store.getContent(sid)).toBeNull()
    expect(store.getDraft(sid)).toBe('')
    expect(localStorage.getItem('herdrem_core_term_cache')).toBeNull()
  })

  it('submits draft once, ignores key acks for text lock, and marks uncertain on disconnect', () => {
    const store = useCoreSessionsStore()
    const sid = 'core:local:local:t1'
    store.setDraft(sid, 'echo hello')
    expect(ws.send).not.toHaveBeenCalled()

    expect(store.sendDraft(sid, 'echo hello')).toBe(true)
    expect(store.sendDraft(sid, 'echo hello')).toBe(false)
    expect(ws.send).toHaveBeenCalledTimes(1)

    const sent = vi.mocked(ws.send).mock.calls[0][0] as { type: string; submit?: boolean; request_id: string }
    expect(sent.type).toBe('core_session_send')
    expect(sent.submit).toBe(true)

    // Key ack or key error arriving before text ack must NOT unlock text sending.
    store.applyAck({
      type: 'core_session_ack',
      op: 'core_session_keys',
      session_id: sid,
      turn: 1,
      request_id: 'key-req-1',
    })
    expect(store.isSending(sid)).toBe(true)
    store.applyError({
      type: 'error',
      op: 'core_session_keys',
      message: 'key failed',
      request_id: 'key-req-2',
    })
    expect(store.isSending(sid)).toBe(true)

    // Same-relay disconnect (auto-reconnect) unlocks with uncertain status and preserves draft.
    store.noteDisconnect()
    expect(store.isSending(sid)).toBe(false)
    expect(store.sendNote(sid)).toContain('Send unconfirmed')
    expect(store.getDraft(sid)).toBe('echo hello')
    expect(ws.send).toHaveBeenCalledTimes(1)

    // A stale ack for the pre-disconnect request must not clear the preserved draft.
    store.applyAck({
      type: 'core_session_ack',
      op: 'core_session_send',
      session_id: sid,
      turn: 2,
      request_id: sent.request_id,
    })
    expect(store.getDraft(sid)).toBe('echo hello')
  })

  it('surfaces uncertain outcome error without clearing draft or auto-retrying', () => {
    const store = useCoreSessionsStore()
    const sid = 'core:local:local:t1'
    store.setDraft(sid, 'deploy now')
    store.sendDraft(sid, 'deploy now')
    const reqId = (vi.mocked(ws.send).mock.calls[0][0] as { request_id: string }).request_id

    store.applyError({
      type: 'error',
      op: 'core_session_send',
      message: 'timeout',
      key: 'uncertain',
      request_id: reqId,
    })
    expect(store.isSending(sid)).toBe(false)
    expect(store.sendNote(sid)).toContain('Send unconfirmed')
    expect(store.getDraft(sid)).toBe('deploy now')
    expect(ws.send).toHaveBeenCalledTimes(1)
  })

  it('distinguishes exited, blocked, done, recovered_shell, and no_agent states and separates exited from done bucket', () => {
    const exited = sampleSession({ terminal_state: 'finished', exit_code: 0 })
    expect(coreAgentStateMeta(exited)).toEqual({ label: 'exited (0)', tone: 'exited' })
    expect(coreSessionBucket(exited)).toBe('exited')
    expect(coreAgentStateMeta(sampleSession({ agent_state: 'blocked', raw_status: { state: 'blocked', kind: 'permission' } })).label).toBe('blocked · permission')
    expect(coreAgentStateMeta(sampleSession({ agent_state: 'done' })).label).toBe('done')
    expect(coreAgentStateMeta(sampleSession({ agent_state: 'working' })).label).toBe('working')
    expect(coreAgentStateMeta(sampleSession({ agent_state: 'recovered_shell' })).label).toBe('shell')
    expect(coreAgentStateMeta(sampleSession({ agent_state: 'no_agent' })).label).toBe('shell')
  })

  it('removes an exited session via core_session_remove and clears cached output/drafts on ack', async () => {
    const store = useCoreSessionsStore()
    const sid = 'core:local:local:t-exited'
    store.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [sampleSession({ session_id: sid, native_address: 't-exited', terminal_state: 'finished', exit_code: 0, capabilities: { read: true, send: false, keys: false, files: false, git: false, remove: true } })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    store.applyContent({
      type: 'core_session_content',
      session_id: sid,
      text: 'old output',
      how: 'history',
      complete: true,
    })
    store.setDraft(sid, 'stale draft')

    vi.mocked(ws.send).mockClear()
    const pending = store.removeSession(sid)
    const sent = vi.mocked(ws.send).mock.calls[0][0] as { type: string; session_id: string; req_id: string }
    expect(sent).toMatchObject({ type: 'core_session_remove', session_id: sid })

    store.applySnapshot({
      type: 'core_sessions',
      rev: 2,
      req_id: sent.req_id,
      sessions: [],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    expect(await pending).toEqual({ ok: true, spaceId: undefined })
    expect(store.getContent(sid)).toBeNull()
    expect(store.getDraft(sid)).toBe('')
  })

  it('drops stale core_session_detail and core_session_started superseded by a newer snapshot', () => {
    const store = useCoreSessionsStore()
    const sid1 = 'core:local:local:t1'
    const sid9 = 'core:local:local:t9'

    // Newer snapshot rev=5 removes t1 and shows t9 as working.
    store.applySnapshot({
      type: 'core_sessions',
      rev: 5,
      sessions: [sampleSession({ session_id: sid9, native_address: 't9', agent_state: 'working' })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })

    // Stale detail (rev=4) for removed t1 must NOT resurrect t1.
    store.applyDetail({
      type: 'core_session_detail',
      rev: 4,
      session: sampleSession({ session_id: sid1, native_address: 't1', agent_state: 'idle' }),
    })
    expect(store.sessions.find((s) => s.session_id === sid1)).toBeUndefined()

    // Stale detail at equal rev=5 for absent t1 also must NOT resurrect t1.
    store.applyDetail({
      type: 'core_session_detail',
      rev: 5,
      session: sampleSession({ session_id: sid1, native_address: 't1', agent_state: 'idle' }),
    })
    expect(store.sessions.find((s) => s.session_id === sid1)).toBeUndefined()

    // Stale detail (rev=4 OR equal rev=5) for t9 must NOT overwrite newer working state.
    store.applyDetail({
      type: 'core_session_detail',
      rev: 4,
      session: sampleSession({ session_id: sid9, native_address: 't9', agent_state: 'no_agent' }),
    })
    expect(store.sessions.find((s) => s.session_id === sid9)?.agent_state).toBe('working')
    store.applyDetail({
      type: 'core_session_detail',
      rev: 5,
      session: sampleSession({ session_id: sid9, native_address: 't9', agent_state: 'no_agent' }),
    })
    expect(store.sessions.find((s) => s.session_id === sid9)?.agent_state).toBe('working')

    // Stale started (rev=4 OR equal rev=5) must NOT overwrite t9 AND must NOT resurrect absent t1.
    store.applyStarted({
      type: 'core_session_started',
      rev: 4,
      session: sampleSession({ session_id: sid9, native_address: 't9', agent_state: 'no_agent' }),
      note: 'started',
    })
    expect(store.sessions.find((s) => s.session_id === sid9)?.agent_state).toBe('working')
    store.applyStarted({
      type: 'core_session_started',
      rev: 5,
      session: sampleSession({ session_id: sid9, native_address: 't9', agent_state: 'no_agent' }),
    })
    expect(store.sessions.find((s) => s.session_id === sid9)?.agent_state).toBe('working')
    store.applyStarted({
      type: 'core_session_started',
      rev: 5,
      session: sampleSession({ session_id: sid1, native_address: 't1', agent_state: 'idle' }),
    })
    expect(store.sessions.find((s) => s.session_id === sid1)).toBeUndefined()

    // Relay restart / auto-reconnect resets rev baseline so a fresh rev=1 snapshot is accepted.
    store.noteDisconnect()
    store.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [sampleSession({ session_id: sid1, native_address: 't1', agent_state: 'done' })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    expect(store.sessions).toHaveLength(1)
    expect(store.sessions[0].session_id).toBe(sid1)
    expect(store.sessions[0].agent_state).toBe('done')

    // New hello without prior disconnect (e.g. relay restart) also resets rev baseline.
    store.applySnapshot({
      type: 'core_sessions',
      rev: 10,
      sessions: [sampleSession({ session_id: sid1, native_address: 't1', agent_state: 'done' })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    store.noteHello()
    store.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [sampleSession({ session_id: sid9, native_address: 't9', agent_state: 'blocked' })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    expect(store.sessions).toHaveLength(1)
    expect(store.sessions[0].session_id).toBe(sid9)
    expect(store.sessions[0].agent_state).toBe('blocked')
  })

  it('tracks verified approvals, clears on stale error or turn advance, and handles attach disconnect', () => {
    const store = useCoreSessionsStore()
    const sid = 'core:local:local:t1'
    store.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [sampleSession({ session_id: sid, agent_state: 'blocked', turn: 2 })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    store.applyContent({
      type: 'core_session_content',
      session_id: sid,
      text: '1. Yes\n2. No\n',
      how: 'screen',
      complete: false,
      why: 'blocked',
      approval: {
        prompt_id: 'fp-1',
        turn: 2,
        kind: 'numbered',
        options: [
          { index: 0, label: 'Yes', full: 'Yes', tone: 'yes', action: 'keys' },
          { index: 1, label: 'No', full: 'No', tone: 'no', action: 'keys' },
        ],
      },
    })
    expect(store.getApproval(sid)?.prompt_id).toBe('fp-1')

    vi.mocked(ws.send).mockClear()
    expect(store.approveSession(sid, 'fp-1', 0)).toBe(true)
    const req = vi.mocked(ws.send).mock.calls[0][0] as { request_id: string }

    // Stale error clears cached approval and triggers fresh read.
    vi.mocked(ws.send).mockClear()
    store.applyError({
      type: 'error',
      op: 'core_session_approve',
      key: 'stale',
      message: 'Prompt changed',
      request_id: req.request_id,
    })
    expect(store.getApproval(sid)).toBeNull()
    expect(store.isApproving(sid)).toBe(false)
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({ type: 'core_session_read', session_id: sid }))

    // Turn advancing in snapshot also drops stale cached approval.
    store.applyContent({
      type: 'core_session_content',
      session_id: sid,
      text: '1. Yes\n2. No\n',
      how: 'screen',
      complete: false,
      approval: {
        prompt_id: 'fp-2',
        turn: 2,
        kind: 'numbered',
        options: [{ index: 0, label: 'Yes', full: 'Yes', tone: 'yes', action: 'keys' }],
      },
    })
    expect(store.getApproval(sid)?.prompt_id).toBe('fp-2')
    store.applySnapshot({
      type: 'core_sessions',
      rev: 2,
      sessions: [sampleSession({ session_id: sid, agent_state: 'blocked', turn: 3 })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    expect(store.getApproval(sid)).toBeNull()

    // Open attach -> disconnect transitions attach state to closed(disconnected).
    store.openAttach(sid, 'interactive', 80, 24)
    const openReq = vi.mocked(ws.send).mock.calls.find((c) => (c[0] as { type: string }).type === 'core_attach_open')![0] as { req_id: string }
    store.applyAttachOpened({
      type: 'core_attach_opened',
      attach_id: 'att-9',
      session_id: sid,
      mode: 'interactive',
      cols: 80,
      rows: 24,
      resize_notifications: false,
      automatic_input: true,
      req_id: openReq.req_id,
    })
    expect(store.getAttach(sid)?.status).toBe('open')
    store.noteDisconnect()
    expect(store.getAttach(sid)?.status).toBe('closed')
    expect(store.getAttach(sid)?.closeReason).toBe('disconnected')
  })

  it('closes late attach replies after cancel/supersede and ignores stale open errors and old close events', () => {
    const store = useCoreSessionsStore()
    const sid = 'core:local:local:t-race'

    // 1. openAttach -> closeAttach before reply -> late core_attach_opened must send core_attach_close.
    store.openAttach(sid, 'interactive', 80, 24)
    const open1 = vi.mocked(ws.send).mock.calls[0][0] as { req_id: string }
    store.closeAttach(sid)
    expect(store.getAttach(sid)).toBeNull()

    vi.mocked(ws.send).mockClear()
    store.applyAttachOpened({
      type: 'core_attach_opened',
      attach_id: 'att-late-1',
      session_id: sid,
      mode: 'interactive',
      cols: 80,
      rows: 24,
      resize_notifications: false,
      automatic_input: true,
      req_id: open1.req_id,
    })
    expect(store.getAttach(sid)).toBeNull()
    expect(ws.send).toHaveBeenCalledWith({
      type: 'core_attach_close',
      attach_id: 'att-late-1',
    })

    // 2. openAttach #A -> superseded by openAttach #B before #A replies:
    //    late opened for #A closes #A and leaves #B opening; late error for #A is ignored; #B opens cleanly.
    vi.mocked(ws.send).mockClear()
    store.openAttach(sid, 'observe', 80, 24)
    const reqA = (vi.mocked(ws.send).mock.calls[0][0] as { req_id: string }).req_id
    store.openAttach(sid, 'interactive', 100, 30)
    const reqB = (vi.mocked(ws.send).mock.calls[1][0] as { req_id: string }).req_id

    vi.mocked(ws.send).mockClear()
    store.applyAttachOpened({
      type: 'core_attach_opened',
      attach_id: 'att-stale-a',
      session_id: sid,
      mode: 'observe',
      cols: 80,
      rows: 24,
      resize_notifications: true,
      automatic_input: true,
      req_id: reqA,
    })
    expect(ws.send).toHaveBeenCalledWith({
      type: 'core_attach_close',
      attach_id: 'att-stale-a',
    })
    expect(store.getAttach(sid)?.status).toBe('opening')
    expect(store.getAttach(sid)?.mode).toBe('interactive')

    // Late close for an unrelated previous attach_id while #B is still opening must NOT clobber #B.
    store.applyAttachClosed({
      type: 'core_attach_closed',
      attach_id: 'att-stale-a',
      session_id: sid,
      reason: 'detached',
    })
    expect(store.getAttach(sid)?.status).toBe('opening')

    // Also verify late error from another superseded request does not overwrite #B.
    store.openAttach(sid, 'interactive', 100, 30)
    const reqC = (vi.mocked(ws.send).mock.calls[vi.mocked(ws.send).mock.calls.length - 1][0] as { req_id: string }).req_id
    store.applyError({
      type: 'error',
      op: 'core_attach_open',
      message: 'stale failure for B',
      req_id: reqB,
    })
    expect(store.getAttach(sid)?.status).toBe('opening')

    store.applyAttachOpened({
      type: 'core_attach_opened',
      attach_id: 'att-live-c',
      session_id: sid,
      mode: 'interactive',
      cols: 100,
      rows: 30,
      resize_notifications: false,
      automatic_input: true,
      req_id: reqC,
    })
    expect(store.getAttach(sid)?.status).toBe('open')
    expect(store.getAttach(sid)?.attachId).toBe('att-live-c')
  })

  it('refuses multi-line attach pre-fill locally and retains clipboard paste on unsupported replies without overwriting or duplicating draft', () => {
    const store = useCoreSessionsStore()
    const sid = 'core:local:local:t-prefill'

    store.openAttach(sid, 'interactive', 80, 24)
    const openReq = vi.mocked(ws.send).mock.calls[0][0] as { req_id: string }
    store.applyAttachOpened({
      type: 'core_attach_opened',
      attach_id: 'att-pf',
      session_id: sid,
      mode: 'interactive',
      cols: 80,
      rows: 24,
      resize_notifications: false,
      automatic_input: true,
      req_id: openReq.req_id,
    })

    // 1. Multi-line pre-fill refuses locally with zero WS sends and preserves existing draft.
    store.setDraft(sid, 'existing work')
    vi.mocked(ws.send).mockClear()
    expect(store.sendAttachPrefill(sid, 'line 1\nline 2', { paste: true, submit: false })).toBe(false)
    expect(ws.send).not.toHaveBeenCalled()
    expect(store.getDraft(sid)).toBe('existing work\nline 1\nline 2')
    expect(store.sendNote(sid)).toBe('Multi-line pre-fill stays in your local draft. Use Send to submit it.')

    // Calling again with already-present multiline text does not duplicate it.
    expect(store.sendAttachPrefill(sid, 'line 1\nline 2', { paste: true, submit: false })).toBe(false)
    expect(store.getDraft(sid)).toBe('existing work\nline 1\nline 2')

    // 2. Successful single-line pre-fill sends request and clears matching draft on ack.
    store.setDraft(sid, 'one line')
    vi.mocked(ws.send).mockClear()
    expect(store.sendAttachPrefill(sid, 'one line', { paste: false, submit: false })).toBe(true)
    const okReq = vi.mocked(ws.send).mock.calls[0][0] as { request_id: string }
    store.applyAck({
      type: 'core_session_ack',
      op: 'core_attach_input',
      session_id: sid,
      turn: 1,
      request_id: okReq.request_id,
    })
    expect(store.getDraft(sid)).toBe('')

    // 3. Explicit unsupported error for an unsubmitted single-line clipboard paste retains
    //    the pasted line without overwriting existing draft or duplicating it.
    store.setDraft(sid, 'unsent draft')
    vi.mocked(ws.send).mockClear()
    expect(store.sendAttachPrefill(sid, 'clipped command', { paste: true, submit: false })).toBe(true)
    const rejReq = vi.mocked(ws.send).mock.calls[0][0] as { request_id: string }
    store.applyError({
      type: 'error',
      op: 'core_attach_input',
      key: 'unsupported',
      message: 'Pre-fill rejected by relay.',
      request_id: rejReq.request_id,
    })
    expect(store.getDraft(sid)).toBe('unsent draft\nclipped command')
    expect(store.sendNote(sid)).toBe('Pre-fill rejected by relay.')

    // If the same single-line paste is rejected again while already present in draft, do not duplicate.
    vi.mocked(ws.send).mockClear()
    expect(store.sendAttachPrefill(sid, 'clipped command', { paste: true, submit: false })).toBe(true)
    const rejReq2 = vi.mocked(ws.send).mock.calls[0][0] as { request_id: string }
    store.applyError({
      type: 'error',
      op: 'core_attach_input',
      key: 'unsupported',
      message: 'Pre-fill rejected by relay.',
      request_id: rejReq2.request_id,
    })
    expect(store.getDraft(sid)).toBe('unsent draft\nclipped command')
    expect(ws.send).toHaveBeenCalledTimes(1)
  })

  it('cancels the post-ack delayed read when the session closes or switches within 350ms', () => {
    vi.useFakeTimers()
    try {
      const store = useCoreSessionsStore()
      const sid = 'core:local:local:t1'
      const sid2 = 'core:local:local:t2'
      store.applySnapshot({
        type: 'core_sessions',
        rev: 1,
        sessions: [sampleSession({ session_id: sid }), sampleSession({ session_id: sid2, native_address: 't2' })],
        sources: [{ instance_id: 'local', health: 'ready' }],
      })
      store.openSession(sid)
      vi.mocked(ws.send).mockClear()

      store.sendKeys(sid, ['enter'])
      const keyReq = vi.mocked(ws.send).mock.calls[0][0] as { request_id: string }
      store.applyAck({
        type: 'core_session_ack',
        op: 'core_session_keys',
        session_id: sid,
        turn: 1,
        request_id: keyReq.request_id,
      })

      // Closing before the 350ms delay elapses cancels the read entirely.
      store.closeSession()
      vi.advanceTimersByTime(500)
      expect(
        vi.mocked(ws.send).mock.calls.filter((c) => (c[0] as { type: string }).type === 'core_session_read'),
      ).toHaveLength(0)

      // Switching to another session cancels the old session's delayed read;
      // only the new session's own open read is issued.
      store.openSession(sid)
      vi.mocked(ws.send).mockClear()
      store.sendKeys(sid, ['enter'])
      const keyReq2 = vi.mocked(ws.send).mock.calls[0][0] as { request_id: string }
      store.applyAck({
        type: 'core_session_ack',
        op: 'core_session_keys',
        session_id: sid,
        turn: 1,
        request_id: keyReq2.request_id,
      })
      store.openSession(sid2)
      vi.mocked(ws.send).mockClear()
      vi.advanceTimersByTime(500)
      const reads = vi.mocked(ws.send).mock.calls.filter(
        (c) => (c[0] as { type: string }).type === 'core_session_read',
      )
      expect(reads).toHaveLength(0)

      // And a completed delayed read targets the right session.
      store.sendKeys(sid2, ['enter'])
      const keyReq3 = vi.mocked(ws.send).mock.calls[0][0] as { request_id: string }
      store.applyAck({
        type: 'core_session_ack',
        op: 'core_session_keys',
        session_id: sid2,
        turn: 1,
        request_id: keyReq3.request_id,
      })
      vi.advanceTimersByTime(349)
      expect(ws.send).not.toHaveBeenCalledWith(expect.objectContaining({ type: 'core_session_read' }))
      vi.advanceTimersByTime(2)
      expect(ws.send).toHaveBeenCalledWith(
        expect.objectContaining({ type: 'core_session_read', session_id: sid2 }),
      )
    } finally {
      vi.useRealTimers()
    }
  })

  it('leaves loading and notes untouched for unmatched read and keys errors', () => {
    const store = useCoreSessionsStore()
    const sid = 'core:local:local:t1'
    store.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [sampleSession({ session_id: sid })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    store.openSession(sid)
    expect(store.loading).toBe(true)

    // A read error for an unknown request must not clear the active read spinner.
    store.applyError({
      type: 'error',
      op: 'core_session_read',
      message: 'stale read failure',
      req_id: 'req-from-before-reconnect',
    })
    expect(store.loading).toBe(true)

    // A keys error for an unknown request must not scribble on the session note.
    store.applyError({
      type: 'error',
      op: 'core_session_keys',
      message: 'stale key failure',
      request_id: 'stale-key-req',
    })
    expect(store.sendNote(sid)).toBe('')

    // A keys error for a pending request on a session that is no longer active
    // must not surface on the non-active session either.
    const other = 'core:local:local:t2'
    store.applySnapshot({
      type: 'core_sessions',
      rev: 2,
      sessions: [sampleSession({ session_id: sid }), sampleSession({ session_id: other, native_address: 't2' })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    store.sendKeys(other, ['enter'])
    const keyReq = vi.mocked(ws.send).mock.calls[vi.mocked(ws.send).mock.calls.length - 1][0] as {
      request_id: string
    }
    store.applyError({
      type: 'error',
      op: 'core_session_keys',
      message: 'keys failed on other session',
      request_id: keyReq.request_id,
    })
    expect(store.sendNote(other)).toBe('')
    expect(store.sendNote(sid)).toBe('')
  })

  it('maps an id-less send error to the single pending request and clears send state', () => {
    const store = useCoreSessionsStore()
    const sid = 'core:local:local:t1'
    store.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [sampleSession({ session_id: sid })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    store.openSession(sid)
    store.sendDraft(sid, 'echo hi')

    store.applyError({ type: 'error', op: 'core_session_send', message: 'relay rejected' })
    expect(store.isSending(sid)).toBe(false)
    expect(store.sendNote(sid)).toBe('relay rejected')

    // With no active session the id-less error cannot be attributed — pending
    // send state for the other session stays put.
    const other = 'core:local:local:t2'
    store.applySnapshot({
      type: 'core_sessions',
      rev: 2,
      sessions: [sampleSession({ session_id: sid }), sampleSession({ session_id: other, native_address: 't2' })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    store.sendDraft(other, 'echo other')
    store.applyError({ type: 'error', op: 'core_session_send', message: 'unattributable' })
    expect(store.isSending(other)).toBe(true)
    expect(store.sendNote(other)).toBe('Sending...')
  })

  it('clears loading on disconnect even with no in-flight sends', () => {
    const store = useCoreSessionsStore()
    const sid = 'core:local:local:t1'
    store.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [sampleSession({ session_id: sid })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    store.openSession(sid)
    expect(store.loading).toBe(true)
    store.noteDisconnect()
    expect(store.loading).toBe(false)
  })

  it('refuses reads for sessions absent from an accepted snapshot', () => {
    const store = useCoreSessionsStore()
    store.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [sampleSession({ session_id: 'core:local:local:t2', native_address: 't2' })],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    expect(store.requestRead('core:local:local:t1')).toBe(false)
    expect(ws.send).not.toHaveBeenCalledWith(expect.objectContaining({ type: 'core_session_read' }))
  })

  it('settles Core Space CRUD & move promises on matching snapshot req_id, errors, or disconnect', async () => {
    const store = useCoreSessionsStore()
    store.applySnapshot({
      type: 'core_sessions',
      rev: 5,
      sessions: [sampleSession({ session_id: 'core:local:local:t1' })],
      sources: [{ instance_id: 'local', health: 'ready', can_manage_spaces: true, can_label: true }],
    })

    // 1. Snapshot with matching req_id resolves ok:true even when a concurrent broadcast already advanced rev.
    vi.mocked(ws.send).mockClear()
    const createP = store.createSpace({ instance_id: 'local', machine_id: 'local', label: 'Alpha', cwd: '/srv/alpha' })
    const sent = vi.mocked(ws.send).mock.calls[0][0] as { type: string; req_id: string }
    expect(sent.type).toBe('core_space_create')
    // Concurrent broadcast with rev 7 arrives first without req_id.
    store.applySnapshot({ type: 'core_sessions', rev: 7, sessions: store.sessions, sources: store.sources })
    // Direct reply carrying rev 6 (older rev) + req_id still resolves the waiter.
    store.applySnapshot({ type: 'core_sessions', rev: 6, req_id: sent.req_id, sessions: store.sessions, sources: store.sources })
    expect(await createP).toEqual({ ok: true })

    // 2. Error with matching req_id resolves ok:false with server message.
    vi.mocked(ws.send).mockClear()
    const delP = store.deleteSpace({ instance_id: 'local', machine_id: 'local', space_id: 'sp-1' })
    const delSent = vi.mocked(ws.send).mock.calls[0][0] as { type: string; req_id: string }
    expect(delSent.type).toBe('core_space_delete')
    store.applyError({ type: 'error', op: 'core_space_delete', req_id: delSent.req_id, message: 'space is not empty' })
    expect(await delP).toEqual({ ok: false, error: 'space is not empty' })

    // 3. Disconnect fails any pending space op cleanly instead of hanging.
    vi.mocked(ws.send).mockClear()
    const moveP = store.moveSessionToSpace('core:local:local:t1', 'sp-2')
    const moveSent = vi.mocked(ws.send).mock.calls[0][0] as { type: string; req_id: string; space_id: string }
    expect(moveSent.type).toBe('core_session_move_space')
    expect(moveSent.space_id).toBe('sp-2')
    store.noteDisconnect()
    expect(await moveP).toEqual({ ok: false, error: 'Connection dropped.' })
  })

  it('computes Core uncommittedSummary per space across exact, partial, and unavailable states', () => {
    const store = useCoreSessionsStore()
    // Before any snapshot -> unavailable
    expect(store.uncommittedSummary.mode).toBe('unavailable')
    expect(store.uncommittedSummary.display).toBe('—')
    expect(store.uncommittedSummary.canEnable).toBe(false)

    // Ready source with 0 sessions -> exact 0
    store.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    expect(store.uncommittedSummary.mode).toBe('exact')
    expect(store.uncommittedSummary.display).toBe('0')
    expect(store.uncommittedSummary.canEnable).toBe(true)

    // Multiple dirty terminals in the same Space count once; clean and non_git spaces count 0.
    store.applySnapshot({
      type: 'core_sessions',
      rev: 2,
      sessions: [
        sampleSession({ session_id: 'core:local:local:t1', native_address: 't1', space_id: 'sp-a', git_state: 'dirty' }),
        sampleSession({ session_id: 'core:local:local:t2', native_address: 't2', space_id: 'sp-a', git_state: 'dirty' }),
        sampleSession({ session_id: 'core:local:local:t3', native_address: 't3', space_id: 'sp-b', git_state: 'clean' }),
        sampleSession({ session_id: 'core:local:local:t4', native_address: 't4', space_id: 'sp-c', git_state: 'non_git' }),
      ],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    expect(store.uncommittedSummary.mode).toBe('exact')
    expect(store.uncommittedSummary.count).toBe(1)
    expect(store.uncommittedSummary.display).toBe('1')
    expect(store.uncommittedSummary.canEnable).toBe(true)

    // One dirty space + one unknown/unprobed space -> partial ("1+")
    store.applySnapshot({
      type: 'core_sessions',
      rev: 3,
      sessions: [
        sampleSession({ session_id: 'core:local:local:t1', native_address: 't1', space_id: 'sp-a', git_state: 'dirty' }),
        sampleSession({ session_id: 'core:local:local:t2', native_address: 't2', space_id: 'sp-b', git_state: undefined }),
      ],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    expect(store.uncommittedSummary.mode).toBe('partial')
    expect(store.uncommittedSummary.display).toBe('1+')
    expect(store.uncommittedSummary.canEnable).toBe(true)

    // Offline source never contributes dirtyKeys and degrades to unavailable
    store.applySnapshot({
      type: 'core_sessions',
      rev: 4,
      sessions: [
        sampleSession({ session_id: 'core:local:local:t1', native_address: 't1', space_id: 'sp-a', git_state: 'dirty' }),
      ],
      sources: [{ instance_id: 'local', health: 'offline' }],
    })
    expect(store.uncommittedSummary.mode).toBe('unavailable')
    expect(store.uncommittedSummary.display).toBe('—')
    expect(store.uncommittedSummary.dirtyKeys.size).toBe(0)
  })

  it('sends core_session_mark_read only for live done sessions', () => {
    const store = useCoreSessionsStore()
    store.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [
        sampleSession({ session_id: 'core:local:local:t-done', native_address: 't-done', agent_state: 'done' }),
        sampleSession({ session_id: 'core:local:local:t-work', native_address: 't-work', agent_state: 'working' }),
        sampleSession({ session_id: 'core:local:local:t-fin', native_address: 't-fin', terminal_state: 'finished', agent_state: 'done' }),
      ],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    vi.mocked(ws.send).mockClear()

    expect(store.markSessionRead('core:local:local:t-work')).toBe(false)
    expect(store.markSessionRead('core:local:local:t-fin')).toBe(false)
    expect(ws.send).not.toHaveBeenCalled()

    expect(store.markSessionRead('core:local:local:t-done')).toBe(true)
    expect(ws.send).toHaveBeenCalledWith({
      type: 'core_session_mark_read',
      session_id: 'core:local:local:t-done',
    })
  })
})
