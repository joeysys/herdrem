import { beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import App from './App.vue'
import { useLayoutMode } from './composables/useLayoutMode'
import { useAgentsStore, useConnectionStore } from './stores/connection'
import { useCoreSessionsStore } from './stores/coreSessions'
import { useDiffStore } from './stores/diff'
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

describe('App Core sessions in Spaces view & source filter', () => {
  it('shows Core sessions when spaces viewMode is persisted on a Core-only relay', async () => {
    safeStorage.setItem('herdrem_viewmode', 'spaces')
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const core = useCoreSessionsStore()

    conn.setHello('0.2.0', ['core-sessions', 'files', 'git-diff'])
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkCoreSession()],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await nextTick()

    expect(wrapper.find('.core-spaces-wrap').exists()).toBe(true)
    expect(wrapper.text()).toContain('Desktop Space')
    expect(wrapper.find('[data-session-id="core:local:local:t1"]').exists()).toBe(true)
    // Core-only relay does not advertise pane-create -> TUI workspace button hidden.
    await wrapper.find('[aria-label="Create"]').trigger('click')
    expect(wrapper.text()).toContain('New Core session')
    expect(wrapper.text()).not.toContain('New workspace')
    wrapper.unmount()
  })

  it('respects sourceFilter in Spaces view for dual-backend relays', async () => {
    safeStorage.setItem('herdrem_viewmode', 'spaces')
    const wrapper = mount(App)
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    const core = useCoreSessionsStore()

    conn.setHello('0.2.0', ['agents', 'terminal', 'pane-create', 'core-sessions'])
    agents.setAgents([
      { pane_id: '%1', kind: 'agent', agent: 'claude', status: 'idle', workspace_id: 'ws1', workspace_label: 'TUI Space' },
    ])
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [mkCoreSession()],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    await nextTick()

    // 'all': both TUI Space and Core Space visible.
    expect(wrapper.text()).toContain('TUI Space')
    expect(wrapper.text()).toContain('Desktop Space')

    // 'core': hides TUI Space, keeps Core Space.
    core.sourceFilter = 'core'
    await nextTick()
    expect(wrapper.text()).not.toContain('TUI Space')
    expect(wrapper.text()).toContain('Desktop Space')

    // 'tui': shows TUI Space, hides Core Space.
    core.sourceFilter = 'tui'
    await nextTick()
    expect(wrapper.text()).toContain('TUI Space')
    expect(wrapper.text()).not.toContain('Desktop Space')

    // Enter a TUI Space (setting activeSpaceId), then switch sourceFilter to 'core':
    // Core sessions MUST remain visible instead of rendering a blank list.
    const tuiSpaceCard = wrapper.find('.space-card')
    expect(tuiSpaceCard.exists()).toBe(true)
    await tuiSpaceCard.trigger('click')
    await nextTick()
    expect(wrapper.find('.core-spaces-wrap').exists()).toBe(false)

    core.sourceFilter = 'core'
    await nextTick()
    expect(wrapper.find('.core-spaces-wrap').exists()).toBe(true)
    expect(wrapper.text()).toContain('Desktop Space')
    expect(wrapper.find('[data-session-id="core:local:local:t1"]').exists()).toBe(true)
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

    const groups = wrapper.findAll('.core-space-group')
    expect(groups).toHaveLength(5)
    const titles = wrapper.findAll('.core-space-title').map((el) => el.text().replace(/\s+/g, ' ').trim())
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
})
