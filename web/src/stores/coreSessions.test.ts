import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { coreAgentStateMeta, useCoreSessionsStore } from './coreSessions'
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

  it('distinguishes finished, blocked, done, recovered_shell, and no_agent states', () => {
    expect(coreAgentStateMeta(sampleSession({ terminal_state: 'finished', exit_code: 0 })).label).toContain('Finished (0)')
    expect(coreAgentStateMeta(sampleSession({ agent_state: 'blocked', raw_status: { state: 'blocked', kind: 'permission' } })).label).toContain('Action required')
    expect(coreAgentStateMeta(sampleSession({ agent_state: 'done' })).label).toBe('Turn complete')
    expect(coreAgentStateMeta(sampleSession({ agent_state: 'recovered_shell' })).label).toBe('Restored to shell')
    expect(coreAgentStateMeta(sampleSession({ agent_state: 'no_agent' })).label).toBe('Terminal')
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
})
