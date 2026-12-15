// SpaceView inside-space cards carry the same approval-inbox affordances as
// the list view: blocked prompt excerpt and the done-card mark-read action.
// The two card markups are independent implementations, so both are tested.

import { describe, it, expect, vi, beforeEach } from 'vitest'
import { mount } from '@vue/test-utils'
import { setActivePinia, createPinia } from 'pinia'
import SpaceView from './SpaceView.vue'
import { ws } from '../../api/ws'
import { safeStorage } from '../../utils/storage'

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

const panes = [
  {
    pane_id: 'p1',
    project: 'proj-blocked',
    cwd: '/a',
    host: 'local',
    status: 'blocked',
    kind: 'agent' as const,
    agent: 'claude',
    workspace_id: 'ws-a',
    last_active: 3,
    prompt: 'Allow edits to src/main.ts?\n[y] yes  [n] no',
    options: ['y', 'n'],
    option_labels: ['Yes', 'No'],
  },
  {
    pane_id: 'p2',
    project: 'proj-done',
    cwd: '/b',
    host: 'local',
    status: 'done',
    kind: 'agent' as const,
    agent: 'claude',
    workspace_id: 'ws-a',
    last_active: 2,
  },
]

function cardByPaneId(wrapper: ReturnType<typeof mount>, paneId: string) {
  const card = wrapper.findAll('.agent-card').find((c) => c.find('.pane-id').text() === paneId)
  expect(card, `card for ${paneId}`).toBeTruthy()
  return card!
}

beforeEach(() => {
  setActivePinia(createPinia())
  safeStorage.clear()
  vi.mocked(ws.send).mockClear()
})

