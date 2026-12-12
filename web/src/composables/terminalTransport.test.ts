import { beforeEach, describe, expect, it, vi } from 'vitest'
import { computed, nextTick, ref } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import { flushPromises, mount } from '@vue/test-utils'
import TermInput from '../components/term/TermInput.vue'
import ShellKeys from '../components/term/ShellKeys.vue'
import {
  coreSessionAgentName,
  coreSessionKind,
  loadCoreViewMode,
  saveCoreViewMode,
} from '../stores/coreSessions'
import { toCoreKeyName } from './coreTerminalTransport'
import { useCmdHistoryStore } from '../stores/cmdHistory'
import { kindOf } from '../utils/cmdHistory'
import { resetKeyRowState } from './useKeyRowConfig'
import { safeStorage } from '../utils/storage'
import type { CoreSession } from '../api/types'
import type {
  TerminalApprovalOption,
  TerminalApprovalState,
  TerminalCapabilities,
  TerminalFillSignal,
  TerminalSessionMeta,
  TerminalSessionTransport,
} from '../types/terminalTransport'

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

function mkCore(overrides: Partial<CoreSession> = {}): CoreSession {
  return {
    session_id: 'core:local:local:t2',
    source: 'core',
    instance_id: 'local',
    machine_id: 'local',
    native_address: 't2',
    cwd: '/repo',
    terminal_state: 'live',
    agent_state: 'no_agent',
    turn: 1,
    created_ms: 1000,
    capabilities: { read: true, send: true, keys: true, attach: true, files: true, git: true },
    ...overrides,
  }
}

function createMockBackendTransport(opts: {
  kind: 'agent' | 'shell'
  agentName?: string
  blocked?: boolean
  remotePrefill?: boolean
}) {
  const draft = ref('')
  const fillSignal = ref<TerminalFillSignal | null>(null)
  const screenText = ref('')
  const approval = ref<TerminalApprovalState | null>(null)

  const sendText = vi.fn(async () => ({ ok: true as const }))
  const sendSecret = vi.fn(async () => ({ ok: true as const }))
  const sendKey = vi.fn(() => ({ ok: true as const }))
  const approve = vi.fn((_opt: TerminalApprovalOption) => {})

  const transport: TerminalSessionTransport = {
    meta: computed<TerminalSessionMeta>(() => ({
      id: 'custom:ssh:host-a:s1',
      backend: 'ssh-pty',
      kind: opts.kind,
      agentName: opts.agentName ?? '',
      title: 'host-a session',
      status: opts.blocked ? 'blocked' : 'idle',
      blocked: Boolean(opts.blocked),
      readonly: false,
      where: { paneId: 'custom:ssh:host-a:s1', host: 'host-a', workspaceId: '/srv' },
      screenText: screenText.value,
    })),
    capabilities: computed<TerminalCapabilities>(() => ({
      remotePrefill: Boolean(opts.remotePrefill),
      multilineSubmit: true,
      secretInput: true,
      forceSend: true,
      inlineShellInput: false,
      sendAck: true,
    })),
    getDraft: () => draft.value,
    setDraft: (v) => { draft.value = v },
    fillSignal,
    requestFill: (text, kind = 'append') => {
      fillSignal.value = { text, ts: Date.now(), kind }
    },
    sendText,
    sendSecret,
    sendKey,
    approval: computed(() => approval.value),
    approve,
  }

  return { transport, draft, screenText, approval, sendText, sendSecret, sendKey, approve }
}

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  safeStorage.removeItem('herdrem_key_row_agent')
  safeStorage.removeItem('herdrem_key_row_shell')
  safeStorage.removeItem('herdrem_core_view_mode')
  safeStorage.removeItem('herdrem_cmd_history')
  resetKeyRowState()
})

