import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { computed, ref } from 'vue'
import { relTime, useAgentsStore, useConnectionStore } from './connection'
import { useTodoStore } from './todo'
import { useRelaysStore } from './relays'
import { useCoreSessionsStore } from './coreSessions'
import { safeStorage } from '../utils/storage'
import { sessionTokenFor } from '../utils/relay'
import { ws } from '../api/ws'

vi.mock('../api/ws', () => ({
  ws: {
    send: vi.fn(() => true),
    connect: vi.fn(),
    disconnect: vi.fn(),
    onMessage: vi.fn(() => () => {}),
    onStatus: vi.fn(() => () => {}),
    status: 'disconnected',
  },
}))

beforeEach(() => {
  setActivePinia(createPinia())
  safeStorage.clear()
  sessionStorage.clear()
})

describe('useAgentsStore', () => {
  it('updates panes when valid_paths changes without changing its count', () => {
    const store = useAgentsStore()
    const base = { pane_id: '%1', cwd: '/workspace', valid_paths: ['docs/old.md'] }

    store.setAgents([base])
    store.setAgents([{ ...base, valid_paths: ['docs/new.md'] }])

    expect(store.agents[0].valid_paths).toEqual(['docs/new.md'])
  })

  it('applies a follow-up snapshot that only enriches prompt and options', () => {
    // Regression: the first broadcast of a blocked pane can precede attachMenu
    // enrichment; the dedup key must not swallow the later identical-status
    // snapshot that carries prompt/options/option_labels.
    const store = useAgentsStore()
    const base = { pane_id: '%1', kind: 'agent', agent: 'claude', status: 'blocked', host: 'local', workspace_id: 'w1' }
    store.setAgents([{ ...base }])
    const first = store.agents[0]

    store.setAgents([{ ...base, prompt: 'allow edit?', options: ['y', 'n'], option_labels: ['Yes', 'No'] }])

    expect(store.agents[0]).not.toBe(first)
    expect(store.agents[0].prompt).toBe('allow edit?')
    expect(store.agents[0].options).toEqual(['y', 'n'])
  })

  it('pins blocked agents first while keeping last_active order inside groups', () => {
    const agents = useAgentsStore()
    agents.setAgents([
      { pane_id: 'w1', kind: 'agent', agent: 'claude', status: 'working', last_active: 100 },
      { pane_id: 'b1', kind: 'agent', agent: 'claude', status: 'blocked', last_active: 10 },
      { pane_id: 'w2', kind: 'agent', agent: 'claude', status: 'working', last_active: 50 },
      { pane_id: 'b2', kind: 'agent', agent: 'claude', status: 'blocked', last_active: 90 },
    ])

    expect(agents.filtered.map((p) => p.pane_id)).toEqual(['b2', 'b1', 'w1', 'w2'])
  })

  it('treats waiting/confirm statuses as approval-blocked like the relay', () => {
    // The relay's isBlocked covers block/wait/confirm and attaches prompt +
    // options for all of them; the frontend must classify them identically.
    const agents = useAgentsStore()
    agents.setAgents([
      { pane_id: 'w1', kind: 'agent', agent: 'claude', status: 'waiting', last_active: 1 },
      { pane_id: 'x1', kind: 'agent', agent: 'claude', status: 'working', last_active: 99 },
      { pane_id: 'c1', kind: 'agent', agent: 'claude', status: 'confirm', last_active: 2 },
    ])

    expect(agents.filtered.map((p) => p.pane_id)).toEqual(['c1', 'w1', 'x1'])
  })

  it('does not pin shells whose status reads blocked', () => {
    const agents = useAgentsStore()
    agents.setAgents([
      { pane_id: 's1', kind: 'shell', status: 'blocked', last_active: 10 },
      { pane_id: 'd1', kind: 'agent', agent: 'claude', status: 'done', last_active: 20 },
      { pane_id: 'b1', kind: 'agent', agent: 'claude', status: 'blocked', last_active: 1 },
    ])

    // s1 is a shell: it sorts by recency like any other non-blocked pane and
    // loses to the newer done agent; only the blocked agent is pinned.
    expect(agents.filtered.map((p) => p.pane_id)).toEqual(['b1', 'd1', 's1'])
  })

  it('updates relative time when the display clock advances', () => {
    const now = ref(1_060)
    const label = computed(() => relTime(1_000, now.value))

    expect(label.value).toBe('1m')
    now.value = 4_600
    expect(label.value).toBe('1h')
  })

  it('collapses "name•model" display names to the bare agent type', () => {
    const agents = useAgentsStore()
    agents.setAgents([
      { pane_id: '%1', agent: 'cmd', display_agent: 'cmd•sonnet', kind: 'agent' },
      { pane_id: '%2', agent: 'cmd', display_agent: 'cmd•gpt-5', kind: 'agent' },
      { pane_id: '%3', agent: 'claude', display_agent: 'claude•sonnet', kind: 'agent' },
      { pane_id: '%4', agent: 'custom', display_agent: 'custom•label', kind: 'agent' },
    ])

    expect(agents.agentTypes).toContain('cmd')
    expect(agents.agentTypes).toContain('claude•sonnet')
    expect(agents.agentTypes).toContain('custom•label')
    expect(agents.agentTypes).not.toContain('claude')
    expect(agents.agentTypes).not.toContain('custom')

    agents.typeFilter = 'cmd'
    expect(agents.filtered.map((p) => p.pane_id)).toEqual(['%1', '%2'])

    agents.typeFilter = 'claude•sonnet'
    expect(agents.filtered.map((p) => p.pane_id)).toEqual(['%3'])

    agents.typeFilter = 'custom•label'
    expect(agents.filtered.map((p) => p.pane_id)).toEqual(['%4'])
  })

  it('binds todos to a workspace independently of the uncommitted home filter', () => {
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    const todo = useTodoStore()
    conn.setHello('v1', ['workspace-git-summary'])
    agents.applyAgentsSnapshot(
      [
        { pane_id: '%1', host: 'local', workspace_id: 'ws1' },
        { pane_id: '%2', host: 'local', workspace_id: 'ws1' },
      ],
      {
        rev: 1,
        hosts: [{ host: 'local', coverage: 'ready' }],
        workspaces: [{ host: 'local', workspace_id: 'ws1', state: 'clean' }],
      },
    )
    todo.setAll([{
      id: '1', body: 'shared', binding: { host: 'local', workspace_id: 'ws1' },
      created_at: '2026-08-10T00:00:00Z', updated_at: '2026-08-10T00:00:00Z',
    }])

    expect(agents.counts.todo).toBe(1)
    expect(agents.uncommittedSummary.display).toBe('0')
    expect(agents.uncommittedSummary.count).toBe(0)
  })
})

