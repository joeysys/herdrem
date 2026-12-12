import { computed } from 'vue'
import { useTerminalStore } from '../stores/terminal'
import { displayAgent, paneKind, paneTitle, useConnectionStore } from '../stores/connection'
import { approvalNotes, waitAck, type AckResult } from '../stores/sendAck'
import { whereOf } from '../utils/cmdHistory'
import { promptChecked } from '../utils/guard'
import { uid } from '../utils/id'
import { cursorKeySequence, detectMenu, isCursorAgent, isStickyChoice, menuLabel } from '../utils/menu'
import type { Pane } from '../api/types'
import type {
  TerminalApprovalOption,
  TerminalApprovalState,
  TerminalCapabilities,
  TerminalFillKind,
  TerminalSendOutcome,
  TerminalSendResult,
  TerminalSessionMeta,
  TerminalSessionTransport,
} from '../types/terminalTransport'

function toneFor(payload: string, label?: string): 'yes' | 'no' | 'neutral' {
  const s = `${payload} ${label || ''}`.toLowerCase()
  if (/\byes\b|approve|allow|accept|continue|^y\b/.test(s)) return 'yes'
  if (/\bno\b|deny|reject|abort|skip|^n\b/.test(s)) return 'no'
  return 'neutral'
}

function cursorLabel(payload: string, isCursor: boolean): string {
  if (!isCursor) return payload
  const map: Record<string, string> = { y: 'allow once', a: 'allow always', n: 'reject' }
  return map[payload] || payload
}

function mapAck(result: AckResult): TerminalSendResult {
  if (result.ok) return { ok: true }
  return {
    ok: false,
    reason: result.reason === 'unconfirmed' ? 'unconfirmed' : 'error',
    message: result.reason === 'unconfirmed' ? 'Unconfirmed' : result.message,
  }
}

/**
 * Adapts a legacy Herdr TUI pane (`useTerminalStore` + `Pane`) to the shared
 * backend-agnostic `TerminalSessionTransport` contract.
 */
export function createTuiTerminalTransport(getPane: () => Pane | null): TerminalSessionTransport {
  const term = useTerminalStore()
  const conn = useConnectionStore()

  const meta = computed<TerminalSessionMeta>(() => {
    const p = getPane()
    const kind = p ? paneKind(p) : 'agent'
    return {
      id: p?.pane_id || '',
      backend: 'tui',
      kind,
      agentName: p ? displayAgent(p) : '',
      title: p ? paneTitle(p) : '',
      status: p?.status || '',
      blocked: (p?.status || '').toLowerCase().includes('block'),
      readonly: false,
      where: whereOf(p),
      screenText: term.content,
    }
  })

  const capabilities = computed<TerminalCapabilities>(() => ({
    remotePrefill: true,
    multilinePrefill: true,
    optionalPrefill: false,
    multilineSubmit: conn.hasFeature('send-text-paste'),
    secretInput: conn.hasFeature('secret-input'),
    forceSend: false,
    inlineShellInput: true,
    sendAck: conn.hasFeature('send-ack'),
  }))

  const fillSignal = computed(() => term.fillSignal)

  const approval = computed<TerminalApprovalState | null>(() => {
    const p = getPane()
    if (!p || !meta.value.blocked) return null
    const isShell = meta.value.kind === 'shell'
    const isCursor = !isShell && isCursorAgent(meta.value.agentName)
    let options = p.options || []
    let labels = p.option_labels || []
    if (!options.length && term.content) {
      const parsed = detectMenu(term.content)
      options = parsed.options
      labels = parsed.labels
    }
    const items: TerminalApprovalOption[] = !options.length
      ? [
          { key: 'y0', payload: 'y', label: 'y · approve', full: 'approve', index: 0, tone: 'yes', sticky: false },
          { key: 'n1', payload: 'n', label: 'n · deny', full: 'deny', index: 1, tone: 'no', sticky: false },
        ]
      : options.slice(0, 4).map((payload, i) => {
          const full = labels[i] || cursorLabel(payload, isCursor)
          return {
            key: payload + i,
            payload,
            label: menuLabel(full) || payload,
            full,
            index: i,
            tone: toneFor(payload, full),
            sticky: isStickyChoice(full),
          }
        })
    return {
      verified: !isShell && promptChecked(p),
      note: !isShell ? (approvalNotes.value[p.pane_id] || '') : '',
      busy: false,
      options: items,
    }
  })

  function getDraft(): string {
    const id = meta.value.id
    return id ? term.getInputDraft(id) : ''
  }

  function setDraft(text: string): void {
    const id = meta.value.id
    if (id) term.setInputDraft(id, text)
  }

  function requestFill(text: string, kind: TerminalFillKind = 'append'): void {
    term.requestFill(text, kind)
  }

  function sendText(body: string, opts: { submit: boolean; force?: boolean }): TerminalSendOutcome {
    if (!conn.hasFeature('send-ack')) {
      term.sendText(body, opts.submit)
      return { ok: true }
    }
    const id = uid()
    const ok = term.sendText(body, opts.submit, { requestId: id })
    if (!ok) return { ok: false, reason: 'unconfirmed', message: 'Unconfirmed' }
    return waitAck(id, meta.value.id, 'input').then(mapAck)
  }

  function sendSecret(body: string, expectTail: string): TerminalSendOutcome {
    const ack = conn.hasFeature('send-ack')
    const requestId = ack ? uid() : undefined
    const extra = requestId || expectTail ? { requestId, expectTail: expectTail || undefined } : undefined
    const ok = extra ? term.sendText(body, true, extra) : term.sendText(body, true)
    if (!ack || !requestId) return { ok: true }
    if (!ok) return { ok: false, reason: 'unconfirmed', message: 'Unconfirmed' }
    return waitAck(requestId, meta.value.id, 'input').then(mapAck)
  }

  function sendKey(key: string, opts?: { trackAck?: boolean }): TerminalSendOutcome {
    if (opts?.trackAck && conn.hasFeature('send-ack')) {
      const id = uid()
      const ok = term.sendKey(key, id)
      if (!ok) return { ok: false, reason: 'unconfirmed', message: 'Unconfirmed' }
      return waitAck(id, meta.value.id, 'input').then(mapAck)
    }
    term.sendKey(key)
    return { ok: true }
  }

  function approveCursor(index: number) {
    const p = getPane()
    const keys = cursorKeySequence(index)
    const guard = conn.hasFeature('prompt-guard')
    const ack = conn.hasFeature('send-ack')
    if (!guard && !ack) {
      term.sendKeySequence(keys)
      return
    }
    const paneId = p?.pane_id || ''
    const requestId = ack ? uid() : undefined
    const ok = term.sendKeySequence(keys, {
      promptId: guard ? p?.prompt_id : undefined,
      requestId,
    })
    if (!requestId) return
    if (!ok) {
      approvalNotes.value = { ...approvalNotes.value, [paneId]: 'Unconfirmed' }
      return
    }
    void waitAck(requestId, paneId, 'respond')
  }

  function approve(opt: TerminalApprovalOption) {
    if (meta.value.kind === 'shell') {
      term.respond(opt.payload, opt.index, true)
      return
    }
    if (isCursorAgent(meta.value.agentName)) {
      approveCursor(opt.index)
      return
    }
    term.respond(opt.payload, opt.index)
  }

  return {
    meta,
    capabilities,
    getDraft,
    setDraft,
    fillSignal,
    requestFill,
    sendText,
    sendSecret,
    sendKey,
    approval,
    approve,
  }
}
