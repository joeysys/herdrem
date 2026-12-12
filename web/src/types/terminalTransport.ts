import type { ComputedRef, Ref } from 'vue'
import type { Where } from '../utils/cmdHistory'

export type TerminalKind = 'agent' | 'shell'
export type TerminalFillKind = 'append' | 'prepend' | 'replace'

export interface TerminalFillSignal {
  text: string
  ts: number
  kind: TerminalFillKind
}

export interface TerminalSendResult {
  ok: boolean
  reason?: 'unconfirmed' | 'stale' | 'error'
  message?: string
}

export type TerminalSendOutcome = TerminalSendResult | Promise<TerminalSendResult>

export interface TerminalApprovalOption {
  /** Stable unique key for rendering */
  key: string
  /** Raw payload (e.g. 'y', '1', or option label) */
  payload: string
  /** Short button label */
  label: string
  /** Full option description for tooltip */
  full: string
  /** 0-based option index */
  index: number
  tone: 'yes' | 'no' | 'neutral'
  sticky: boolean
}

export interface TerminalApprovalState {
  /** Whether options were verified server-side (renders Verified badge) */
  verified: boolean
  /** Status or error note associated with quick approvals */
  note: string
  /** Whether an approval request is currently in-flight */
  busy: boolean
  /** Clickable choices; empty list means no quick-approval buttons should render */
  options: TerminalApprovalOption[]
}

export interface TerminalSessionMeta {
  /** Globally unique session or pane ID */
  id: string
  /** Backend family identifier ('tui' | 'core' | future backends) */
  backend: string
  /** Dynamic session mode; switches live when a shell launches or exits an agent */
  kind: TerminalKind
  /** Agent name used for skill prefixes, menu heuristics, and history metadata */
  agentName: string
  /** Display title used for history metadata */
  title: string
  /** Normalized status string */
  status: string
  /** Whether the session is waiting for user approval/action */
  blocked: boolean
  /** Whether input controls are disabled (e.g. finished or removed session) */
  readonly: boolean
  /** Scope metadata for history ranking and recording */
  where: Where & { workspaceLabel?: string }
  /** Visible/buffered screen text used for secret prompt detection */
  screenText: string
}

export interface TerminalCapabilities {
  /**
   * Supports two-phase remote fill (`fill` text into remote terminal without Enter,
   * then confirm with Enter).
   * - TUI: true (`pane send-text` + `pane send-keys Enter`)
   * - Core Live interactive attach: true (single-line via `core_attach_input`)
   * - Core Observe/Text & atomic-submit backends: false (local draft + single-shot `send`)
   */
  remotePrefill: boolean
  /**
   * Whether `remotePrefill` also accepts multi-line text. When false (e.g. Core Live
   * attach), single-line drafts use two-phase `fill` → `send` while multi-line drafts
   * fall back seamlessly to atomic `send`.
   */
  multilinePrefill?: boolean
  /**
   * Optional secondary single-line prefill action while keeping primary submit
   * single-phase (e.g. ShellKeys in Core Live interactive attach).
   */
  optionalPrefill?: boolean
  /** Supports multi-line text submission (Shift+Enter / pasted newlines) */
  multilineSubmit: boolean
  /** Supports inline verified password input right now */
  secretInput: boolean
  /** Supports force-send override when blocked */
  forceSend: boolean
  /**
   * Whether the terminal view embeds an inline shell input inside the output stream
   * (TUI). Backends without an inline prompt default ShellKeys' bottom input box open.
   */
  inlineShellInput: boolean
  /** Whether the backend tracks explicit send acknowledgements */
  sendAck: boolean
}

export interface TerminalSessionTransport {
  readonly meta: ComputedRef<TerminalSessionMeta>
  readonly capabilities: ComputedRef<TerminalCapabilities>
  /** Optional external status note owned by the backend store (e.g. Core disconnect note) */
  readonly statusNote?: ComputedRef<string>
  /** Optional external in-flight busy flag owned by the backend store */
  readonly busy?: ComputedRef<boolean>

  // Draft & external fill integration (file browser, preview, history, todo)
  getDraft(): string
  setDraft(text: string): void
  readonly fillSignal: Readonly<Ref<TerminalFillSignal | null>>
  requestFill(text: string, kind?: TerminalFillKind): void
  clearStatusNote?(): void

  // Text & secret submission
  sendText(text: string, opts: { submit: boolean; force?: boolean }): TerminalSendOutcome
  sendSecret(secret: string, expectTail: string): TerminalSendOutcome

  // Optional secondary prefill (when capabilities.optionalPrefill is true)
  prefillText?(text: string): void
  prefillHint?(text: string): string

  // Named key presses (canonical names: 'Enter', 'Escape', 'Tab', 'Ctrl+c', 'Up', ...)
  sendKey(key: string, opts?: { trackAck?: boolean }): TerminalSendOutcome

  // Quick approvals (null when not blocked or backend refuses unverified guesses)
  readonly approval: ComputedRef<TerminalApprovalState | null>
  approve(option: TerminalApprovalOption): void | Promise<void>
}