describe('useAgentsStore uncommitted workspace summary', () => {
  it('shows — on old relay without capability, before first snapshot, and 0 on complete empty snapshot', () => {
    const conn = useConnectionStore()
    const agents = useAgentsStore()

    // Old relay sends empty list without workspace-git-summary capability
    conn.setHello('v1', ['agents'])
    agents.applyAgentsSnapshot([])
    expect(agents.uncommittedSummary.display).toBe('—')
    expect(agents.uncommittedSummary.canEnable).toBe(false)
    agents.toggleStatusFilter('uncommitted')
    expect(agents.statusFilter.has('uncommitted')).toBe(false)

    // New relay after hello before first agents frame
    agents.resetConnectionState()
    conn.setHello('v1', ['agents', 'workspace-git-summary'])
    expect(agents.hasSnapshot).toBe(false)
    expect(agents.uncommittedSummary.display).toBe('—')

    // New relay sends complete empty snapshot
    agents.applyAgentsSnapshot([], {
      rev: 1,
      hosts: [{ host: 'local', coverage: 'ready' }],
      workspaces: [],
    })
    expect(agents.hasSnapshot).toBe(true)
    expect(agents.uncommittedSummary.display).toBe('0')
    expect(agents.uncommittedSummary.mode).toBe('exact')
    expect(agents.uncommittedSummary.canEnable).toBe(true)
  })

  it('counts dirty workspaces across hosts, deduplicates panes per workspace, and ignores clean worktrees', () => {
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    conn.setHello('v1', ['workspace-git-summary'])

    agents.applyAgentsSnapshot(
      [
        { pane_id: 'p1', host: 'local', workspace_id: 'ws-shared', status: 'working' },
        { pane_id: 'p2', host: 'local', workspace_id: 'ws-shared', status: 'idle' },
        { pane_id: 'p3', host: 'local', workspace_id: 'ws-shared', status: 'done' },
        { pane_id: 'p4', host: 'build', workspace_id: 'ws-shared', status: 'idle' },
        { pane_id: 'p5', host: 'local', workspace_id: 'ws-clean-wt', status: 'idle' },
      ],
      {
        rev: 1,
        hosts: [
          { host: 'local', coverage: 'ready' },
          { host: 'build', coverage: 'ready' },
        ],
        workspaces: [
          { host: 'local', workspace_id: 'ws-shared', state: 'dirty' },
          { host: 'build', workspace_id: 'ws-shared', state: 'dirty' },
          { host: 'local', workspace_id: 'ws-clean-wt', state: 'clean' },
        ],
      },
    )

    expect(agents.uncommittedSummary.display).toBe('2')
    expect(agents.uncommittedSummary.mode).toBe('exact')

    agents.toggleStatusFilter('uncommitted')
    expect(agents.filtered.map((p) => p.pane_id).sort()).toEqual(['p1', 'p2', 'p3', 'p4'])
  })

  it('shows N+ on partial coverage with dirty hits and — when partial has zero hits or stale panes', () => {
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    conn.setHello('v1', ['workspace-git-summary'])

    // Confirmed dirty local + unknown remote with no panes => 1+
    agents.applyAgentsSnapshot(
      [
        { pane_id: 'p1', host: 'local', workspace_id: 'ws1', status: 'idle' },
        { pane_id: 'p-stale', host: 'build', workspace_id: 'ws-stale', status: 'idle', stale: true },
      ],
      {
        rev: 1,
        hosts: [
          { host: 'local', coverage: 'ready' },
          { host: 'build', coverage: 'unknown' },
        ],
        workspaces: [
          { host: 'local', workspace_id: 'ws1', state: 'dirty' },
          { host: 'build', workspace_id: 'ws-stale', state: 'dirty' },
        ],
      },
    )

    expect(agents.uncommittedSummary.display).toBe('1+')
    expect(agents.uncommittedSummary.mode).toBe('partial')
    expect(agents.uncommittedSummary.canEnable).toBe(true)

    agents.toggleStatusFilter('uncommitted')
    // Stale pane never matches uncommitted
    expect(agents.filtered.map((p) => p.pane_id)).toEqual(['p1'])

    // Local becomes clean while build stays unknown => —
    agents.applyAgentsSnapshot(
      [
        { pane_id: 'p1', host: 'local', workspace_id: 'ws1', status: 'idle' },
      ],
      {
        rev: 2,
        hosts: [
          { host: 'local', coverage: 'ready' },
          { host: 'build', coverage: 'unknown' },
        ],
        workspaces: [
          { host: 'local', workspace_id: 'ws1', state: 'clean' },
        ],
      },
    )

    expect(agents.uncommittedSummary.display).toBe('—')
    expect(agents.uncommittedSummary.mode).toBe('unavailable')
    // Previously enabled filter remains clearable
    expect(agents.statusFilter.has('uncommitted')).toBe(true)
    agents.toggleStatusFilter('uncommitted')
    expect(agents.statusFilter.has('uncommitted')).toBe(false)
  })

  it('consumes workspace_git updates even when panes are unchanged, rejects stale rev, and degrades on missing summary', () => {
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    conn.setHello('v1', ['workspace-git-summary'])

    const paneList = [{ pane_id: 'p1', host: 'local', workspace_id: 'ws1', status: 'idle' }]
    agents.applyAgentsSnapshot(paneList, {
      rev: 2,
      hosts: [{ host: 'local', coverage: 'ready' }],
      workspaces: [{ host: 'local', workspace_id: 'ws1', state: 'dirty' }],
    })
    expect(agents.uncommittedSummary.display).toBe('1')

    // Stale/duplicate rev is ignored
    agents.applyAgentsSnapshot(paneList, {
      rev: 1,
      hosts: [{ host: 'local', coverage: 'ready' }],
      workspaces: [{ host: 'local', workspace_id: 'ws1', state: 'clean' }],
    })
    expect(agents.uncommittedSummary.display).toBe('1')

    // Newer rev with identical panes updates summary (1 -> 0)
    agents.applyAgentsSnapshot(paneList, {
      rev: 3,
      hosts: [{ host: 'local', coverage: 'ready' }],
      workspaces: [{ host: 'local', workspace_id: 'ws1', state: 'clean' }],
    })
    expect(agents.uncommittedSummary.display).toBe('0')

    // Missing summary degrades atomically to — instead of reusing old state
    agents.applyAgentsSnapshot(paneList, undefined)
    expect(agents.uncommittedSummary.display).toBe('—')
  })

  it('supports union with done and clears only uncommitted on disconnect', () => {
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    conn.setHello('v1', ['workspace-git-summary'])

    agents.applyAgentsSnapshot(
      [
        { pane_id: 'p-dirty', host: 'local', workspace_id: 'ws1', status: 'working' },
        { pane_id: 'p-done', host: 'local', workspace_id: 'ws2', status: 'done' },
      ],
      {
        rev: 1,
        hosts: [{ host: 'local', coverage: 'ready' }],
        workspaces: [
          { host: 'local', workspace_id: 'ws1', state: 'dirty' },
          { host: 'local', workspace_id: 'ws2', state: 'clean' },
        ],
      },
    )

    agents.toggleStatusFilter('uncommitted')
    agents.toggleStatusFilter('done')
    expect(agents.filtered.map((p) => p.pane_id).sort()).toEqual(['p-dirty', 'p-done'])

    // Last dirty becomes unknown => done row still remains visible
    agents.applyAgentsSnapshot(
      [
        { pane_id: 'p-dirty', host: 'local', workspace_id: 'ws1', status: 'working' },
        { pane_id: 'p-done', host: 'local', workspace_id: 'ws2', status: 'done' },
      ],
      {
        rev: 2,
        hosts: [{ host: 'local', coverage: 'ready' }],
        workspaces: [
          { host: 'local', workspace_id: 'ws1', state: 'unknown' },
          { host: 'local', workspace_id: 'ws2', state: 'clean' },
        ],
      },
    )
    expect(agents.uncommittedSummary.display).toBe('—')
    expect(agents.filtered.map((p) => p.pane_id)).toEqual(['p-done'])

    // Disconnect drops only 'uncommitted' while preserving 'done'
    conn.disconnect()
    expect(agents.statusFilter.has('uncommitted')).toBe(false)
    expect(agents.statusFilter.has('done')).toBe(true)
    expect(agents.hasSnapshot).toBe(false)
    expect(conn.hasFeature('workspace-git-summary')).toBe(false)
  })
})

