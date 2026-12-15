import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import App from './App.vue'
import { useLayoutMode } from './composables/useLayoutMode'
import { useAgentsStore, useConnectionStore } from './stores/connection'
import { useCoreSessionsStore } from './stores/coreSessions'
import { useDiffStore } from './stores/diff'
import { useFilesStore } from './stores/files'
import { ws } from './api/ws'
import { safeStorage } from './utils/storage'
import type { CoreSession } from './api/types'

vi.mock('./api/ws', () => ({
  ws: {
    send: vi.fn(() => true),
    connect: vi.fn(),
    disconnect: vi.fn(),
    onMessage: vi.fn(() => () => {}),
    onStatus: vi.fn(() => () => {}),
    status: 'connected',
  },
}))

function mkCoreSession(overrides: Partial<CoreSession> = {}): CoreSession {
  return {
    session_id: 'core:local:local:t1',
    source: 'core',
    instance_id: 'local',
    machine_id: 'local',
    native_address: 't1',
    title: 'core-agent',
    cwd: '/srv/demo',
    space_id: 'sp1',
    space_label: 'Desktop Space',
    tab_id: 'tb1',
    tab_label: 'Tab 1',
    terminal_state: 'live',
    agent_state: 'working',
    turn: 1,
    created_ms: 1000,
    capabilities: { read: true, send: true, keys: true, files: true, git: true },
    ...overrides,
  }
}

beforeEach(() => {
  setActivePinia(createPinia())
  safeStorage.clear()
  sessionStorage.clear()
})

