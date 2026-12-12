import { computed } from 'vue'
import {
  coreCwdBase,
  coreSessionAgentName,
  coreSessionKind,
  coreSessionTitle,
  useCoreSessionsStore,
} from '../stores/coreSessions'
import { useConnectionStore } from '../stores/connection'
import type {
  TerminalApprovalOption,
  TerminalApprovalState,
  TerminalCapabilities,
  TerminalFillKind,
  TerminalSendOutcome,
  TerminalSessionMeta,
  TerminalSessionTransport,
} from '../types/terminalTransport'

export interface CoreTerminalTransportOptions {
  sessionId: () => string
  isLiveInteractiveOpen: () => boolean
  liveScreenText: () => string
  liveBracketedPaste: () => boolean
  /** Optional direct VT key sender when Live interactive attach is open. */
  sendLiveKey?: (key: string) => boolean
}

/** Normalizes shared UI canonical key names to herdr-core `terminal.keys` names. */
export function toCoreKeyName(key: string): string {
  const k = key.trim()
  if (!k) return ''
  switch (k.toLowerCase()) {
    case 'enter':
    case 'return':
      return 'enter'
    case 'escape':
    case 'esc':
      return 'esc'
    case 'tab':
      return 'tab'
    case 'shift+tab':
    case 'btab':
    case 'backtab':
      return 'shift+tab'
    case 'backspace':
    case 'bspace':
      return 'backspace'
    case 'up':
      return 'up'
    case 'down':
      return 'down'
    case 'left':
      return 'left'
    case 'right':
      return 'right'
    case 'space':
      return 'space'
    default:
      if (k.toLowerCase().startsWith('ctrl+') || k.toLowerCase().startsWith('alt+')) {
        return k.toLowerCase()
      }
      return k
  }
}

/**
 * Adapts a herdr-core session (`useCoreSessionsStore`) to the shared
 * backend-agnostic `TerminalSessionTransport` contract.
 */