describe('useConnectionStore token storage', () => {
  it('keeps the relay token in memory and scrubs localStorage copies', () => {
    localStorage.setItem('herdrem_token', 'stale')
    const conn = useConnectionStore()
    expect(conn.token).toBe('')
    expect(localStorage.getItem('herdrem_token')).toBeNull()

    conn.connect('ws://relay.example', 'live-token')
    expect(conn.token).toBe('live-token')
    expect(localStorage.getItem('herdrem_token')).toBeNull()
  })

  it('persists a relay URL without a token query', () => {
    const conn = useConnectionStore()
    conn.connect('wss://relay.example/ws?token=super-secret&keep=1')
    expect(conn.url).toBe('wss://relay.example?keep=1')
    expect(localStorage.getItem('herdrem_url')).toBe('wss://relay.example?keep=1')
    expect(localStorage.getItem('herdrem_url')).not.toContain('super-secret')
  })

  it('lifts a token query into memory when connect is not given an explicit token', () => {
    const conn = useConnectionStore()
    conn.connect('wss://relay.example/ws?token=query-secret')
    expect(conn.token).toBe('query-secret')
    expect(conn.url).toBe('wss://relay.example')
    expect(localStorage.getItem('herdrem_url')).not.toContain('query-secret')
  })

  it('mints a session cookie after a same-origin connect with a token', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValue({ ok: true, status: 204 } as Response)
    const conn = useConnectionStore()
    conn.connect(`ws://${location.host}`, 'lan-token')
    expect(fetchMock).toHaveBeenCalled()
    // Explicit re-auth revokes the old session first, then mints — flush the
    // promise chain with a macrotask.
    await new Promise((r) => setTimeout(r, 0))
    const urls = fetchMock.mock.calls.map((c) => String(c[0]))
    expect(urls[0]).toContain('/session-logout')
    expect(urls[1]).toContain('/session-auth')
    // The relay token rides the Authorization header, not the URL.
    expect(urls[1]).not.toContain('token=')
    const mintOpts = fetchMock.mock.calls[1][1] as RequestInit
    expect((mintOpts.headers as Record<string, string>).Authorization).toBe('Bearer lan-token')
    expect(localStorage.getItem('herdrem_session')).toBeNull()
    fetchMock.mockRestore()
  })
})