describe('App Core sessions in Spaces view & header create menu', () => {
  it('shows Core sessions when spaces viewMode is persisted on a Core-only relay and gates header create menu to Core', async () => {
    safeStorage.setItem('herdrem_viewmode', 'spaces')
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const core = useCoreSessionsStore()

    conn.setHello('0.2.0', ['core-sessions', 'core-spaces', 'files', 'git-diff'])
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkCoreSession()],
      sources: [{ instance_id: 'local', health: 'ready', can_manage_spaces: true }],
    })
    await nextTick()

    expect(wrapper.find('.source-filter-row').exists()).toBe(false)
    expect(wrapper.find('.core-space-card').exists()).toBe(true)
    expect(wrapper.text()).toContain('Desktop Space')
    await wrapper.find('.core-space-card .sc-open').trigger('click')
    await nextTick()
    expect(wrapper.find('[data-session-id="core:local:local:t1"]').exists()).toBe(true)
    // Core-only relay: no section headers, shows unified New space & New session for Core only.
    await wrapper.find('[aria-label="Create"]').trigger('click')
    expect(wrapper.findAll('#app-create-menu .new-pane-section')).toHaveLength(0)
    expect(wrapper.find('[data-create="core-space"]').text()).toContain('New space')
    expect(wrapper.find('[data-create="core-session"]').text()).toContain('New session')
    expect(wrapper.find('[data-create="tui-space"]').exists()).toBe(false)
    expect(wrapper.find('[data-create="tui-session"]').exists()).toBe(false)
    wrapper.unmount()
  })

  it('groups header Create menu by active backend, opens TUI New session as tab, and defaults Core New space to also launching a terminal', async () => {
    safeStorage.setItem('herdrem_viewmode', 'spaces')
    safeStorage.setItem('herdrem_core_source_filter', 'tui')
    vi.mocked(ws.send).mockClear()
    const wrapper = mount(App, { attachTo: document.body })
    try {
      const conn = useConnectionStore()
      const agents = useAgentsStore()
      const core = useCoreSessionsStore()

      // 1. TUI-only relay: no section headers, unified New space & New session, and New session creates a tab (not a split).
      conn.setHello('0.2.0', ['agents', 'terminal', 'pane-create'])
      agents.setAgents([
        { pane_id: '%1', kind: 'agent', agent: 'claude', status: 'idle', host: 'box-a', workspace_id: 'ws1', workspace_label: 'TUI Space', last_active: 100 },
      ])
      await nextTick()
      await wrapper.get('[aria-label="Create"]').trigger('click')
      expect(wrapper.findAll('#app-create-menu .new-pane-section')).toHaveLength(0)
      expect(wrapper.find('[data-create="tui-space"]').text()).toContain('New space')
      expect(wrapper.find('[data-create="tui-session"]').text()).toContain('New session')
      expect(wrapper.find('[data-create="core-space"]').exists()).toBe(false)
      expect(wrapper.find('[data-create="core-session"]').exists()).toBe(false)

      await wrapper.get('[data-create="tui-session"]').trigger('click')
      expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
        type: 'pane_create',
        mode: 'tab',
        workspace_id: 'ws1',
        host: 'box-a',
      }))

      // 2. Dual-backend relay: no backend filter row; both TUI & Core Spaces render together;
      //    header Create menu shows Core / TUI section headers with unified New space & New session.
      vi.mocked(ws.send).mockClear()
      conn.setHello('0.2.0', ['agents', 'terminal', 'pane-create', 'core-sessions', 'core-spaces'])
      core.applySnapshot({
        type: 'core_sessions',
        rev: 1,
        sessions: [mkCoreSession()],
        sources: [{ instance_id: 'local', health: 'ready', can_manage_spaces: true }],
      })
      await nextTick()

      expect(wrapper.find('.source-filter-row').exists()).toBe(false)
      expect(wrapper.findAll('.src-chip')).toHaveLength(0)
      expect(wrapper.text()).toContain('TUI Space')
      expect(wrapper.text()).toContain('Desktop Space')

      const createBtn = wrapper.get('[aria-label="Create"]')
      await createBtn.trigger('click')
      expect(wrapper.findAll('#app-create-menu .new-pane-section').map((s) => s.text())).toEqual(['Core', 'TUI'])
      expect(wrapper.find('[data-create="core-space"]').text()).toContain('New space')
      expect(wrapper.find('[data-create="core-session"]').text()).toContain('New session')
      expect(wrapper.find('[data-create="tui-space"]').text()).toContain('New space')
      expect(wrapper.find('[data-create="tui-session"]').text()).toContain('New session')

      // 3. Clicking Core "New space" defaults "Also start a default terminal" to checked:
      //    after core_space_create succeeds with created_space_id, it immediately launches core_session_run in that Space.
      await wrapper.get('[data-create="core-space"]').trigger('click')
      await nextTick()
      const launchCheck = wrapper.get('.session-sheet input[name="launch_terminal"]').element as HTMLInputElement
      expect(launchCheck.checked).toBe(true)
      await wrapper.get('.session-sheet input[name="label"]').setValue('Header Space')
      await wrapper.get('.session-sheet input[name="cwd"]').setValue('/srv/header')
      await wrapper.get('.session-sheet form').trigger('submit')
      const call = vi.mocked(ws.send).mock.calls.find(([m]) => m.type === 'core_space_create')?.[0] as
        | { type: string; req_id?: string; label?: string; cwd?: string }
        | undefined
      expect(call).toEqual(expect.objectContaining({ type: 'core_space_create', label: 'Header Space', cwd: '/srv/header' }))
      core.applySnapshot({
        type: 'core_sessions',
        rev: 2,
        req_id: String(call?.req_id),
        created_space_id: 'sp-header',
        sessions: core.sessions,
        sources: core.sources,
      })
      await flushPromises()
      await nextTick()
      expect(wrapper.find('.session-sheet').exists()).toBe(false)
      expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
        type: 'core_session_run',
        instance_id: 'local',
        cwd: '/srv/header',
        space_id: 'sp-header',
      }))
      expect(document.activeElement).toBe(createBtn.element)
    } finally {
      wrapper.unmount()
    }
  })

  it('opens a Core session card with Space as well as Enter', async () => {
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const core = useCoreSessionsStore()

    conn.setHello('0.2.0', ['core-sessions'])
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkCoreSession()],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await nextTick()

    const card = wrapper.find('[data-core-session-id="core:local:local:t1"]')
    expect(card.exists()).toBe(true)
    await card.trigger('keydown', { key: ' ' })
    await nextTick()
    expect(core.activeSessionId).toBe('core:local:local:t1')
    expect(wrapper.find('.core-view').exists()).toBe(true)
    wrapper.unmount()
  })

  it('switches desktop split right pane from Core to TUI when opening Git diff/status from a TUI card menu', async () => {
    const layout = useLayoutMode()
    layout.setPreference('desktop')
    const pushSpy = vi.spyOn(history, 'pushState')
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    const core = useCoreSessionsStore()
    const diff = useDiffStore()

    try {
      conn.booted = true
      conn.setHello('0.2.0', ['agents', 'terminal', 'git-diff', 'git-commit', 'core-sessions'])
      agents.setAgents([
        { pane_id: '%9', kind: 'agent', agent: 'claude', project: 'tui-repo', cwd: '/srv/tui-repo', host: 'local', status: 'idle' },
      ])
      core.applySnapshot({
        type: 'core_sessions',
        sessions: [mkCoreSession()],
        sources: [{ instance_id: 'local', health: 'ready' }],
      })
      await nextTick()

      // 1. From list view, opening Git diff from TUI card menu pushes history exactly once.
      history.replaceState({ view: 'root' }, '')
      pushSpy.mockClear()
      await wrapper.find('[data-pane-id="%9"] .ctx-trigger').trigger('click')
      await nextTick()
      const listDiffBtn = wrapper.findAll('.ctx-item').find((b) => b.text().toLowerCase().includes('git diff'))
      expect(listDiffBtn).toBeTruthy()
      await listDiffBtn!.trigger('click')
      await nextTick()
      expect(diff.open).toBe(true)
      expect(diff.state?.mode).toBe('unstaged')
      expect(pushSpy).toHaveBeenCalledTimes(1)

      // 2. Open Core session in desktop split view, then trigger TUI card Git diff:
      //    must clear Core view, render TUI terminal, open diff, and not double-push history.
      await wrapper.find('[data-session-id="core:local:local:t1"]').trigger('click')
      await nextTick()
      expect(wrapper.find('.core-view').exists()).toBe(true)

      pushSpy.mockClear()
      await wrapper.find('[data-pane-id="%9"] .ctx-trigger').trigger('click')
      await nextTick()
      const diffBtn = wrapper.findAll('.ctx-item').find((b) => b.text().toLowerCase().includes('git diff'))
      expect(diffBtn).toBeTruthy()
      await diffBtn!.trigger('click')
      await nextTick()

      expect(wrapper.find('.core-view').exists()).toBe(false)
      expect(core.activeSessionId).toBe('')
      expect(diff.open).toBe(true)
      expect(diff.state?.mode).toBe('unstaged')
      expect(diff.state?.cwd).toBe('/srv/tui-repo')
      expect(pushSpy).toHaveBeenCalledTimes(0)

      // 3. Repeat from Core session using Git status menu action.
      await wrapper.find('[data-session-id="core:local:local:t1"]').trigger('click')
      await nextTick()
      expect(wrapper.find('.core-view').exists()).toBe(true)

      pushSpy.mockClear()
      await wrapper.find('[data-pane-id="%9"] .ctx-trigger').trigger('click')
      await nextTick()
      const statusBtn = wrapper.findAll('.ctx-item').find((b) => b.text().toLowerCase().includes('git status'))
      expect(statusBtn).toBeTruthy()
      await statusBtn!.trigger('click')
      await nextTick()

      expect(wrapper.find('.core-view').exists()).toBe(false)
      expect(core.activeSessionId).toBe('')
      expect(diff.open).toBe(true)
      expect(diff.state?.mode).toBe('status')
      expect(diff.state?.cwd).toBe('/srv/tui-repo')
      expect(pushSpy).toHaveBeenCalledTimes(0)
    } finally {
      wrapper.unmount()
      pushSpy.mockRestore()
      layout.setPreference('auto')
    }
  })

  it('separates Core Spaces and directory groups across instances and machines with distinguishable titles', async () => {
    safeStorage.setItem('herdrem_viewmode', 'spaces')
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const core = useCoreSessionsStore()

    conn.setHello('0.2.0', ['core-sessions'])
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [
        // Same space_id across local and remote machines with distinct labels.
        mkCoreSession({
          session_id: 'core:local:local:t1',
          instance_id: 'local',
          machine_id: 'local',
          space_id: 'sp1',
          space_label: 'Space A',
        }),
        mkCoreSession({
          session_id: 'core:local:box-1:t2',
          instance_id: 'local',
          machine_id: 'box-1',
          native_address: 'box-1/t2',
          space_id: 'sp1',
          space_label: 'Space B',
        }),
        // Same space_id AND same space_label on another instance.
        mkCoreSession({
          session_id: 'core:prod:local:t3',
          instance_id: 'prod',
          machine_id: 'local',
          space_id: 'sp1',
          space_label: 'Space A',
        }),
        // Same fallback cwd across local and remote machines.
        mkCoreSession({
          session_id: 'core:local:local:t4',
          instance_id: 'local',
          machine_id: 'local',
          space_id: undefined,
          space_label: undefined,
          cwd: '/srv/shared',
        }),
        mkCoreSession({
          session_id: 'core:local:box-1:t5',
          instance_id: 'local',
          machine_id: 'box-1',
          native_address: 'box-1/t5',
          space_id: undefined,
          space_label: undefined,
          cwd: '/srv/shared',
        }),
      ],
      sources: [
        { instance_id: 'local', health: 'ready' },
        { instance_id: 'prod', health: 'ready' },
      ],
    })
    await nextTick()

    const cards = wrapper.findAll('.core-space-card')
    expect(cards).toHaveLength(5)
    const titles = cards.map((card) => `${card.find('.sc-label').text().trim()} · ${card.find('.sc-host').text().trim()}`)
    expect(new Set(titles).size).toBe(5)
    expect(titles).toEqual(expect.arrayContaining([
      'Space A · local / local',
      'Space B · local / box-1',
      'Space A · prod / local',
      'shared · local / local',
      'shared · local / box-1',
    ]))
    wrapper.unmount()
  })

  it('restores focus to the Create button when the New Core modal closes on Escape', async () => {
    const wrapper = mount(App, { attachTo: document.body })
    try {
      const conn = useConnectionStore()
      const core = useCoreSessionsStore()
      conn.setHello('0.2.0', ['core-sessions'])
      core.applySnapshot({
        type: 'core_sessions',
        sessions: [mkCoreSession()],
        sources: [{ instance_id: 'local', health: 'ready' }],
      })
      await nextTick()

      const createBtn = wrapper.get('[aria-label="Create"]')
      await createBtn.trigger('click')
      const item = wrapper.find('[data-create="core-session"]')
      expect(item.exists()).toBe(true)
      await item.trigger('click')
      const modal = wrapper.find('.core-modal')
      expect(modal.exists()).toBe(true)

      await modal.trigger('keydown', { key: 'Escape' })
      await nextTick()
      expect(wrapper.find('.core-modal').exists()).toBe(false)
      expect(document.activeElement).toBe(createBtn.element)
    } finally {
      wrapper.unmount()
    }
  })

  it('folds Core sessions into unified agents and shells header counts without a separate core label, and respects kindFilter', async () => {
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    const core = useCoreSessionsStore()

    conn.setHello('0.2.0', ['agents', 'terminal', 'core-sessions'])
    agents.setAgents([
      { pane_id: '%1', kind: 'agent', agent: 'claude', status: 'idle', workspace_id: 'ws1' },
      { pane_id: '%2', kind: 'shell', status: 'idle', workspace_id: 'ws1' },
    ])
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [
        mkCoreSession({
          session_id: 'core:local:local:t1',
          agent_state: 'idle',
          reported: true,
          raw_status: { state: 'idle', app: 'antigravity' },
        }),
        mkCoreSession({
          session_id: 'core:local:local:t2',
          argv: ['/usr/bin/fish'],
          foreground_name: 'fish',
          agent_state: 'no_agent',
          reported: false,
          raw_status: undefined,
        }),
      ],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await nextTick()

    const head = wrapper.get('.head-counts')
    expect(head.text()).not.toContain('core')
    expect(head.get('.count.agents').text()).toBe('2')
    expect(head.get('.count.shells').text()).toBe('2')

    // Filtering by kind applies uniformly to Core sessions as well.
    agents.kindFilter = 'agent'
    await nextTick()
    expect(wrapper.find('[data-core-session-id="core:local:local:t1"]').exists()).toBe(true)
    expect(wrapper.find('[data-core-session-id="core:local:local:t2"]').exists()).toBe(false)

    agents.kindFilter = 'shell'
    await nextTick()
    expect(wrapper.find('[data-core-session-id="core:local:local:t1"]').exists()).toBe(false)
    expect(wrapper.find('[data-core-session-id="core:local:local:t2"]').exists()).toBe(true)

    wrapper.unmount()
  })

  it('exposes capability-gated ⋯ context menu actions on Core cards and dispatches them properly', async () => {
    const layout = useLayoutMode()
    layout.setPreference('desktop')
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const core = useCoreSessionsStore()
    const diff = useDiffStore()
    const files = useFilesStore()
    vi.mocked(ws.send).mockClear()

    try {
      conn.booted = true
      conn.setHello('0.2.0', ['core-sessions', 'files', 'git-diff', 'git-commit'])
      core.applySnapshot({
        type: 'core_sessions',
        sessions: [
          mkCoreSession({
            session_id: 'core:local:local:t1',
            file_host: 'local',
            capabilities: { read: true, send: true, keys: true, files: true, git: true },
          }),
          mkCoreSession({
            session_id: 'core:local:local:t2',
            native_address: 't2',
            terminal_state: 'finished',
            agent_state: 'finished',
            capabilities: { read: true, send: false, keys: false, files: false, git: false, remove: true },
          }),
        ],
        sources: [{ instance_id: 'local', health: 'ready' }],
      })
      await nextTick()

      // 1. Live authorized Core card offers open, read, files, git diff, git status, interrupt — no TUI-only items.
      await wrapper.find('[data-core-session-id="core:local:local:t1"] .ctx-trigger').trigger('click')
      await nextTick()
      const labels = wrapper.findAll('.ctx-item').map((b) => b.text().toLowerCase())
      expect(labels.some((l) => l.includes('open terminal'))).toBe(true)
      expect(labels.some((l) => l.includes('read output'))).toBe(true)
      expect(labels.some((l) => l.includes('browse files'))).toBe(true)
      expect(labels.some((l) => l.includes('git diff'))).toBe(true)
      expect(labels.some((l) => l.includes('git status'))).toBe(true)
      expect(labels.some((l) => l.includes('interrupt'))).toBe(true)
      expect(labels.some((l) => l.includes('delete session'))).toBe(false)
      expect(labels.some((l) => l.includes('mark as read'))).toBe(false)
      expect(labels.some((l) => l.includes('mark as agent'))).toBe(false)

      // 2. Clicking interrupt sends ctrl+c over core_session_keys without opening the terminal.
      const interruptBtn = wrapper.findAll('.ctx-item').find((b) => b.text().toLowerCase().includes('interrupt'))!
      await interruptBtn.trigger('click')
      await nextTick()
      expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
        type: 'core_session_keys',
        session_id: 'core:local:local:t1',
        keys: ['ctrl+c'],
      }))
      expect(wrapper.find('.core-view').exists()).toBe(false)

      // 3. Clicking git diff opens the Core session and diff panel bound to session_id.
      await wrapper.find('[data-core-session-id="core:local:local:t1"] .ctx-trigger').trigger('click')
      await nextTick()
      const diffBtn = wrapper.findAll('.ctx-item').find((b) => b.text().toLowerCase().includes('git diff'))!
      await diffBtn.trigger('click')
      await nextTick()
      expect(wrapper.find('.core-view').exists()).toBe(true)
      expect(diff.open).toBe(true)
      expect(diff.state?.mode).toBe('unstaged')
      expect(diff.state?.paneId).toBe('core:local:local:t1')

      // 4. Clicking browse files opens the file browser bound to session_id.
      await wrapper.find('[data-core-session-id="core:local:local:t1"] .ctx-trigger').trigger('click')
      await nextTick()
      const filesBtn = wrapper.findAll('.ctx-item').find((b) => b.text().toLowerCase().includes('browse files'))!
      await filesBtn.trigger('click')
      await nextTick()
      expect(files.browserOpen).toBe(true)
      expect(files.paneId).toBe('core:local:local:t1')

      // 5. Exited & unauthorized Core card hides interrupt/files/git and offers delete session.
      await wrapper.find('[data-core-session-id="core:local:local:t2"] .ctx-trigger').trigger('click')
      await nextTick()
      const exitedLabels = wrapper.findAll('.ctx-item').map((b) => b.text().toLowerCase())
      expect(exitedLabels.some((l) => l.includes('open terminal'))).toBe(true)
      expect(exitedLabels.some((l) => l.includes('read output'))).toBe(true)
      expect(exitedLabels.some((l) => l.includes('delete session'))).toBe(true)
      expect(exitedLabels.some((l) => l.includes('browse files'))).toBe(false)
      expect(exitedLabels.some((l) => l.includes('git diff'))).toBe(false)
      expect(exitedLabels.some((l) => l.includes('git status'))).toBe(false)
      expect(exitedLabels.some((l) => l.includes('interrupt'))).toBe(false)

      vi.mocked(ws.send).mockClear()
      const delBtn = wrapper.findAll('.ctx-item').find((b) => b.text().toLowerCase().includes('delete session'))!
      await delBtn.trigger('click')
      await nextTick()
      expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
        type: 'core_session_remove',
        session_id: 'core:local:local:t2',
      }))
    } finally {
      wrapper.unmount()
      layout.setPreference('auto')
    }
  })

  it('supports Core Space management for herdrem Spaces while keeping herdr-app Spaces read-only', async () => {
    safeStorage.setItem('herdrem_viewmode', 'spaces')
    vi.mocked(ws.send).mockClear()
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const core = useCoreSessionsStore()

    conn.setHello('0.2.0', ['core-sessions', 'core-spaces'])
    core.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [
        mkCoreSession({
          session_id: 'core:local:local:t-app',
          native_address: 't-app',
          space_id: 'sp-app',
          space_label: 'App Space',
          space_source: 'app',
        }),
        mkCoreSession({
          session_id: 'core:local:local:t-hr',
          native_address: 't-hr',
          space_id: 'sp-hr',
          space_label: 'Herdrem Space',
          space_source: 'herdrem',
        }),
      ],
      spaces: [
        { instance_id: 'local', machine_id: 'local', id: 'sp-app', label: 'App Space', source: 'app', order: 0 },
        { instance_id: 'local', machine_id: 'local', id: 'sp-hr', label: 'Herdrem Space', source: 'herdrem', cwd: '/srv/hr', order: 1 },
        { instance_id: 'local', machine_id: 'local', id: 'sp-empty', label: 'Empty Space', source: 'herdrem', order: 2 },
      ],
      sources: [{ instance_id: 'local', health: 'ready', can_manage_spaces: true, can_label: true }],
    })
    await nextTick()

    // App Space is read-only (no ⋯ menu), herdrem Spaces have ⋯ menus, and empty herdrem Space is shown.
    const appCard = wrapper.get('[data-core-space-id="sp-app"]')
    expect(appCard.attributes('data-space-source')).toBe('app')
    expect(appCard.find('.sc-menu').exists()).toBe(false)

    const hrCard = wrapper.get('[data-core-space-id="sp-hr"]')
    expect(hrCard.attributes('data-space-source')).toBe('herdrem')
    expect(hrCard.find('.sc-menu').exists()).toBe(true)

    expect(wrapper.find('[data-core-space-id="sp-empty"]').exists()).toBe(true)

    // "+ Space" with "Also start a default terminal" unchecked creates only the Space (no core_session_run).
    await wrapper.get('.new-space-btn').trigger('click')
    await nextTick()
    await wrapper.get('.session-sheet input[name="label"]').setValue('Backend')
    await wrapper.get('.session-sheet input[name="cwd"]').setValue('/srv/backend')
    await wrapper.get('.session-sheet input[name="launch_terminal"]').setValue(false)
    await wrapper.get('.session-sheet form').trigger('submit')
    const createCall = vi.mocked(ws.send).mock.calls.find(([m]) => m.type === 'core_space_create')?.[0] as
      | { type: string; req_id?: string; instance_id?: string; machine_id?: string; label?: string; cwd?: string }
      | undefined
    expect(createCall).toEqual(expect.objectContaining({
      type: 'core_space_create',
      instance_id: 'local',
      machine_id: 'local',
      label: 'Backend',
      cwd: '/srv/backend',
    }))
    // Acknowledge via snapshot carrying the matching req_id to close the dialog.
    core.applySnapshot({
      type: 'core_sessions',
      rev: 2,
      req_id: String(createCall?.req_id),
      created_space_id: 'sp-backend',
      sessions: core.sessions,
      spaces: core.spaces,
      sources: core.sources,
    })
    await flushPromises()
    await nextTick()
    expect(wrapper.find('.session-sheet').exists()).toBe(false)
    expect(vi.mocked(ws.send).mock.calls.some(([m]) => m.type === 'core_session_run')).toBe(false)

    // Enter herdrem Space -> session ⋯ offers "move to space…" and sends core_session_move_space.
    await hrCard.get('.sc-open').trigger('click')
    await nextTick()
    await wrapper.get('[data-core-session-id="core:local:local:t-hr"] .pane-menu').trigger('click')
    await nextTick()
    const moveBtn = wrapper.findAll('.ctx-item').find((b) => b.text().toLowerCase().includes('move to space'))
    expect(moveBtn).toBeTruthy()
    await moveBtn!.trigger('click')
    await nextTick()
    await wrapper.get('[data-testid="move-space-select"]').setValue('sp-empty')
    await wrapper.get('.session-sheet form').trigger('submit')
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_session_move_space',
      session_id: 'core:local:local:t-hr',
      space_id: 'sp-empty',
    }))
    // Close move dialog before entering App Space.
    await wrapper.get('.session-sheet button[type="button"]').trigger('click')
    await nextTick()

    // Return to grid, enter App Space -> App-attributed session does NOT offer "move to space…".
    await wrapper.get('.space-back').trigger('click')
    await nextTick()
    await wrapper.get('[data-core-space-id="sp-app"] .sc-open').trigger('click')
    await nextTick()
    await wrapper.get('[data-core-session-id="core:local:local:t-app"] .pane-menu').trigger('click')
    await nextTick()
    const appMenuLabels = wrapper.findAll('.ctx-item').map((b) => b.text().toLowerCase())
    expect(appMenuLabels.some((l) => l.includes('move to space'))).toBe(false)

    wrapper.unmount()
  })

  it('interleaves TUI panes and Core sessions chronologically in List view while keeping blocked agents pinned', async () => {
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    const core = useCoreSessionsStore()

    conn.setHello('0.2.0', ['agents', 'terminal', 'core-sessions'])
    agents.setAgents([
      { pane_id: '%tui-old', kind: 'agent', agent: 'claude', status: 'idle', last_active: 1000, workspace_id: 'ws1' },
      { pane_id: '%tui-new', kind: 'agent', agent: 'claude', status: 'working', last_active: 3000, workspace_id: 'ws1' },
      { pane_id: '%tui-blocked', kind: 'agent', agent: 'claude', status: 'blocked', last_active: 500, workspace_id: 'ws1' },
    ])
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [
        mkCoreSession({
          session_id: 'core:local:local:mid',
          native_address: 't-mid',
          agent_state: 'idle',
          created_ms: 1500_000,
          status_ms: 2000_000,
        }),
        mkCoreSession({
          session_id: 'core:local:local:newest',
          native_address: 't-new',
          agent_state: 'working',
          created_ms: 4000_000,
        }),
        mkCoreSession({
          session_id: 'core:local:local:blocked',
          native_address: 't-blk',
          agent_state: 'blocked',
          created_ms: 800_000,
        }),
      ],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await nextTick()

    const orderedIds = wrapper
      .findAll('.agent-list .agent-card')
      .map((el) => el.attributes('data-session-id') || el.attributes('data-pane-id'))
    expect(orderedIds).toEqual([
      'core:local:local:blocked', // blocked, 800s
      '%tui-blocked',             // blocked, 500s
      'core:local:local:newest',  // 4000s
      '%tui-new',                 // 3000s
      'core:local:local:mid',     // status_ms 2000s > created_ms 1500s
      '%tui-old',                 // 1000s
    ])

    wrapper.unmount()
  })

  it('shows server-verified quick-approve buttons on blocked Core cards in List view and scopes TodoManager to an opened Core Space', async () => {
    vi.mocked(ws.send).mockClear()
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const core = useCoreSessionsStore()

    conn.setHello('0.2.0', ['core-sessions', 'core-spaces', 'core-approval', 'files'], 'boot-1')
    core.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [
        mkCoreSession({
          session_id: 'core:local:local:t-blk',
          native_address: 't-blk',
          space_id: 'sp-hr',
          space_label: 'Herdrem Space',
          space_source: 'herdrem',
          agent_state: 'blocked',
          turn: 2,
        }),
      ],
      spaces: [
        { instance_id: 'local', machine_id: 'local', id: 'sp-hr', label: 'Herdrem Space', source: 'herdrem' },
      ],
      sources: [{ instance_id: 'local', health: 'ready', can_manage_spaces: true }],
    })
    core.applyContent({
      type: 'core_session_content',
      session_id: 'core:local:local:t-blk',
      text: '1. Allow\n2. Deny\n',
      how: 'screen',
      complete: false,
      why: 'blocked',
      approval: {
        prompt_id: 'p-verified-1',
        turn: 2,
        kind: 'numbered',
        options: [
          { index: 0, label: 'Allow', full: 'Allow', tone: 'yes', action: 'keys' },
          { index: 1, label: 'Deny', full: 'Deny', tone: 'no', action: 'keys' },
        ],
      },
    })
    await nextTick()

    const card = wrapper.get('[data-core-session-id="core:local:local:t-blk"]')
    expect(card.find('.qa-checked').text()).toBe('Verified')
    const qaBtns = card.findAll('.quick-approve .qa-btn')
    expect(qaBtns.map((b) => b.text())).toEqual(['Allow', 'Deny'])
    await qaBtns[0].trigger('click')
    expect(ws.send).toHaveBeenCalledWith(expect.objectContaining({
      type: 'core_session_approve',
      session_id: 'core:local:local:t-blk',
      prompt_id: 'p-verified-1',
      option_index: 0,
    }))

    // Switch to Spaces, enter the Core Space, and open TodoManager -> auto-scoped to sp-hr!
    await wrapper.get('[aria-label="Spaces view"]').trigger('click')
    await nextTick()
    await wrapper.get('[data-core-space-id="sp-hr"] .sc-open').trigger('click')
    await nextTick()
    await wrapper.get('[aria-label="Manage todos"]').trigger('click')
    await nextTick()
    const scopeSelect = wrapper.get('select[aria-label="Workspace scope: filters list, binds new todos"]')
    expect((scopeSelect.element as HTMLSelectElement).value).toBe('local\u0000sp-hr')

    wrapper.unmount()
  })

  it('tracks and filters uncommitted Core spaces in Core-only and dual-backend modes', async () => {
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    const core = useCoreSessionsStore()

    // 1. Core-only mode with workspace-git-summary enabled
    conn.setHello('0.2.0', ['core-sessions', 'core-spaces', 'workspace-git-summary'], 'boot-1')
    core.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [
        mkCoreSession({
          session_id: 'core:local:local:t-dirty-1',
          native_address: 't-dirty-1',
          space_id: 'sp-dirty',
          space_label: 'Dirty Space',
          space_source: 'herdrem',
          cwd: '/srv/dirty',
          git_state: 'dirty',
          agent_state: 'idle',
        }),
        mkCoreSession({
          session_id: 'core:local:local:t-dirty-2',
          native_address: 't-dirty-2',
          space_id: 'sp-dirty',
          space_label: 'Dirty Space',
          space_source: 'herdrem',
          cwd: '/srv/dirty',
          git_state: 'clean',
          agent_state: 'working',
        }),
        mkCoreSession({
          session_id: 'core:local:local:t-clean',
          native_address: 't-clean',
          space_id: 'sp-clean',
          space_label: 'Clean Space',
          space_source: 'herdrem',
          cwd: '/srv/clean',
          git_state: 'clean',
          agent_state: 'blocked',
        }),
      ],
      spaces: [
        { instance_id: 'local', machine_id: 'local', id: 'sp-dirty', label: 'Dirty Space', source: 'herdrem' },
        { instance_id: 'local', machine_id: 'local', id: 'sp-clean', label: 'Clean Space', source: 'herdrem' },
        { instance_id: 'local', machine_id: 'local', id: 'sp-empty', label: 'Empty Space', source: 'herdrem' },
      ],
      sources: [{ instance_id: 'local', health: 'ready', can_manage_spaces: true }],
    })
    await nextTick()

    const uncommittedBtn = wrapper.get('.stat.uncommitted')
    expect(uncommittedBtn.find('.n').text()).toBe('1')
    expect(uncommittedBtn.attributes('aria-disabled')).toBeUndefined()

    // Clicking uncommitted filters list to all sessions in the dirty Core space (both t-dirty-1 & t-dirty-2)
    await uncommittedBtn.trigger('click')
    await nextTick()
    expect(agents.statusFilter.has('uncommitted')).toBe(true)
    const listIds = wrapper.findAll('.agent-list .agent-card').map((el) => el.attributes('data-session-id'))
    expect(listIds.sort()).toEqual(['core:local:local:t-dirty-1', 'core:local:local:t-dirty-2'])

    // Switching to Spaces shows only Dirty Space (clean and empty spaces hidden)
    await wrapper.get('[aria-label="Spaces view"]').trigger('click')
    await nextTick()
    const spaceIds = wrapper.findAll('[data-core-space-id]').map((el) => el.attributes('data-core-space-id'))
    expect(spaceIds).toEqual(['sp-dirty'])

    // Union with blocked brings in t-clean (blocked) alongside dirty space
    await wrapper.get('[aria-label="List view"]').trigger('click')
    await nextTick()
    await wrapper.get('.stat.blocked').trigger('click')
    await nextTick()
    const unionIds = wrapper.findAll('.agent-list .agent-card').map((el) => el.attributes('data-session-id'))
    expect(unionIds.sort()).toEqual([
      'core:local:local:t-clean',
      'core:local:local:t-dirty-1',
      'core:local:local:t-dirty-2',
    ])

    // 2. Dual-backend mode merges TUI + Core dirty space counts
    conn.setHello('0.2.0', ['agents', 'core-sessions', 'core-spaces', 'workspace-git-summary'], 'boot-1')
    agents.applyAgentsSnapshot(
      [
        { pane_id: '%tui-dirty', kind: 'agent', agent: 'claude', workspace_id: 'w1', host: 'local', status: 'idle', last_active: 1000 },
        { pane_id: '%tui-clean', kind: 'agent', agent: 'claude', workspace_id: 'w2', host: 'local', status: 'idle', last_active: 900 },
      ],
      {
        rev: 1,
        hosts: [{ host: 'local', coverage: 'ready' }],
        workspaces: [
          { host: 'local', workspace_id: 'w1', state: 'dirty' },
          { host: 'local', workspace_id: 'w2', state: 'clean' },
        ],
      },
    )
    await nextTick()
    expect(wrapper.get('.stat.uncommitted .n').text()).toBe('2')

    wrapper.unmount()
  })

  it('shows mark-read button covering menu trigger on done Core cards in List and Spaces views', async () => {
    vi.mocked(ws.send).mockClear()
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const core = useCoreSessionsStore()

    conn.setHello('0.2.0', ['core-sessions', 'core-spaces', 'core-mark-read'], 'boot-1')
    core.applySnapshot({
      type: 'core_sessions',
      rev: 1,
      sessions: [
        mkCoreSession({
          session_id: 'core:local:local:t-done',
          native_address: 't-done',
          space_id: 'sp-hr',
          space_label: 'Herdrem Space',
          space_source: 'herdrem',
          agent_state: 'done',
          raw_status: { state: 'done', app: 'antigravity' },
        }),
      ],
      spaces: [
        { instance_id: 'local', machine_id: 'local', id: 'sp-hr', label: 'Herdrem Space', source: 'herdrem' },
      ],
      sources: [{ instance_id: 'local', health: 'ready', can_manage_spaces: true }],
    })
    await nextTick()

    // List view: ✓ replaces ⋯ and sends core_session_mark_read without opening terminal
    const listCard = wrapper.get('[data-core-session-id="core:local:local:t-done"]')
    expect(listCard.find('.ctx-trigger').exists()).toBe(false)
    const listMarkBtn = listCard.get('button.mark-read')
    await listMarkBtn.trigger('click')
    expect(ws.send).toHaveBeenCalledWith({
      type: 'core_session_mark_read',
      session_id: 'core:local:local:t-done',
    })
    expect(core.activeSessionId).toBe('')

    // Spaces view: inside the Core Space, ✓ replaces ⋯ and sends core_session_mark_read
    vi.mocked(ws.send).mockClear()
    await wrapper.get('[aria-label="Spaces view"]').trigger('click')
    await nextTick()
    await wrapper.get('[data-core-space-id="sp-hr"] .sc-open').trigger('click')
    await nextTick()
    const spaceCard = wrapper.get('[data-core-session-id="core:local:local:t-done"]')
    expect(spaceCard.find('.pane-menu').exists()).toBe(false)
    await spaceCard.get('button.mark-read').trigger('click')
    expect(ws.send).toHaveBeenCalledWith({
      type: 'core_session_mark_read',
      session_id: 'core:local:local:t-done',
    })

    wrapper.unmount()
  })
})