export function createCoreTerminalTransport(opts: CoreTerminalTransportOptions): TerminalSessionTransport {
  const coreStore = useCoreSessionsStore()
  const conn = useConnectionStore()

  const session = computed(() => {
    const id = opts.sessionId()
    return id ? coreStore.sessions.find((s) => s.session_id === id) || null : null
  })

  const meta = computed<TerminalSessionMeta>(() => {
    const id = opts.sessionId()
    const s = session.value
    const finished = s?.terminal_state === 'finished'
    const content = coreStore.getContent(id)
    return {
      id,
      backend: 'core',
      kind: coreSessionKind(s),
      agentName: coreSessionAgentName(s),
      title: s ? coreSessionTitle(s) : id,
      status: s?.agent_state || '',
      blocked: !finished && s?.agent_state === 'blocked',
      readonly: !s || finished,
      where: {
        paneId: id || undefined,
        host: s?.file_host || s?.machine_id || 'local',
        workspaceId: s?.space_id || s?.cwd || 'default',
        workspaceLabel: s?.space_label || (s ? coreCwdBase(s) : '') || undefined,
      },
      screenText: opts.liveScreenText() || content?.text || '',
    }
  })

  const capabilities = computed<TerminalCapabilities>(() => ({
    remotePrefill: opts.isLiveInteractiveOpen(),
    multilinePrefill: false,
    optionalPrefill: opts.isLiveInteractiveOpen(),
    multilineSubmit: true,
    secretInput: opts.isLiveInteractiveOpen(),
    forceSend: true,
    inlineShellInput: false,
    sendAck: true,
  }))

  const statusNote = computed(() => coreStore.sendNote(opts.sessionId()))
  const busy = computed(() => coreStore.isSending(opts.sessionId()))

  const fillSignal = computed(() => {
    const sig = coreStore.fillSignal
    const id = opts.sessionId()
    if (!sig || !id || sig.sessionId !== id) return null
    return { text: sig.text, ts: sig.ts, kind: sig.kind }
  })

  // Core MUST NEVER guess unverified approval buttons: only expose options when
  // server-side `core-approval` has verified the visible screen prompt_id.
  const approval = computed<TerminalApprovalState | null>(() => {
    const id = opts.sessionId()
    if (!id || !meta.value.blocked || !conn.hasFeature('core-approval')) return null
    const ap = coreStore.getApproval(id)
    if (!ap || !ap.options?.length) return null
    return {
      verified: true,
      note: coreStore.approvalNote(id),
      busy: coreStore.isApproving(id),
      options: ap.options.map((opt) => ({
        key: `${ap.prompt_id}:${opt.index}`,
        payload: opt.label,
        label: opt.label,
        full: opt.full || opt.label,
        index: opt.index,
        tone: opt.tone === 'yes' || opt.tone === 'no' ? opt.tone : 'neutral',
        sticky: Boolean(opt.sticky),
      })),
    }
  })

  function getDraft(): string {
    return coreStore.getDraft(opts.sessionId())
  }

  function setDraft(text: string): void {
    coreStore.setDraft(opts.sessionId(), text)
  }

  function requestFill(text: string, kind: TerminalFillKind = 'append'): void {
    coreStore.requestFill(opts.sessionId(), text, kind)
  }

  function clearStatusNote(): void {
    coreStore.clearSendNote(opts.sessionId())
  }

  function sendText(text: string, sendOpts: { submit: boolean; force?: boolean }): TerminalSendOutcome {
    if (meta.value.readonly) {
      return { ok: false, reason: 'error', message: 'Session is unavailable.' }
    }
    if (!sendOpts.submit) {
      if (!opts.isLiveInteractiveOpen()) {
        return { ok: false, reason: 'error', message: 'Live Attach is not connected.' }
      }
      return coreStore.sendAttachPrefillAsync(opts.sessionId(), text, {
        paste: opts.liveBracketedPaste(),
        submit: false,
      })
    }
    return coreStore.sendDraftAsync(opts.sessionId(), text, Boolean(sendOpts.force))
  }

  function sendSecret(secret: string, expectTail: string): TerminalSendOutcome {
    if (meta.value.readonly || !opts.isLiveInteractiveOpen()) {
      return { ok: false, reason: 'error', message: 'Live Attach is not connected.' }
    }
    return coreStore.sendAttachSecretAsync(opts.sessionId(), secret, expectTail)
  }

  function prefillText(text: string): void {
    if (meta.value.readonly || !opts.isLiveInteractiveOpen() || !text) return
    coreStore.sendAttachPrefill(opts.sessionId(), text, {
      paste: opts.liveBracketedPaste(),
      submit: false,
    })
  }

  function prefillHint(text: string): string {
    return /[\r\n]/.test(text)
      ? 'Multi-line pre-fill is not supported; keep editing in the local draft and use Send to submit it'
      : 'Pre-fill single-line draft into the live terminal without submitting Enter'
  }

  function sendKey(key: string): TerminalSendOutcome {
    if (meta.value.readonly) return { ok: false, reason: 'error' }
    const norm = toCoreKeyName(key)
    if (!norm) return { ok: false, reason: 'error' }
    if (opts.isLiveInteractiveOpen() && opts.sendLiveKey?.(norm)) {
      coreStore.clearSendNote(opts.sessionId())
      return { ok: true }
    }
    const ok = coreStore.sendKeys(opts.sessionId(), [norm])
    return ok ? { ok: true } : { ok: false, reason: 'unconfirmed', message: coreStore.sendNote(opts.sessionId()) }
  }

  function approve(opt: TerminalApprovalOption): void {
    const id = opts.sessionId()
    const ap = coreStore.getApproval(id)
    if (!ap || coreStore.isApproving(id)) return
    coreStore.approveSession(id, ap.prompt_id, opt.index)
  }

  return {
    meta,
    capabilities,
    statusNote,
    busy,
    getDraft,
    setDraft,
    fillSignal,
    requestFill,
    clearStatusNote,
    sendText,
    sendSecret,
    prefillText,
    prefillHint,
    sendKey,
    approval,
    approve,
  }
}