describe('useConnectionStore boot timeout', () => {
  it('sets booted=true after 5s even if hello never arrives', () => {
    vi.useFakeTimers()
    const conn = useConnectionStore()
    expect(conn.booted).toBe(false)
    conn.connect('ws://relay.example', '')
    // Before timeout: still not booted
    vi.advanceTimersByTime(4999)
    expect(conn.booted).toBe(false)
    // After 5s: booted becomes true so the UI is not permanently trapped
    vi.advanceTimersByTime(1)
    expect(conn.booted).toBe(true)
    vi.useRealTimers()
  })

  it('marks a timed-out boot without clearing its token', () => {
    vi.useFakeTimers()
    const conn = useConnectionStore()
    conn.connect('ws://relay.example', 'saved-token')

    vi.advanceTimersByTime(5000)
    expect(conn.bootTimedOut).toBe(true)
    expect(conn.token).toBe('saved-token')

    conn.setHello('v1', ['agents'])
    expect(conn.bootTimedOut).toBe(false)
    vi.useRealTimers()
  })

  it('clears the boot timer when hello arrives', () => {
    vi.useFakeTimers()
    const conn = useConnectionStore()
    conn.connect('ws://relay.example', '')
    conn.setHello('v1', ['agents'])
    expect(conn.booted).toBe(true)
    // Advancing past 5s should not cause any issues (timer already cleared)
    vi.advanceTimersByTime(6000)
    expect(conn.booted).toBe(true)
    vi.useRealTimers()
  })
})

