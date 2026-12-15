import { describe, expect, it } from 'vitest'
import { mount } from '@vue/test-utils'
import SessionCard from './SessionCard.vue'
import { coreSessionToCard, tuiPaneToCard, type SessionCardItem } from '../../utils/sessionCard'
import { normalizeAgentName } from '../../utils/agentName'
import type { CoreSession, Pane } from '../../api/types'

function mkPane(overrides: Partial<Pane> = {}): Pane {
  return {
    pane_id: 'w17:p12',
    kind: 'agent',
    agent: 'agy',
    name: 'webapp-agy',
    status: 'working',
    terminal_title_stripped: '[devbox] agy ~/p/p/webapp-shell',
    workspace_id: 'w17',
    workspace_label: 'webapp',
    branch: 'feat/shell',
    host: 'local',
    last_active: 1_700_000_000,
    ...overrides,
  }
}

function mkCore(overrides: Partial<CoreSession> = {}): CoreSession {
  return {
    session_id: 'core:local:local:t2',
    source: 'core',
    instance_id: 'local',
    machine_id: 'local',
    native_address: 't2',
    name: 'core-worker',
    title: 'agy ~/p/p/herdrem-v2',
    cwd: '/home/user/work/herdrem-v2',
    branch: 'feat/tasks-v2',
    terminal_state: 'live',
    agent_state: 'idle',
    reported: true,
    raw_status: { state: 'idle', app: 'antigravity' },
    turn: 1,
    created_ms: 1_700_000_000_000,
    capabilities: { read: true, send: true, keys: true, attach: true, files: true, git: true },
    ...overrides,
  }
}

describe('SessionCard unified 3-line layout', () => {
  it('renders TUI agent pane with 3 lines, always-visible pane-id, TUI badge, no pane-name, and agent icon', () => {
    const item = tuiPaneToCard(mkPane({ status: 'Working' }))
    const w = mount(SessionCard, { props: { item, now: 1_700_000_120 } })

    expect(w.find('.card-row-title .name').text()).toBe('[devbox] agy ~/p/p/webapp-shell')
    expect(w.find('.card-row-title .pane-id').text()).toBe('w17:p12')
    expect(w.find('.card-row-identity .backend-tag').text()).toBe('TUI')
    expect(w.find('.card-row-identity .kind-tag').text()).toBe('agy')
    expect(w.find('.card-row-identity .pane-name').exists()).toBe(false)
    expect(w.find('.card-row-identity .card-status').text()).toBe('working')
    expect(w.find('.card-row-context .ws-label').text()).toBe('webapp')
    expect(w.find('.card-row-context .branch').text()).toBe('⎇ feat/shell')
    expect(w.find('img').attributes('src')).toContain('agy.svg')
  })

  it('normalizes Core agent names (antigravity -> agy) and unifies lowercase status labels across backends', () => {
    const coreIdle = mount(SessionCard, { props: { item: coreSessionToCard(mkCore()) } })
    expect(coreIdle.find('.card-row-title .name').text()).toBe('agy ~/p/p/herdrem-v2')
    expect(coreIdle.find('.card-row-title .pane-id').text()).toBe('t2')
    expect(coreIdle.find('.card-row-identity .backend-tag').text()).toBe('CORE')
    expect(coreIdle.find('.card-row-identity .kind-tag').text()).toBe('agy')
    expect(coreIdle.find('.card-row-identity .pane-name').exists()).toBe(false)
    expect(coreIdle.find('.card-row-identity .card-status').text()).toBe('idle')
    expect(coreIdle.find('.card-row-context .ws-label').text()).toBe('herdrem-v2')
    expect(coreIdle.find('.card-row-context .branch').text()).toBe('⎇ feat/tasks-v2')
    expect(coreIdle.find('img').attributes('src')).toContain('agy.svg')

    expect(coreSessionToCard(mkCore({ agent_state: 'working' })).statusLabel).toBe('working')
    expect(coreSessionToCard(mkCore({ agent_state: 'done' })).statusLabel).toBe('done')
    expect(coreSessionToCard(mkCore({ agent_state: 'blocked' })).statusLabel).toBe('blocked')
    const exitedCard = coreSessionToCard(mkCore({ terminal_state: 'finished', exit_code: 0 }))
    expect(exitedCard.statusLabel).toBe('exited (0)')
    expect(exitedCard.tone).toBe('exited')

    expect(normalizeAgentName('antigravity')).toBe('agy')
    expect(normalizeAgentName('Antigravity')).toBe('agy')
    expect(normalizeAgentName('claude-code')).toBe('claude')
    expect(normalizeAgentName('cursor-agent')).toBe('cursor')
    expect(normalizeAgentName('codex')).toBe('codex')

    const coreShell = mount(SessionCard, {
      props: {
        item: coreSessionToCard(mkCore({
          name: undefined,
          tab_label: 'build-shell',
          title: 'fish ~/p/p/herdrem-v2',
          argv: ['/usr/bin/fish'],
          foreground_name: 'fish',
          agent_state: 'no_agent',
          reported: false,
          raw_status: undefined,
        })),
      },
    })
    expect(coreShell.find('.card-row-title .pane-id').text()).toBe('t2')
    expect(coreShell.find('.card-row-identity .backend-tag').text()).toBe('CORE')
    expect(coreShell.find('.card-row-identity .kind-tag').text()).toBe('shell')
    expect(coreShell.find('.card-row-identity .pane-name').exists()).toBe(false)
    expect(coreShell.find('.card-row-identity .card-status').text()).toBe('fish')
    expect(coreShell.find('.card-row-identity .card-status').classes()).toContain('shell-prog')
    expect(coreShell.find('img').attributes('src')).toContain('shell.svg')
  })

  it('renders any future backend using the same 3-line card contract', () => {
    const custom: SessionCardItem = {
      id: 'ssh:prod:s9',
      paneId: 's9',
      backend: 'ssh',
      backendLabel: 'SSH',
      kind: 'agent',
      agentName: 'codex',
      kindLabel: 'codex',
      title: 'codex ~/srv/api',
      statusLabel: 'done',
      tone: 'done',
      location: 'api',
      branch: 'main',
      host: 'prod-1',
    }
    const w = mount(SessionCard, { props: { item: custom } })
    expect(w.find('.card-row-title .pane-id').text()).toBe('s9')
    expect(w.find('.card-row-identity .backend-tag').text()).toBe('SSH')
    expect(w.find('.card-row-identity .card-status').classes()).toContain('done')
    expect(w.find('.card-row-context .host').text()).toBe('prod-1')
    expect(w.find('img').attributes('src')).toContain('codex.svg')
  })
})
