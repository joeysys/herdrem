import { beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import App from './App.vue'
import { useAgentsStore, useConnectionStore } from './stores/connection'
import { useCoreSessionsStore } from './stores/coreSessions'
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
})