describe('useConnectionStore session probe', () => {
  it('fails fast to auth when a cookieless same-origin connect meets a dead session', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValue({ status: 401 } as Response)
    const conn = useConnectionStore()
    conn.connect(`ws://${location.host}`)
    await new Promise((r) => setTimeout(r, 0))
    const urls = fetchMock.mock.calls.map((c) => String(c[0]))
    expect(urls).toHaveLength(1)
    expect(urls[0]).toContain('/session-auth')
    // No Bearer header — the probe verifies the HttpOnly session cookie.
    expect((fetchMock.mock.calls[0][1] as RequestInit).headers).toBeUndefined()
    expect(conn.bootTimedOut).toBe(true)
    // Splash stays up while App.vue's bootTimedOut watcher re-probes.
    expect(conn.booted).toBe(false)
    fetchMock.mockRestore()
  })

  it('leaves the connect alone when the session cookie is still valid', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValue({ status: 204 } as Response)
    const conn = useConnectionStore()
    conn.connect(`ws://${location.host}`)
    await new Promise((r) => setTimeout(r, 0))
    expect(conn.bootTimedOut).toBe(false)
    fetchMock.mockRestore()
  })

  it('ignores a stale probe result after a newer connect supersedes it', async () => {
    let resolveProbe: (r: Response) => void = () => {}
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockImplementation(
      () => new Promise<Response>((r) => { resolveProbe = r }),
    )
    const conn = useConnectionStore()
    conn.connect(`ws://${location.host}`)
    conn.connect('ws://relay.example', '')
    resolveProbe({ status: 401 } as Response)
    await new Promise((r) => setTimeout(r, 0))
    expect(conn.bootTimedOut).toBe(false)
    fetchMock.mockRestore()
  })

  it('fails fast when the mint probe rejects an explicit token', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValue({ status: 401 } as Response)
    const conn = useConnectionStore()
    conn.connect(`ws://${location.host}`, 'wrong-token')
    await new Promise((r) => setTimeout(r, 0))
    expect(conn.bootTimedOut).toBe(true)
    fetchMock.mockRestore()
  })
})