describe('core session classification and helpers', () => {
  it('classifies plain shell, OSC-7501 agent, fallback agent exe, and recovered_shell accurately', () => {
    const plainShell = mkCore({ argv: ['/usr/bin/fish'], foreground_name: 'fish', agent_state: 'no_agent' })
    expect(coreSessionKind(plainShell)).toBe('shell')
    expect(coreSessionAgentName(plainShell)).toBe('')

    const liveAgy = mkCore({
      argv: ['/usr/bin/fish'],
      foreground_name: 'mgraftcp',
      agent_state: 'idle',
      reported: true,
      raw_status: { state: 'idle', app: 'antigravity' },
    })
    expect(coreSessionKind(liveAgy)).toBe('agent')
    expect(coreSessionAgentName(liveAgy)).toBe('agy')

    const noOscCodex = mkCore({ argv: ['/usr/bin/fish'], foreground_name: 'codex', agent_state: 'no_agent' })
    expect(coreSessionKind(noOscCodex)).toBe('agent')
    expect(coreSessionAgentName(noOscCodex)).toBe('codex')

    const recovered = mkCore({ argv: ['codex'], foreground_name: 'fish', agent_state: 'recovered_shell', reported: true })
    expect(coreSessionKind(recovered)).toBe('shell')
    expect(coreSessionAgentName(recovered)).toBe('')
  })

  it('normalizes canonical key names for herdr-core and persists view mode defaulting to observe', () => {
    expect(toCoreKeyName('Enter')).toBe('enter')
    expect(toCoreKeyName('Escape')).toBe('esc')
    expect(toCoreKeyName('Ctrl+c')).toBe('ctrl+c')
    expect(toCoreKeyName('Shift+Tab')).toBe('shift+tab')
    expect(toCoreKeyName('Up')).toBe('up')

    expect(loadCoreViewMode()).toBe('observe')
    saveCoreViewMode('interactive')
    expect(loadCoreViewMode()).toBe('interactive')
    saveCoreViewMode('text')
    expect(loadCoreViewMode()).toBe('text')
  })
})

describe('backend-agnostic TerminalSessionTransport integration', () => {
  it('drives TermInput for an arbitrary future backend in single-phase send mode', async () => {
    const mock = createMockBackendTransport({ kind: 'agent', agentName: 'codex', blocked: true, remotePrefill: false })
    mock.approval.value = {
      verified: true,
      note: '',
      busy: false,
      options: [
        { key: 'a0', payload: 'Allow', label: 'Allow', full: 'Allow once', index: 0, tone: 'yes', sticky: false },
      ],
    }

    const w = mount(TermInput, { props: { transport: mock.transport } })
    expect(w.get('button.send-btn').text()).toBe('send')
    expect(w.find('.qa-checked').text()).toBe('Verified')

    await w.get('.appr-btn').trigger('click')
    expect(mock.approve).toHaveBeenCalledWith(expect.objectContaining({ index: 0, label: 'Allow' }))

    await w.get('textarea.cmd').setValue('run diagnostics')
    expect(w.find('.force-btn').exists()).toBe(true)
    await w.get('.force-btn').trigger('click')
    await flushPromises()
    expect(mock.sendText).toHaveBeenCalledWith('run diagnostics', { submit: true, force: true })
    expect(useCmdHistoryStore().entries[0]).toMatchObject({ c: 'run diagnostics', k: 'ag', a: 'codex' })

    // Secret prompt switches to password input and routes through sendSecret.
    mock.screenText.value = 'Enter passphrase for key:'
    await nextTick()
    const pw = w.get('input[type="password"]')
    await pw.setValue('top-secret')
    await w.get('form.input-row').trigger('submit')
    await flushPromises()
    expect(mock.sendSecret).toHaveBeenCalledWith('top-secret', 'Enter passphrase for key:')
    expect(useCmdHistoryStore().entries.map((e) => e.c)).not.toContain('top-secret')
    w.unmount()
  })

  it('drives ShellKeys in self-managed mode for a non-inline future backend', async () => {
    const mock = createMockBackendTransport({ kind: 'shell' })
    const w = mount(ShellKeys, { props: { transport: mock.transport } })

    // Non-inline backend opens the shell input box by default without touching TUI storage.
    expect(w.find('textarea[aria-label="Command to send to shell"]').exists()).toBe(true)
    expect(localStorage.getItem('herdrem_shell_input')).toBeNull()

    await w.get('textarea.cmd').setValue('uname -a')
    await w.get('form.input-row').trigger('submit')
    await flushPromises()
    expect(mock.sendText).toHaveBeenCalledWith('uname -a', { submit: true, force: false })
    const entry = useCmdHistoryStore().entries[0]
    expect(entry).toMatchObject({ c: 'uname -a', h: 'host-a' })
    expect(kindOf(entry)).toBe('sh')
    expect((w.get('textarea.cmd').element as HTMLTextAreaElement).value).toBe('')

    await w.get('[aria-label="Ctrl+c"]').trigger('pointerdown')
    expect(mock.sendKey).toHaveBeenCalledWith('Ctrl+c')
    w.unmount()
  })
})