describe('SpaceView inside-space cards', () => {
  function mountInside() {
    return mount(SpaceView, {
      props: { agents: panes, now: Date.now(), modelValue: { host: 'local', workspace_id: 'ws-a' } },
    })
  }

  it('renders the pane prompt on the blocked card', () => {
    const wrapper = mountInside()
    const card = cardByPaneId(wrapper, 'p1')
    const prompt = card.find('.qa-prompt')
    expect(prompt.exists()).toBe(true)
    expect(prompt.text()).toContain('Allow edits to src/main.ts?')
  })

  it('sends mark_pane_read from the done card without emitting openTerminal, replacing pane-menu', async () => {
    const wrapper = mount(SpaceView, {
      props: { agents: panes, now: Date.now(), canManage: true, modelValue: { host: 'local', workspace_id: 'ws-a' } },
    })
    const card = cardByPaneId(wrapper, 'p2')
    const btn = card.find('button[aria-label="Mark as read"]')
    expect(btn.exists()).toBe(true)
    expect(card.find('.pane-menu').exists()).toBe(false)
    expect(cardByPaneId(wrapper, 'p1').find('.pane-menu').exists()).toBe(true)
    await btn.trigger('click')

    expect(ws.send).toHaveBeenCalledWith({ type: 'mark_pane_read', pane_id: 'p2' })
    expect(wrapper.emitted('openTerminal')).toBeUndefined()
  })

  it('quick-approve sends respond without emitting openTerminal', async () => {
    const wrapper = mountInside()
    const card = cardByPaneId(wrapper, 'p1')
    await card.find('.qa-btn.yes').trigger('click')

    expect(ws.send).toHaveBeenCalledWith(
      expect.objectContaining({ type: 'respond', pane_id: 'p1', text: 'y' }),
    )
    expect(wrapper.emitted('openTerminal')).toBeUndefined()
  })

  it('Enter keydown on the mark-read button does not emit openTerminal', async () => {
    const wrapper = mountInside()
    const card = cardByPaneId(wrapper, 'p2')
    await card.find('button[aria-label="Mark as read"]').trigger('keydown.enter')

    expect(wrapper.emitted('openTerminal')).toBeUndefined()
  })

  it('Enter keydown on the card itself emits openTerminal', async () => {
    const wrapper = mountInside()
    await cardByPaneId(wrapper, 'p2').trigger('keydown.enter')

    expect(wrapper.emitted('openTerminal')).toEqual([['p2']])
  })

  it('groups by branch+path: same branch name at different cwds stays separate', () => {
    // Branch is resolved per-cwd server-side, so "main" at /repo/a and "main"
    // at /repo/b are different repos' main — one group per (cwd, branch).
    localStorage.setItem('herdrem_group_by_branch', 'true')
    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        modelValue: { host: 'local', workspace_id: 'ws-a' },
        agents: [
          { ...panes[1], pane_id: 'a1', cwd: '/repo/a', branch: 'main' },
          { ...panes[1], pane_id: 'a2', cwd: '/repo/b', branch: 'main' },
          { ...panes[1], pane_id: 'a3', cwd: '/repo/a', branch: 'main' },
        ],
      },
    })

    const headers = wrapper.findAll('.branch-header')
    expect(headers.length).toBe(2)
    expect(headers[0].find('.branch-count').text()).toBe('2')
    expect(headers[1].find('.branch-count').text()).toBe('1')
    // Identical branch names are disambiguated by the shortest distinct cwd
    // suffix, and the full path stays available on hover.
    expect(wrapper.findAll('.branch-cwd').map((n) => n.text())).toEqual(['…/a', '…/b'])
    expect(wrapper.findAll('.branch-cwd')[0].attributes('title')).toBe('/repo/a')
  })

  it('widens the cwd suffix until it disambiguates colliding basenames', () => {
    localStorage.setItem('herdrem_group_by_branch', 'true')
    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        modelValue: { host: 'local', workspace_id: 'ws-a' },
        agents: [
          { ...panes[1], pane_id: 'a1', cwd: '/x/api', branch: 'main' },
          { ...panes[1], pane_id: 'a2', cwd: '/y/api', branch: 'main' },
          { ...panes[1], pane_id: 'a3', cwd: '/a/proj', branch: 'main' },
          { ...panes[1], pane_id: 'a4', cwd: '/b/a/proj', branch: 'main' },
        ],
      },
    })

    expect(wrapper.findAll('.branch-cwd').map((n) => n.text())).toEqual([
      '/x/api', // all 2 segments needed — complete path, no ellipsis
      '/y/api',
      '/a/proj', // whole path — every shorter suffix also ends the longer path
      '/b/a/proj',
    ])
  })

  it('labels every group in a multi-cwd space, even a unique branch name', () => {
    // Project identity is positional: the user cannot tell "main @ /repo/a"
    // from "main @ /repo/b" by the branch alone, so each group names its path.
    localStorage.setItem('herdrem_group_by_branch', 'true')
    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        modelValue: { host: 'local', workspace_id: 'ws-a' },
        agents: [
          { ...panes[1], pane_id: 'a1', cwd: '/repo/a', branch: 'main' },
          { ...panes[1], pane_id: 'a2', cwd: '/repo/b', branch: 'dev' },
          { ...panes[1], pane_id: 'a3', cwd: '/repo/c' }, // no branch
        ],
      },
    })

    expect(wrapper.findAll('.branch-header').length).toBe(3)
    expect(wrapper.findAll('.branch-cwd').map((n) => n.text())).toEqual(['…/a', '…/b', '…/c'])
  })

  it('shows no cwd suffix when all panes share one cwd', () => {
    localStorage.setItem('herdrem_group_by_branch', 'true')
    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        modelValue: { host: 'local', workspace_id: 'ws-a' },
        agents: [
          { ...panes[1], pane_id: 'a1', cwd: '/repo/a', branch: 'main' },
          { ...panes[1], pane_id: 'a2', cwd: '/repo/a', branch: 'dev' },
        ],
      },
    })

    expect(wrapper.findAll('.branch-header').length).toBe(2)
    expect(wrapper.findAll('.branch-cwd').length).toBe(0)
  })

  it('grid order follows workspace recency, not the blocked-first input order', () => {
    // `filtered` pins blocked panes; App.vue hands that sorted array straight
    // to SpaceView — a workspace containing a blocked pane must not jump the
    // grid queue ahead of a more recently active workspace.
    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        agents: [
          { ...panes[0], pane_id: 'b1', workspace_id: 'ws-old', last_active: 1 },
          { pane_id: 'i1', project: 'proj-idle', cwd: '/i', host: 'local', status: 'idle', kind: 'agent', agent: 'claude', workspace_id: 'ws-new', last_active: 100 },
        ],
      },
    })

    const order = wrapper.findAll('.space-card .sc-id').map((n) => n.text())
    expect(order).toEqual(['ws-new', 'ws-old'])
  })

  it('keeps recency order when panes also carry workspace_order', async () => {
    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        canManage: true,
        agents: [
          { ...panes[0], pane_id: 'b1', workspace_id: 'ws-late', last_active: 100, workspace_order: 2 },
          { ...panes[1], pane_id: 'i1', workspace_id: 'ws-early', last_active: 1, workspace_order: 0 },
        ],
      },
    })

    expect(wrapper.findAll('.space-card .sc-id').map((n) => n.text())).toEqual(['ws-late', 'ws-early'])
    await wrapper.find('button[aria-label="Workspace actions"]').trigger('click')
    expect(wrapper.find('[data-action="move-up"]').exists()).toBe(false)
    expect(wrapper.find('[data-action="move-down"]').exists()).toBe(false)
  })

  it('sorts by workspace_order in manual mode, including 0', async () => {
    localStorage.setItem('herdrem_space_sort', 'manual')
    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        canManage: true,
        agents: [
          { ...panes[0], pane_id: 'b1', workspace_id: 'ws-late', last_active: 100, workspace_order: 2 },
          { ...panes[1], pane_id: 'i1', workspace_id: 'ws-early', last_active: 1, workspace_order: 0 },
        ],
      },
    })

    expect(wrapper.findAll('.space-card .sc-id').map((n) => n.text())).toEqual(['ws-early', 'ws-late'])
    await wrapper.find('[aria-label="Space order"] button[title="Most recently active first"]').trigger('click')
    expect(wrapper.findAll('.space-card .sc-id').map((n) => n.text())).toEqual(['ws-late', 'ws-early'])
  })

  it('move up sends the index in the list before removal', async () => {
    localStorage.setItem('herdrem_space_sort', 'manual')
    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        canManage: true,
        agents: [
          { ...panes[0], pane_id: 'a', workspace_id: 'ws-0', workspace_order: 0, last_active: 1 },
          { ...panes[1], pane_id: 'b', workspace_id: 'ws-1', workspace_order: 1, last_active: 2 },
        ],
      },
    })

    const cards = wrapper.findAll('.space-card')
    await cards[1].find('button[aria-label="Workspace actions"]').trigger('click')
    await wrapper.find('[data-action="move-up"]').trigger('click')

    expect(ws.send).toHaveBeenCalledWith({
      type: 'workspace_move',
      workspace_id: 'ws-1',
      host: 'local',
      insert_index: 0,
    })
  })

  it('move down sends the index after the target', async () => {
    localStorage.setItem('herdrem_space_sort', 'manual')
    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        canManage: true,
        agents: [
          { ...panes[0], pane_id: 'a', workspace_id: 'ws-0', workspace_order: 0, last_active: 1 },
          { ...panes[1], pane_id: 'b', workspace_id: 'ws-1', workspace_order: 1, last_active: 2 },
          { ...panes[1], pane_id: 'c', workspace_id: 'ws-2', workspace_order: 2, last_active: 3 },
        ],
      },
    })

    await wrapper.findAll('.space-card')[0].find('button[aria-label="Workspace actions"]').trigger('click')
    await wrapper.find('[data-action="move-down"]').trigger('click')

    expect(ws.send).toHaveBeenCalledWith({
      type: 'workspace_move',
      workspace_id: 'ws-0',
      host: 'local',
      insert_index: 2,
    })
  })

  it('opens workspace menu when menuSpace prop is set and emits menu-opened', async () => {
    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        canManage: true,
        agents: [
          { ...panes[0], pane_id: 'a', workspace_id: 'ws-0', last_active: 1 },
        ],
        menuSpace: { host: 'local', workspace_id: 'ws-0' },
      },
    })

    expect(wrapper.emitted('menu-opened')).toHaveLength(1)
    expect(wrapper.findComponent({ name: 'SessionMenu' }).exists()).toBe(true)
  })

  it('keeps identical workspace_id across different hosts as separate space cards', async () => {
    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        canManage: true,
        agents: [
          { ...panes[0], pane_id: 'p-h1', host: 'h1', workspace_id: 'ws-shared', last_active: 10 },
          { ...panes[1], pane_id: 'p-h2', host: 'h2', workspace_id: 'ws-shared', last_active: 5 },
        ],
      },
    })

    const cards = wrapper.findAll('.space-card')
    expect(cards).toHaveLength(2)
    expect(cards.map((c) => c.find('.sc-host').text())).toEqual(['h1', 'h2'])

    await cards[1].find('.sc-open').trigger('click')
    expect(wrapper.emitted('update:modelValue')).toEqual([[{ host: 'h2', workspace_id: 'ws-shared' }]])
  })

  it('renders unified Core Spaces alongside TUI Spaces, enforces read-only App boundary, and launches new sessions inside a Core Space', async () => {
    const coreSession = {
      session_id: 'core:local:local:t1',
      source: 'core' as const,
      instance_id: 'local',
      machine_id: 'local',
      native_address: 't1',
      title: 'agy',
      cwd: '/srv/alpha',
      branch: 'main',
      space_id: 'sp-hr',
      space_label: 'Alpha',
      space_source: 'herdrem' as const,
      terminal_state: 'live' as const,
      agent_state: 'working' as const,
      turn: 1,
      created_ms: 5000,
      capabilities: { read: true, send: true, keys: true, files: true, git: true },
    }
    const coreSpaces = [
      { instance_id: 'local', machine_id: 'local', id: 'sp-app', label: 'Desktop App', source: 'app' as const, order: 0 },
      { instance_id: 'local', machine_id: 'local', id: 'sp-hr', label: 'Alpha', source: 'herdrem' as const, cwd: '/srv/alpha', order: 1 },
    ]
    const coreSources = [{ instance_id: 'local', health: 'ready' as const, can_manage_spaces: true, can_label: true }]

    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        agents: [panes[0]],
        coreSessions: [coreSession],
        coreSpaces,
        coreSources,
        includeEmptyCoreSpaces: true,
        canManageCoreSpaces: true,
      },
    })

    expect(wrapper.find('.new-space-btn').exists()).toBe(true)
    const appCard = wrapper.get('[data-core-space-id="sp-app"]')
    expect(appCard.get('.sc-badge').text()).toBe('APP')
    expect(appCard.find('.sc-menu').exists()).toBe(false)

    const hrCard = wrapper.get('[data-core-space-id="sp-hr"]')
    expect(hrCard.get('.sc-badge').text()).toBe('CORE')
    expect(hrCard.find('.sc-menu').exists()).toBe(true)

    await hrCard.get('.sc-open').trigger('click')
    const emittedKey = wrapper.emitted('update:coreSpace')?.[0]?.[0] as string
    expect(emittedKey).toBeTruthy()

    await wrapper.setProps({ coreSpace: emittedKey })
    expect(wrapper.find('.space-inside').exists()).toBe(true)
    expect(wrapper.get('.space-name').text()).toBe('Alpha')
    await wrapper.get('.split-btn').trigger('click')
    expect(wrapper.emitted('newCoreSession')).toEqual([[{
      instanceId: 'local',
      machineId: 'local',
      spaceId: 'sp-hr',
      cwd: '/srv/alpha',
    }]])
  })

  it('sorts TUI Spaces and Core Spaces together by recency in Recent mode', () => {
    const wrapper = mount(SpaceView, {
      props: {
        now: Date.now(),
        agents: [
          { ...panes[0], pane_id: 'p-old', workspace_id: 'ws-old', workspace_label: 'TUI Old', last_active: 1000 },
          { ...panes[1], pane_id: 'p-new', workspace_id: 'ws-new', workspace_label: 'TUI New', last_active: 3000 },
        ],
        coreSessions: [
          {
            session_id: 'core:local:local:t-mid',
            source: 'core',
            instance_id: 'local',
            machine_id: 'local',
            native_address: 't-mid',
            title: 'agy',
            cwd: '/srv/mid',
            space_id: 'sp-mid',
            space_label: 'Core Mid',
            space_source: 'herdrem',
            terminal_state: 'live',
            agent_state: 'idle',
            turn: 1,
            created_ms: 1500_000,
            status_ms: 2000_000,
            capabilities: { read: true, send: true, keys: true, files: true, git: true },
          },
          {
            session_id: 'core:local:local:t-latest',
            source: 'core',
            instance_id: 'local',
            machine_id: 'local',
            native_address: 't-latest',
            title: 'agy',
            cwd: '/srv/latest',
            space_id: 'sp-latest',
            space_label: 'Core Latest',
            space_source: 'herdrem',
            terminal_state: 'live',
            agent_state: 'working',
            turn: 1,
            created_ms: 4000_000,
            capabilities: { read: true, send: true, keys: true, files: true, git: true },
          },
        ],
        coreSpaces: [
          { instance_id: 'local', machine_id: 'local', id: 'sp-mid', label: 'Core Mid', source: 'herdrem' },
          { instance_id: 'local', machine_id: 'local', id: 'sp-latest', label: 'Core Latest', source: 'herdrem' },
        ],
        coreSources: [{ instance_id: 'local', health: 'ready', can_manage_spaces: true }],
        includeEmptyCoreSpaces: true,
      },
    })

    expect(wrapper.findAll('.space-grid .space-card .sc-label').map((n) => n.text())).toEqual([
      'Core Latest',
      'TUI New',
      'Core Mid',
      'TUI Old',
    ])
  })

  it('never marks a Core space green (done) for exited sessions', () => {
    const wrapper = mount(SpaceView, {
      props: {
        agents: [],
        now: 3000,
        coreSessions: [
          {
            session_id: 'core:local:local:t-only-exited',
            source: 'core',
            instance_id: 'local',
            machine_id: 'local',
            native_address: 't-only-exited',
            title: 'fish',
            cwd: '/srv/only-exited',
            space_id: 'sp-exited',
            space_label: 'Only Exited',
            space_source: 'herdrem',
            terminal_state: 'finished',
            agent_state: 'finished',
            exit_code: 0,
            turn: 0,
            created_ms: 2000_000,
            capabilities: { read: true, send: false, keys: false, files: false, git: false, remove: true },
          },
          {
            session_id: 'core:local:local:t-mix-exited',
            source: 'core',
            instance_id: 'local',
            machine_id: 'local',
            native_address: 't-mix-exited',
            title: 'fish',
            cwd: '/srv/mixed',
            space_id: 'sp-mixed',
            space_label: 'Mixed Space',
            space_source: 'herdrem',
            terminal_state: 'finished',
            agent_state: 'finished',
            exit_code: 0,
            turn: 0,
            created_ms: 1000_000,
            capabilities: { read: true, send: false, keys: false, files: false, git: false, remove: true },
          },
          {
            session_id: 'core:local:local:t-mix-idle',
            source: 'core',
            instance_id: 'local',
            machine_id: 'local',
            native_address: 't-mix-idle',
            title: 'agy',
            cwd: '/srv/mixed',
            space_id: 'sp-mixed',
            space_label: 'Mixed Space',
            space_source: 'herdrem',
            terminal_state: 'live',
            agent_state: 'idle',
            turn: 1,
            created_ms: 1500_000,
            capabilities: { read: true, send: true, keys: true, files: true, git: true },
          },
        ],
        coreSpaces: [
          { instance_id: 'local', machine_id: 'local', id: 'sp-exited', label: 'Only Exited', source: 'herdrem' },
          { instance_id: 'local', machine_id: 'local', id: 'sp-mixed', label: 'Mixed Space', source: 'herdrem' },
        ],
        coreSources: [{ instance_id: 'local', health: 'ready', can_manage_spaces: true }],
        includeEmptyCoreSpaces: true,
      },
    })

    const cards = wrapper.findAll('.space-grid .space-card')
    const byLabel = Object.fromEntries(cards.map((c) => [c.get('.sc-label').text(), c]))
    expect(byLabel['Only Exited'].classes()).toContain('exited')
    expect(byLabel['Only Exited'].classes()).not.toContain('done')
    expect(byLabel['Only Exited'].get('.sc-status').text()).toBe('exited')

    expect(byLabel['Mixed Space'].classes()).toContain('idle')
    expect(byLabel['Mixed Space'].classes()).not.toContain('done')
    expect(byLabel['Mixed Space'].get('.sc-status').text()).toBe('idle')
  })
})