describe('useConnectionStore session tokens', () => {
  it('persists a connect token in sessionStorage keyed by relay URL', () => {
    const conn = useConnectionStore()
    conn.connect('wss://relay.example/ws', 'live-token')
    const stored = JSON.parse(sessionStorage.getItem('herdrem_tokens') || '{}')
    expect(stored['wss://relay.example']).toBe('live-token')
    // Never touches localStorage — the credential dies with the tab.
    expect(localStorage.getItem('herdrem_tokens')).toBeNull()
    expect(localStorage.getItem('herdrem_token')).toBeNull()
  })

  it('seeds the token ref from sessionStorage on init', () => {
    localStorage.setItem('herdrem_url', 'ws://relay.example')
    sessionStorage.setItem('herdrem_tokens', JSON.stringify({ 'ws://relay.example': 'init-token' }))
    const conn = useConnectionStore()
    expect(conn.token).toBe('init-token')
  })

  it('restores a session-stored token on a tokenless connect (restart reload)', () => {
    sessionStorage.setItem('herdrem_tokens', JSON.stringify({ 'wss://relay.example': 'saved-token' }))
    const conn = useConnectionStore()
    conn.connect('wss://relay.example', '')
    expect(conn.token).toBe('saved-token')
    // The WS dial itself gets the restored credential — no token page needed.
    expect(ws.connect).toHaveBeenCalledWith('wss://relay.example', 'saved-token')
  })

  it('drops a session-stored token when the relay rejects it', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValue({ status: 401 } as Response)
    const conn = useConnectionStore()
    conn.connect(`ws://${location.host}`, 'stale-token')
    expect(JSON.parse(sessionStorage.getItem('herdrem_tokens') || '{}')[`ws://${location.host}`]).toBe('stale-token')
    await new Promise((r) => setTimeout(r, 0))
    expect(conn.bootTimedOut).toBe(true)
    expect(JSON.parse(sessionStorage.getItem('herdrem_tokens') || '{}')).not.toHaveProperty(`ws://${location.host}`)
    fetchMock.mockRestore()
  })

  it('times out a failed relay switch even after a previous hello', () => {
    vi.useFakeTimers()
    const conn = useConnectionStore()
    conn.connect('wss://first.example', 'first-token')
    conn.setHello('1', [])
    conn.connect('wss://second.example', 'invalid-token')
    vi.advanceTimersByTime(5000)
    expect(conn.bootTimedOut).toBe(true)
    vi.useRealTimers()
  })

  it('forgets a rejected settings token so switching back does not retry it', async () => {
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValue({ status: 401 } as Response)
    const relays = useRelaysStore()
    const relay = relays.add('local', `ws://${location.host}`, 'bad-token')
    relays.setCurrent(relay.id)
    const conn = useConnectionStore()
    conn.connect(relay.url, relay.token)
    await new Promise((resolve) => setTimeout(resolve, 0))
    expect(relays.current()?.token).toBeUndefined()
    expect(conn.token).toBe('')
    expect(sessionTokenFor(relay.url)).toBe('')
    fetchMock.mockRestore()
  })

  it('slides the session cookie while connected and stops on disconnect', () => {
    vi.useFakeTimers()
    let statusCb: (s: string) => void = () => {}
    vi.mocked(ws.onStatus).mockImplementation((cb) => {
      statusCb = cb
      return () => {}
    })
    const fetchMock = vi.spyOn(globalThis, 'fetch').mockResolvedValue({ status: 204 } as Response)
    const conn = useConnectionStore()
    conn.connect(`ws://${location.host}`, 'tok')
    fetchMock.mockClear()

    statusCb('connected')
    expect(fetchMock).not.toHaveBeenCalled()

    vi.advanceTimersByTime(30 * 60 * 1000)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(String(fetchMock.mock.calls[0][0])).toContain('/session-auth')
    expect((fetchMock.mock.calls[0][1] as RequestInit).credentials).toBe('include')

    statusCb('disconnected')
    fetchMock.mockClear()
    vi.advanceTimersByTime(60 * 60 * 1000)
    expect(fetchMock).not.toHaveBeenCalled()

    fetchMock.mockRestore()
    vi.useRealTimers()
  })

  it('preserves TUI and Core lists on transient WS disconnect while clearing git/live state', () => {
    let statusCb: (s: string) => void = () => {}
    vi.mocked(ws.onStatus).mockImplementation((cb) => {
      statusCb = cb
      return () => {}
    })
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    const core = useCoreSessionsStore()

    conn.connect('ws://relay-a.example/ws', 'tok-a')
    conn.setHello('0.2.0', ['agents', 'core-sessions', 'workspace-git-summary'], 'boot-1')
    agents.applyAgentsSnapshot(
      [{ pane_id: '%1', host: 'local', workspace_id: 'w1', status: 'idle', prompt: 'Allow?' }],
      {
        rev: 1,
        hosts: [{ host: 'local', coverage: 'ready' }],
        workspaces: [{ host: 'local', workspace_id: 'w1', state: 'dirty' }],
      },
    )
    core.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [{
        session_id: 'core:local:local:t1',
        source: 'core',
        instance_id: 'local',
        machine_id: 'local',
        native_address: 't1',
        cwd: '/srv/repo',
        git_state: 'dirty',
        terminal_state: 'live',
        agent_state: 'idle',
        turn: 1,
        created_ms: 1000,
        capabilities: { read: true, send: true, keys: true, files: true, git: true },
      }],
      spaces: [{ instance_id: 'local', machine_id: 'local', id: 'sp-1', label: 'Repo', source: 'herdrem' }],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    agents.toggleStatusFilter('uncommitted')
    expect(agents.statusFilter.has('uncommitted')).toBe(true)

    // Transient disconnect drops live features and uncommitted filter, but keeps lists visible.
    statusCb('disconnected')
    expect(conn.hasLiveHello).toBe(false)
    expect(conn.features).toEqual([])
    expect(agents.hasSnapshot).toBe(false)
    expect(agents.statusFilter.has('uncommitted')).toBe(false)
    expect(agents.agents.map((p) => p.pane_id)).toEqual(['%1'])
    expect(core.hasSnapshot).toBe(false)
    expect(core.sessions.map((s) => s.session_id)).toEqual(['core:local:local:t1'])
    expect(core.spaces.map((sp) => sp.id)).toEqual(['sp-1'])

    // Fresh Pinia instance (simulating page reload) hydrates persisted per-relay cache,
    // strips ephemeral prompt/git_state, and stays isolated from another relay.
    setActivePinia(createPinia())
    const conn2 = useConnectionStore()
    const agents2 = useAgentsStore()
    const core2 = useCoreSessionsStore()
    conn2.connect('ws://relay-a.example/ws', 'tok-a')
    expect(agents2.agents.map((p) => p.pane_id)).toEqual(['%1'])
    expect(agents2.agents[0].prompt).toBeUndefined()
    expect(core2.sessions.map((s) => s.session_id)).toEqual(['core:local:local:t1'])
    expect(core2.sessions[0].git_state).toBeUndefined()
    expect(core2.spaces.map((sp) => sp.id)).toEqual(['sp-1'])

    // Switching to another relay never leaks relay-a's cached list.
    conn2.connect('ws://relay-b.example/ws', 'tok-b')
    expect(agents2.agents).toEqual([])
    expect(core2.sessions).toEqual([])

    // Explicit logout clears that relay's persisted list cache.
    conn2.connect('ws://relay-a.example/ws', 'tok-a')
    expect(agents2.agents).toHaveLength(1)
    void conn2.logout()
    conn2.connect('ws://relay-a.example/ws', 'tok-a')
    expect(agents2.agents).toEqual([])
    expect(core2.sessions).toEqual([])
  })
})
