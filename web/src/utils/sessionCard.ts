import type { CoreSession, CoreSpaceInfo, Pane, TodoBinding } from '../api/types'
import {
  bucket,
  cwdBase,
  displayAgent,
  paneKind,
  paneTitle,
  shellLabel,
  workspaceLabel,
} from '../stores/connection'
import {
  coreAgentStateMeta,
  coreCwdBase,
  coreSessionAgentName,
  coreSessionKind,
  coreSessionTitle,
  coreSpaceKeyForInfo,
  coreSpaceKeyForSession,
} from '../stores/coreSessions'

export interface SessionCardItem {
  /** Globally unique session or pane identifier */
  id: string
  /** Visible pane/terminal identifier (e.g. 'w17:p1', 't2') — always visible on Line 1 */
  paneId: string
  /** Backend family identifier ('tui' | 'core' | future backends) */
  backend: string
  /** Uppercase backend badge shown on Line 2 ('TUI' | 'CORE' | ...) */
  backendLabel: string
  /** Unified kind driving icon & kind styling */
  kind: 'agent' | 'shell'
  /** Canonical agent identifier for AgentIcon */
  agentName: string
  /** Kind label shown on Line 2 (agent short name or 'shell') */
  kindLabel: string
  /** Line 1 primary title */
  title: string
  /** Line 2 secondary status (normalized lowercase) or running shell program label */
  statusLabel: string
  /** Status tone class driving left rail & status accent */
  tone: string
  /** Line 3 workspace / space / project directory */
  location: string
  /** Line 3 git branch (without leading ⎇) */
  branch: string
  /** Line 3 remote host/machine (empty when local) */
  host: string
  /** Activity timestamp (epoch seconds) */
  lastActive?: number
}

function tuiCardStatusLabel(pane: Pane, kind: 'agent' | 'shell'): string {
  if (kind === 'shell') return shellLabel(pane)
  const raw = (pane.status || '').trim().toLowerCase()
  return raw && raw !== 'unknown' ? raw : 'idle'
}

function coreCardStatusLabel(session: CoreSession, kind: 'agent' | 'shell'): string {
  if (session.terminal_state === 'finished' || session.agent_state === 'finished') {
    const detail =
      session.exit_code !== undefined && session.exit_code !== null
        ? ` (${session.exit_code})`
        : session.reason
          ? ` (${session.reason})`
          : ''
    return `finished${detail}`
  }
  if (kind === 'shell') {
    return (session.foreground_name || '').trim()
  }
  switch (session.agent_state) {
    case 'blocked': {
      const kindSuffix = session.raw_status?.kind
        ? ` · ${session.raw_status.kind.trim().toLowerCase()}`
        : ''
      return `blocked${kindSuffix}`
    }
    case 'working':
      return 'working'
    case 'done':
      return 'done'
    case 'error':
      return 'error'
    case 'idle':
    case 'no_agent':
    default:
      return 'idle'
  }
}

/** Projects a Herdr TUI pane into the unified 3-line SessionCard model. */
export function tuiPaneToCard(
  pane: Pane,
  opts: { hideWorkspace?: boolean; hideBranch?: boolean } = {},
): SessionCardItem {
  const kind = paneKind(pane)
  const agent = displayAgent(pane)
  const title = paneTitle(pane)
  const tone = bucket(pane.status)
  const statusLabel = tuiCardStatusLabel(pane, kind)
  const location = opts.hideWorkspace
    ? (cwdBase(pane) || '')
    : (workspaceLabel(pane) || cwdBase(pane) || '')

  return {
    id: pane.pane_id,
    paneId: pane.pane_id,
    backend: 'tui',
    backendLabel: 'TUI',
    kind,
    agentName: agent,
    kindLabel: kind === 'shell' ? 'shell' : (agent || 'agent'),
    title,
    statusLabel,
    tone,
    location,
    branch: opts.hideBranch ? '' : (pane.branch || ''),
    host: pane.host && pane.host !== 'local' ? pane.host : '',
    lastActive: pane.last_active,
  }
}

export { coreSpaceKeyForInfo, coreSpaceKeyForSession }

/** Best available activity timestamp for a Core session in epoch milliseconds. */
export function coreSessionActivityMs(session: CoreSession): number {
  return Math.max(session.status_ms || 0, session.created_ms || 0)
}

/** Consistent TodoBinding for a Core session (shared by CoreSessionView, TodoManager, and App). */
export function coreSessionTodoBinding(session: CoreSession | null | undefined): TodoBinding {
  const label = session?.space_label || (session ? coreCwdBase(session) : '') || session?.native_address || 'default'
  return {
    host: session?.file_host || session?.machine_id || 'local',
    workspace_id: session?.space_id || (session?.cwd ? `core:${session.cwd}` : session?.session_id || 'default'),
    workspace_label: label,
  }
}

/** Consistent TodoBinding for a declared Core SpaceInfo. */
export function coreSpaceTodoBinding(space: CoreSpaceInfo, sessions?: CoreSession[]): TodoBinding {
  const matched = sessions?.find(
    (s) =>
      s.instance_id === space.instance_id &&
      (s.machine_id || 'local') === (space.machine_id || 'local') &&
      s.space_id === space.id &&
      s.file_host,
  )
  return {
    host: matched?.file_host || space.machine_id || 'local',
    workspace_id: space.id,
    workspace_label: space.label || space.id,
  }
}

/** Projects a herdr-core session into the unified 3-line SessionCard model. */
export function coreSessionToCard(
  session: CoreSession,
  opts: { hideSpace?: boolean; hideBranch?: boolean } = {},
): SessionCardItem {
  const kind = coreSessionKind(session)
  const agent = coreSessionAgentName(session)
  const title = coreSessionTitle(session)
  const stateMeta = coreAgentStateMeta(session)
  const statusLabel = coreCardStatusLabel(session, kind)
  const location = opts.hideSpace
    ? (coreCwdBase(session) || session.cwd || '')
    : (session.space_label || coreCwdBase(session) || session.cwd || '')
  const tsMs = coreSessionActivityMs(session)

  return {
    id: session.session_id,
    paneId: session.native_address || session.session_id,
    backend: 'core',
    backendLabel: 'CORE',
    kind,
    agentName: agent,
    kindLabel: kind === 'shell' ? 'shell' : (agent || 'agent'),
    title,
    statusLabel,
    tone: stateMeta.tone,
    location,
    branch: opts.hideBranch ? '' : (session.branch || ''),
    host: session.machine_id && session.machine_id !== 'local' ? session.machine_id : '',
    lastActive: tsMs ? Math.floor(tsMs / 1000) : undefined,
  }
}
