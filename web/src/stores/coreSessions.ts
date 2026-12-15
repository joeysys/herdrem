import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { ws } from '../api/ws'
import { safeStorage } from '../utils/storage'
import { uid } from '../utils/id'
import { operationFields } from '../utils/session'
import { bytesToBase64 } from '../utils/vtEmulator'
import { normalizeAgentName } from '../utils/agentName'
import type {
  CoreApprovalPrompt,
  CoreAttachClosed,
  CoreAttachData,
  CoreAttachMode,
  CoreAttachOpened,
  CoreAttachResize,
  CoreSession,
  CoreSessionAck,
  CoreSessionContent,
  CoreSessionDetail,
  CoreSessionRunReq,
  CoreSessionsSnapshot,
  CoreSessionStarted,
  CoreSourceStatus,
  CoreSpaceInfo,
  ErrorMsg,
} from '../api/types'
import type { TerminalFillKind, TerminalSendResult } from '../types/terminalTransport'

export type CoreViewMode = 'observe' | 'interactive' | 'text'

export interface CoreUncommittedSummary {
  dirtyKeys: Set<string>
  count: number
  complete: boolean
  canEnable: boolean
  mode: 'exact' | 'partial' | 'unavailable'
  display: string
}

/** Stable space grouping key for a Core session (scoped by instance + machine). */
export function coreSpaceKeyForSession(s: CoreSession): string {
  const instanceId = s.instance_id || 'local'
  const machineId = s.machine_id || 'local'
  if (s.space_id || s.space_label) {
    return JSON.stringify(['space', instanceId, machineId, s.space_id || s.space_label || ''])
  }
  return JSON.stringify(['dir', instanceId, machineId, s.cwd || ''])
}

/** Stable space grouping key for a declared Core SpaceInfo. */
export function coreSpaceKeyForInfo(sp: { instance_id?: string; machine_id?: string; id: string }): string {
  return JSON.stringify(['space', sp.instance_id || 'local', sp.machine_id || 'local', sp.id])
}

type PendingCoreRequest = { sessionId: string; scope: string; epoch: number }

export interface CoreAttachSessionState {
  status: 'opening' | 'open' | 'closed' | 'error'
  attachId: string
  sessionId: string
  mode: CoreAttachMode
  cols: number
  rows: number
  resizeNotifications: boolean
  automaticInput: boolean
  closeReason?: string
  exitCode?: number | null
  error?: string
}

export type CoreAttachStreamEvent =
  | { kind: 'opened'; msg: CoreAttachOpened }
  | { kind: 'resize'; msg: CoreAttachResize }
  | { kind: 'data'; msg: CoreAttachData }
  | { kind: 'closed'; msg: CoreAttachClosed }

export interface CoreContentCacheEntry {
  text: string
  how: string
  complete: boolean
  why?: string
  ts: number
}

const CORE_CACHE_KEY = 'herdrem_core_term_cache'
const CORE_LIST_CACHE_KEY = 'herdrem_core_list_cache'
const CORE_VIEW_MODE_KEY = 'herdrem_core_view_mode'
const MAX_CACHE_ENTRIES = 20
const MAX_CACHE_TEXT = 200_000
const MAX_LIST_CACHE_RELAYS = 10

interface CoreListCacheEntry {
  sessions: CoreSession[]
  spaces: CoreSpaceInfo[]
  ts: number
}

/** Normalizes a relay WS URL into a stable storage/scope key. */
export function normalizeRelayScope(url: string): string {
  return (url || 'default').replace(/\/ws$/i, '').replace(/\/+$/, '') || 'default'
}

function sanitizeCoreSessionForCache(s: CoreSession): CoreSession {
  // Drop ephemeral git dirty state so a cold-loaded cache never lies before a live snapshot.
  if (s.git_state === undefined) return s
  const { git_state: _omit, ...rest } = s
  return rest
}

function loadCoreListCacheMap(): Record<string, CoreListCacheEntry> {
  try {
    const raw = safeStorage.getItem(CORE_LIST_CACHE_KEY)
    if (!raw) return {}
    const parsed = JSON.parse(raw) as Record<string, CoreListCacheEntry>
    return parsed && typeof parsed === 'object' ? parsed : {}
  } catch {
    return {}
  }
}

function writeCoreListCacheMap(map: Record<string, CoreListCacheEntry>) {
  try {
    const entries = Object.entries(map)
      .sort((a, b) => (b[1]?.ts || 0) - (a[1]?.ts || 0))
      .slice(0, MAX_LIST_CACHE_RELAYS)
    if (entries.length === 0) {
      safeStorage.removeItem(CORE_LIST_CACHE_KEY)
      return
    }
    safeStorage.setItem(CORE_LIST_CACHE_KEY, JSON.stringify(Object.fromEntries(entries)))
  } catch {
    /* ignore quota errors */
  }
}

function loadCoreListCacheEntry(scope: string): CoreListCacheEntry | null {
  const ent = loadCoreListCacheMap()[scope]
  if (!ent || (!Array.isArray(ent.sessions) && !Array.isArray(ent.spaces))) return null
  return {
    sessions: Array.isArray(ent.sessions) ? ent.sessions : [],
    spaces: Array.isArray(ent.spaces) ? ent.spaces : [],
    ts: ent.ts || 0,
  }
}

function saveCoreListCacheEntry(scope: string, list: CoreSession[], spList: CoreSpaceInfo[]) {
  const map = loadCoreListCacheMap()
  if (list.length === 0 && spList.length === 0) {
    if (scope in map) {
      delete map[scope]
      writeCoreListCacheMap(map)
    }
    return
  }
  map[scope] = {
    sessions: list.map(sanitizeCoreSessionForCache),
    spaces: spList,
    ts: Date.now(),
  }
  writeCoreListCacheMap(map)
}

function removeCoreListCacheEntry(scope: string) {
  const map = loadCoreListCacheMap()
  if (scope in map) {
    delete map[scope]
    writeCoreListCacheMap(map)
  }
}

const KNOWN_CORE_AGENTS = new Set([
  'agy', 'antigravity', 'antigravity-cli', 'claude', 'claude-code', 'codex', 'openai-codex',
  'cursor', 'cursor-agent', 'devin', 'gemini', 'gemini-cli', 'pi', 'opencode', 'cline', 'omp',
  'copilot', 'github-copilot', 'kimi', 'kiro', 'kiro-cli', 'droid', 'amp', 'grok', 'hermes',
  'kilo', 'qodercli', 'qwen', 'letta', 'maki', 'muse',
])

function normalizedExeBase(raw: string | undefined): string {
  if (!raw) return ''
  const base = raw.trim().replace(/\\/g, '/').split('/').pop() || ''
  return base.toLowerCase().replace(/\.exe$/, '')
}

function detectCoreAgentExe(s: CoreSession): string {
  const fg = normalizedExeBase(s.foreground_name)
  if (fg && KNOWN_CORE_AGENTS.has(fg)) return fg
  const argv0 = normalizedExeBase(s.argv?.[0])
  if (argv0 && KNOWN_CORE_AGENTS.has(argv0)) return argv0
  return ''
}

/** Loads the user's preferred live Core terminal view mode (defaults to colored Observe). */
export function loadCoreViewMode(): CoreViewMode {
  const saved = safeStorage.getItem(CORE_VIEW_MODE_KEY)
  if (saved === 'observe' || saved === 'interactive' || saved === 'text') return saved
  return 'observe'
}

export function saveCoreViewMode(mode: CoreViewMode): void {
  safeStorage.setItem(CORE_VIEW_MODE_KEY, mode)
}

/** Returns the canonical agent identifier for a Core session, or '' for plain shells. */
export function coreSessionAgentName(s: CoreSession | null | undefined): string {
  if (!s) return ''
  const app = normalizeAgentName(s.raw_status?.app)
  if (app) return app
  if (s.agent_state === 'recovered_shell') return ''
  return normalizeAgentName(detectCoreAgentExe(s))
}

/**
 * Classifies whether a Core session is currently running an agent or a plain shell.
 * Tracks live transitions as a user enters or exits an agent inside a shell terminal.
 */
export function coreSessionKind(s: CoreSession | null | undefined): 'agent' | 'shell' {
  if (!s) return 'shell'
  if (s.terminal_state === 'finished' || s.agent_state === 'finished') {
    return s.raw_status?.app || s.reported || detectCoreAgentExe(s) ? 'agent' : 'shell'
  }
  if (s.agent_state === 'recovered_shell') return 'shell'
  if (s.agent_state === 'no_agent') {
    return s.raw_status?.app || detectCoreAgentExe(s) ? 'agent' : 'shell'
  }
  return 'agent'
}

export function coreSessionTitle(s: CoreSession): string {
  if (s.title && s.title.trim()) return s.title.trim()
  if (s.name && s.name.trim()) return s.name.trim()
  if (s.raw_status?.title && s.raw_status.title.trim()) return s.raw_status.title.trim()
  if (s.cwd) {
    const base = s.cwd.replace(/\/+$/, '').split('/').pop()
    if (base) return base
  }
  return s.native_address || s.session_id
}

/** Status bucket used by the shared status filter chips: done/blocked/working/idle (plus exited for dead Core terminals). */
export function coreSessionBucket(s: CoreSession): string {
  if (s.terminal_state === 'finished') return 'exited'
  return ['blocked', 'working', 'done'].includes(s.agent_state) ? s.agent_state : 'idle'
}

export function coreCwdBase(s: CoreSession): string {
  if (!s.cwd) return ''
  return s.cwd.replace(/\/+$/, '').split('/').pop() || s.cwd
}

export function coreAgentStateMeta(s: CoreSession): { label: string; tone: string } {
  if (s.terminal_state === 'finished' || s.agent_state === 'finished') {
    const code = s.exit_code !== undefined && s.exit_code !== null ? ` (${s.exit_code})` : s.reason ? ` (${s.reason})` : ''
    return { label: `exited${code}`, tone: 'exited' }
  }
  switch (s.agent_state) {
    case 'blocked': {
      const kind = s.raw_status?.kind ? ` · ${s.raw_status.kind.trim().toLowerCase()}` : ''
      return { label: `blocked${kind}`, tone: 'blocked' }
    }
    case 'working':
      return { label: 'working', tone: 'working' }
    case 'done':
      return { label: 'done', tone: 'done' }
    case 'error':
      return { label: 'error', tone: 'error' }
    case 'recovered_shell':
      return { label: 'shell', tone: 'recovered' }
    case 'no_agent':
      return { label: 'shell', tone: 'shell' }
    case 'idle':
    default:
      return { label: 'idle', tone: 'idle' }
  }
}

/** Reports whether a Core session can be acknowledged from `done` to `idle`. */
export function canMarkCoreSessionRead(s: CoreSession | null | undefined, hasFeature: boolean): boolean {
  if (!hasFeature || !s) return false
  return s.terminal_state !== 'finished' && s.agent_state === 'done'
}

/**
 * Normalizes plain text returned by Core `terminal.read` for comfortable
 * viewport-wrapped reading. Full-screen `stitched` output is left verbatim
 * because it may be partial or grid-formatted.
 */
export function formatCorePlainText(text: string, how: string): string {
  if (!text) return ''
  const normalized = text.replace(/\r\n/g, '\n')
  if (how === 'stitched') return normalized
  return normalized
}

export const useCoreSessionsStore = defineStore('coreSessions', () => {
  const relayScope = ref('default')
  let connEpoch = 0
  let lastSnapshotRev = 0

  const sessions = ref<CoreSession[]>([])
  const hasSnapshot = ref(false)
  const sources = ref<CoreSourceStatus[]>([])
  const spaces = ref<CoreSpaceInfo[]>([])
  const activeSessionId = ref('')
  const loading = ref(false)

  // Keyed by `${relayScope}::${sessionId}` so switching relays never leaks
  // cached terminal text or unsent drafts across relays sharing `core:local:local:t1`.
  const drafts = ref<Record<string, string>>({})
  const fillSignal = ref<{ sessionId: string; text: string; ts: number; kind: TerminalFillKind } | null>(null)
  const contentCache = ref<Record<string, CoreContentCacheEntry>>(loadCache())

  // Request-bound send state: maps sessionId -> in-flight core_session_send request_id.
  // Key presses (`core_session_keys`) never touch or unlock this map.
  const activeSendReqBySession = ref<Record<string, string>>({})
  const sendNoteBySession = ref<Record<string, string>>({})
  const runNote = ref('')
  // Server-verified approval prompts keyed by `${relayScope}::${sessionId}`.
  const approvals = ref<Record<string, CoreApprovalPrompt>>({})
  const activeApproveReqBySession = ref<Record<string, string>>({})
  const approvalNoteBySession = ref<Record<string, string>>({})
  // Active framed terminal.attach state keyed by sessionId.
  const attachBySession = ref<Record<string, CoreAttachSessionState>>({})

  const pendingSendByReqId = new Map<string, { sessionId: string; text: string; scope: string; epoch: number }>()
  const pendingReadByReqId = new Map<string, PendingCoreRequest>()
  const pendingKeysByReqId = new Map<string, PendingCoreRequest>()
  const pendingApproveByReqId = new Map<string, { sessionId: string; promptId: string; scope: string; epoch: number }>()
  const pendingAttachOpenByReqId = new Map<string, { sessionId: string; mode: CoreAttachMode; cols: number; rows: number; scope: string; epoch: number }>()
  const activeAttachOpenReqBySession = new Map<string, string>()
  const pendingAttachInputByReqId = new Map<string, { sessionId: string; kind: 'prefill' | 'secret' | 'raw'; text?: string; scope: string; epoch: number }>()
  const sendWaiters = new Map<string, (res: TerminalSendResult) => void>()
  const spaceOpWaiters = new Map<string, (res: { ok: boolean; error?: string; spaceId?: string }) => void>()
  const attachListeners = new Map<string, Set<(ev: CoreAttachStreamEvent) => void>>()

  function resolveSpaceOp(reqId: string | undefined, result: { ok: boolean; error?: string; spaceId?: string }) {
    if (!reqId) return
    const fn = spaceOpWaiters.get(reqId)
    if (!fn) return
    spaceOpWaiters.delete(reqId)
    fn(result)
  }

  function resolveSendWaiter(reqId: string | undefined, result: TerminalSendResult) {
    if (!reqId) return
    const fn = sendWaiters.get(reqId)
    if (!fn) return
    sendWaiters.delete(reqId)
    fn(result)
  }

  function scopedKey(sessionId: string, scope = relayScope.value): string {
    return `${scope}::${sessionId}`
  }

  // Post-send reads are delayed briefly so the remote terminal can process
  // input; the delay is scoped to the session/epoch that scheduled it.
  let delayedRead: ReturnType<typeof setTimeout> | undefined
  function cancelDelayedRead() {
    clearTimeout(delayedRead)
    delayedRead = undefined
  }
  function scheduleRead(sessionId: string) {
    if (sessionId !== activeSessionId.value) return
    cancelDelayedRead()
    const epoch = connEpoch
    const scope = relayScope.value
    delayedRead = setTimeout(() => {
      delayedRead = undefined
      if (epoch === connEpoch && scope === relayScope.value && sessionId === activeSessionId.value) {
        requestRead(sessionId)
      }
    }, 350)
  }

  // Uncorrelated errors (no request_id) may only be attributed when exactly
  // one request of that op is pending for the current session/epoch/scope.
  function errorRequestID<T extends PendingCoreRequest>(
    id: string | undefined,
    pending: Map<string, T>,
  ): string | undefined {
    if (id || pending.size !== 1) return id
    const [candidate, record] = pending.entries().next().value!
    return record.epoch === connEpoch && record.scope === relayScope.value &&
      record.sessionId === activeSessionId.value
      ? candidate
      : undefined
  }

  function loadCache(): Record<string, CoreContentCacheEntry> {
    try {
      const raw = safeStorage.getItem(CORE_CACHE_KEY)
      if (raw) return JSON.parse(raw)
    } catch {
      /* ignore corrupt cache */
    }
    return {}
  }

  function saveCache() {
    try {
      const entries = Object.entries(contentCache.value)
        .sort((a, b) => b[1].ts - a[1].ts)
        .slice(0, MAX_CACHE_ENTRIES)
      const trimmed = Object.fromEntries(
        entries.map(([k, v]) => [
          k,
          { ...v, text: v.text.length > MAX_CACHE_TEXT ? v.text.slice(-MAX_CACHE_TEXT) : v.text },
        ]),
      )
      safeStorage.setItem(CORE_CACHE_KEY, JSON.stringify(trimmed))
    } catch {
      /* quota exceeded */
    }
  }

  const activeSession = computed<CoreSession | null>(
    () => sessions.value.find((s) => s.session_id === activeSessionId.value) || null,
  )

  function getContent(sessionId: string): CoreContentCacheEntry | null {
    if (!sessionId) return null
    return contentCache.value[scopedKey(sessionId)] || null
  }

  const activeContent = computed<CoreContentCacheEntry | null>(() => getContent(activeSessionId.value))

  const degradedSources = computed<CoreSourceStatus[]>(() =>
    sources.value.filter((src) => src.health === 'offline' || src.health === 'incompatible'),
  )

  const liveCount = computed(() => sessions.value.filter((s) => s.terminal_state !== 'finished').length)
  const blockedCount = computed(
    () => sessions.value.filter((s) => s.terminal_state !== 'finished' && s.agent_state === 'blocked').length,
  )

  const uncommittedSummary = computed<CoreUncommittedSummary>(() => {
    if (!hasSnapshot.value || sources.value.length === 0) {
      return {
        dirtyKeys: new Set<string>(),
        count: 0,
        complete: false,
        canEnable: false,
        mode: 'unavailable',
        display: '—',
      }
    }
    const sourceReady = new Map<string, boolean>()
    for (const src of sources.value) {
      sourceReady.set(src.instance_id || 'local', src.health === 'ready')
    }
    let complete = sources.value.every((src) => src.health === 'ready')

    // Group sessions by their Core Space key so multiple terminals in the same
    // space count once (matching TUI workspace-level uncommitted aggregation).
    const groups = new Map<string, { instanceId: string; sessions: CoreSession[] }>()
    for (const s of sessions.value) {
      const key = coreSpaceKeyForSession(s)
      const instanceId = s.instance_id || 'local'
      let g = groups.get(key)
      if (!g) {
        g = { instanceId, sessions: [] }
        groups.set(key, g)
      }
      g.sessions.push(s)
    }

    const dirtyKeys = new Set<string>()
    for (const [key, group] of groups) {
      if (!sourceReady.get(group.instanceId)) {
        complete = false
        continue
      }
      let hasDirty = false
      let hasUnknown = false
      for (const s of group.sessions) {
        if (s.git_state === 'dirty') {
          hasDirty = true
          break
        }
        if (s.git_state !== 'clean' && s.git_state !== 'non_git') {
          hasUnknown = true
        }
      }
      if (hasDirty) {
        dirtyKeys.add(key)
      } else if (hasUnknown) {
        complete = false
      }
    }

    const count = dirtyKeys.size
    if (complete) {
      return {
        dirtyKeys,
        count,
        complete: true,
        canEnable: true,
        mode: 'exact',
        display: String(count),
      }
    }
    if (count > 0) {
      return {
        dirtyKeys,
        count,
        complete: false,
        canEnable: true,
        mode: 'partial',
        display: `${count}+`,
      }
    }
    return {
      dirtyKeys,
      count: 0,
      complete: false,
      canEnable: false,
      mode: 'unavailable',
      display: '—',
    }
  })

  function getDraft(sessionId: string): string {
    if (!sessionId) return ''
    return drafts.value[scopedKey(sessionId)] || ''
  }

  function setDraft(sessionId: string, text: string) {
    if (!sessionId) return
    drafts.value = { ...drafts.value, [scopedKey(sessionId)]: text }
  }

  function isSending(sessionId: string): boolean {
    return Boolean(activeSendReqBySession.value[sessionId])
  }

  /**
   * Appends a file path to a live session's local draft (for "fill into
   * terminal" actions in the file browser/preview). Never touches TUI panes.
   */
  function fillDraftPath(sessionId: string, path: string): boolean {
    if (!sessionId || !path) return false
    const s = sessions.value.find((x) => x.session_id === sessionId)
    if (!s || s.terminal_state === 'finished' || !s.capabilities.send) return false
    const existing = getDraft(sessionId)
    const next = existing && !/\s$/.test(existing) ? `${existing} ${path}` : `${existing}${path}`
    setDraft(sessionId, next)
    return true
  }

  function requestFill(sessionId: string, text: string, kind: TerminalFillKind = 'append') {
    if (!sessionId) return
    fillSignal.value = { sessionId, text, ts: Date.now(), kind }
  }

  function sendNote(sessionId: string): string {
    return sendNoteBySession.value[sessionId] || ''
  }

  function setSendNote(sessionId: string, note: string) {
    sendNoteBySession.value = { ...sendNoteBySession.value, [sessionId]: note }
  }

  function clearSendNote(sessionId: string) {
    if (!sessionId || !sendNoteBySession.value[sessionId]) return
    setSendNote(sessionId, '')
  }

  function getApproval(sessionId: string): CoreApprovalPrompt | null {
    if (!sessionId) return null
    return approvals.value[scopedKey(sessionId)] || null
  }

  function isApproving(sessionId: string): boolean {
    return Boolean(activeApproveReqBySession.value[sessionId])
  }

  function approvalNote(sessionId: string): string {
    return approvalNoteBySession.value[sessionId] || ''
  }

  function setApprovalNote(sessionId: string, note: string) {
    approvalNoteBySession.value = { ...approvalNoteBySession.value, [sessionId]: note }
  }

  function clearApproval(sessionId: string) {
    const key = scopedKey(sessionId)
    if (approvals.value[key]) {
      const next = { ...approvals.value }
      delete next[key]
      approvals.value = next
    }
  }

  function getAttach(sessionId: string): CoreAttachSessionState | null {
    if (!sessionId) return null
    return attachBySession.value[sessionId] || null
  }

  function emitAttachEvent(sessionId: string, ev: CoreAttachStreamEvent) {
    const set = attachListeners.get(sessionId)
    if (!set) return
    for (const fn of set) fn(ev)
  }

  function onAttachEvent(sessionId: string, fn: (ev: CoreAttachStreamEvent) => void): () => void {
    let set = attachListeners.get(sessionId)
    if (!set) {
      set = new Set()
      attachListeners.set(sessionId, set)
    }
    set.add(fn)
    return () => {
      const cur = attachListeners.get(sessionId)
      if (!cur) return
      cur.delete(fn)
      if (cur.size === 0) attachListeners.delete(sessionId)
    }
  }

  function setRelayScope(url: string) {
    const normalized = normalizeRelayScope(url)
    if (normalized !== relayScope.value) {
      relayScope.value = normalized
    }
    reset()
    // Hydrate last known Core sessions & spaces for this relay so offline or
    // weak-network startups can browse cards and open cached terminal logs.
    const cached = loadCoreListCacheEntry(normalized)
    if (cached) {
      sessions.value = cached.sessions
      spaces.value = cached.spaces
    }
  }

  function applySnapshot(msg: CoreSessionsSnapshot) {
    if (msg.req_id) {
      resolveSpaceOp(msg.req_id, { ok: true, spaceId: msg.created_space_id })
    }
    if (msg.rev !== undefined) {
      if (msg.rev < lastSnapshotRev) return
      lastSnapshotRev = msg.rev
    }
    sessions.value = msg.sessions || []
    sources.value = msg.sources || []
    spaces.value = msg.spaces || []
    hasSnapshot.value = true
    saveCoreListCacheEntry(relayScope.value, sessions.value, spaces.value)
    // Drop cached approval prompts for any session that is no longer live+blocked
    // or whose turn moved forward.
    const liveBlocked = new Map<string, number>()
    for (const s of sessions.value) {
      if (s.terminal_state !== 'finished' && s.agent_state === 'blocked') {
        liveBlocked.set(scopedKey(s.session_id), s.turn)
      }
    }
    let changed = false
    const nextApprovals = { ...approvals.value }
    for (const [k, ap] of Object.entries(nextApprovals)) {
      if (!k.startsWith(`${relayScope.value}::`)) continue
      const turn = liveBlocked.get(k)
      if (turn === undefined || turn !== ap.turn) {
        delete nextApprovals[k]
        changed = true
      }
    }
    if (changed) approvals.value = nextApprovals
  }

  function applyDetail(msg: CoreSessionDetail) {
    // An authoritative snapshot at or above msg.rev already established both
    // presence and latest state for this connection/boot generation.
    if (msg.rev !== undefined && lastSnapshotRev > 0 && msg.rev <= lastSnapshotRev) {
      return
    }
    const idx = sessions.value.findIndex((s) => s.session_id === msg.session.session_id)
    if (idx >= 0) {
      const next = sessions.value.slice()
      next[idx] = msg.session
      sessions.value = next
    } else if (lastSnapshotRev === 0 || (msg.rev !== undefined && msg.rev > lastSnapshotRev)) {
      sessions.value = [msg.session, ...sessions.value]
    }
  }

  function applyStarted(msg: CoreSessionStarted) {
    runNote.value = msg.note || ''
    // Never overwrite or resurrect a session against an equal/newer snapshot.
    if (msg.rev !== undefined && lastSnapshotRev > 0 && msg.rev <= lastSnapshotRev) {
      return
    }
    const idx = sessions.value.findIndex((s) => s.session_id === msg.session.session_id)
    if (idx >= 0) {
      const next = sessions.value.slice()
      next[idx] = msg.session
      sessions.value = next
    } else {
      sessions.value = [msg.session, ...sessions.value]
    }
  }

  function applyContent(msg: CoreSessionContent) {
    if (msg.req_id) {
      const pending = pendingReadByReqId.get(msg.req_id)
      // Drop any request-scoped read reply whose req_id is unknown (e.g. cleared
      // on relay switch or disconnect), belongs to a prior epoch/scope, or was
      // issued for a different session.
      if (!pending || pending.epoch !== connEpoch || pending.scope !== relayScope.value ||
        pending.sessionId !== msg.session_id) {
        pendingReadByReqId.delete(msg.req_id)
        return
      }
      pendingReadByReqId.delete(msg.req_id)
    }
    contentCache.value = {
      ...contentCache.value,
      [scopedKey(msg.session_id)]: {
        text: msg.text || '',
        how: msg.how || 'history',
        complete: msg.complete,
        why: msg.why,
        ts: Date.now(),
      },
    }
    if (msg.approval && msg.approval.prompt_id && msg.approval.options?.length) {
      approvals.value = {
        ...approvals.value,
        [scopedKey(msg.session_id)]: msg.approval,
      }
    } else {
      clearApproval(msg.session_id)
    }
    if (msg.session_id === activeSessionId.value) {
      loading.value = false
    }
    saveCache()
  }

  function applyAck(msg: CoreSessionAck) {
    const sid = msg.session_id
    if (msg.op === 'core_session_send') {
      if (!msg.request_id) return
      const pending = pendingSendByReqId.get(msg.request_id)
      if (!pending) return
      pendingSendByReqId.delete(msg.request_id)
      if (pending.epoch !== connEpoch || pending.scope !== relayScope.value) return

      // Release text send lock ONLY when this ack matches the active send request.
      if (activeSendReqBySession.value[pending.sessionId] === msg.request_id) {
        const nextActive = { ...activeSendReqBySession.value }
        delete nextActive[pending.sessionId]
        activeSendReqBySession.value = nextActive
        setSendNote(pending.sessionId, '')
      }
      if (getDraft(pending.sessionId) === pending.text) {
        setDraft(pending.sessionId, '')
      }
      resolveSendWaiter(msg.request_id, { ok: true })
      scheduleRead(pending.sessionId)
      return
    }

    if (msg.op === 'core_session_approve') {
      if (!msg.request_id) return
      const pending = pendingApproveByReqId.get(msg.request_id)
      if (!pending) return
      pendingApproveByReqId.delete(msg.request_id)
      if (pending.epoch !== connEpoch || pending.scope !== relayScope.value) return
      if (activeApproveReqBySession.value[pending.sessionId] === msg.request_id) {
        const nextActive = { ...activeApproveReqBySession.value }
        delete nextActive[pending.sessionId]
        activeApproveReqBySession.value = nextActive
      }
      clearApproval(pending.sessionId)
      setApprovalNote(pending.sessionId, '')
      scheduleRead(pending.sessionId)
      return
    }

    if (msg.op === 'core_attach_input') {
      if (!msg.request_id) return
      const pending = pendingAttachInputByReqId.get(msg.request_id)
      if (!pending) return
      pendingAttachInputByReqId.delete(msg.request_id)
      if (pending.epoch !== connEpoch || pending.scope !== relayScope.value) return
      if (pending.kind === 'prefill') {
        if (pending.text !== undefined && getDraft(pending.sessionId) === pending.text) {
          setDraft(pending.sessionId, '')
        }
        setSendNote(pending.sessionId, '')
        resolveSendWaiter(msg.request_id, { ok: true })
      } else if (pending.kind === 'secret') {
        setSendNote(pending.sessionId, '')
        resolveSendWaiter(msg.request_id, { ok: true })
      }
      return
    }

    // Key acknowledgements (`core_session_keys`) never release a pending text send lock.
    if (msg.op === 'core_session_keys' && msg.request_id) {
      const pending = pendingKeysByReqId.get(msg.request_id)
      if (!pending) return
      pendingKeysByReqId.delete(msg.request_id)
      if (pending.epoch !== connEpoch || pending.scope !== relayScope.value) return
      scheduleRead(pending.sessionId)
      return
    }
    if (sid && sid === activeSessionId.value) {
      scheduleRead(sid)
    }
  }

  function applyAttachOpened(msg: CoreAttachOpened) {
    if (msg.req_id) {
      const pending = pendingAttachOpenByReqId.get(msg.req_id)
      pendingAttachOpenByReqId.delete(msg.req_id)
      const isCurrent = Boolean(
        pending &&
        pending.epoch === connEpoch &&
        pending.scope === relayScope.value &&
        pending.sessionId === msg.session_id &&
        activeAttachOpenReqBySession.get(msg.session_id) === msg.req_id,
      )
      if (!isCurrent) {
        // Stale, cancelled, or superseded open reply: close the orphaned stream cleanly.
        ws.send({ type: 'core_attach_close', attach_id: msg.attach_id })
        return
      }
      activeAttachOpenReqBySession.delete(msg.session_id)
    } else {
      const cur = attachBySession.value[msg.session_id]
      if (!cur || cur.status !== 'opening') {
        ws.send({ type: 'core_attach_close', attach_id: msg.attach_id })
        return
      }
      activeAttachOpenReqBySession.delete(msg.session_id)
    }
    attachBySession.value = {
      ...attachBySession.value,
      [msg.session_id]: {
        status: 'open',
        attachId: msg.attach_id,
        sessionId: msg.session_id,
        mode: msg.mode,
        cols: msg.cols,
        rows: msg.rows,
        resizeNotifications: msg.resize_notifications,
        automaticInput: msg.automatic_input,
      },
    }
    emitAttachEvent(msg.session_id, { kind: 'opened', msg })
  }

  function applyAttachResize(msg: CoreAttachResize) {
    const cur = attachBySession.value[msg.session_id]
    if (!cur || cur.status !== 'open' || cur.attachId !== msg.attach_id) return
    attachBySession.value = {
      ...attachBySession.value,
      [msg.session_id]: { ...cur, cols: msg.cols, rows: msg.rows },
    }
    emitAttachEvent(msg.session_id, { kind: 'resize', msg })
  }

  function applyAttachData(msg: CoreAttachData) {
    const cur = attachBySession.value[msg.session_id]
    if (!cur || cur.status !== 'open' || cur.attachId !== msg.attach_id) return
    emitAttachEvent(msg.session_id, { kind: 'data', msg })
  }

  function applyAttachClosed(msg: CoreAttachClosed) {
    const cur = attachBySession.value[msg.session_id]
    if (!cur || cur.status !== 'open' || !cur.attachId || cur.attachId !== msg.attach_id) return
    attachBySession.value = {
      ...attachBySession.value,
      [msg.session_id]: {
        ...cur,
        status: 'closed',
        closeReason: msg.reason,
        exitCode: msg.exit_code,
        error: msg.detail || undefined,
      },
    }
    emitAttachEvent(msg.session_id, { kind: 'closed', msg })
  }

  function applyError(msg: ErrorMsg) {
    if (
      msg.req_id &&
      (msg.op.startsWith('core_space_') || msg.op === 'core_session_move_space' || msg.op === 'core_session_remove')
    ) {
      resolveSpaceOp(msg.req_id, { ok: false, error: msg.message || 'Core operation failed.' })
      return
    }
    if (msg.op === 'core_session_send') {
      const reqId = errorRequestID(msg.request_id, pendingSendByReqId)
      if (!reqId) return
      const pending = pendingSendByReqId.get(reqId)
      if (!pending) return
      pendingSendByReqId.delete(reqId)
      if (pending.epoch !== connEpoch || pending.scope !== relayScope.value) return

      if (activeSendReqBySession.value[pending.sessionId] === reqId) {
        const nextActive = { ...activeSendReqBySession.value }
        delete nextActive[pending.sessionId]
        activeSendReqBySession.value = nextActive
      }
      if (msg.key === 'uncertain') {
        const message = 'Send unconfirmed: the request timed out. No automatic retry. Refresh the terminal output to check before resending.'
        setSendNote(pending.sessionId, message)
        resolveSendWaiter(reqId, { ok: false, reason: 'unconfirmed', message })
      } else if (msg.key === 'unsupported') {
        const message = 'This Core session does not support remote prefilling. Edit your local draft, then click Send.'
        setSendNote(pending.sessionId, message)
        resolveSendWaiter(reqId, { ok: false, reason: 'error', message })
      } else {
        const message = msg.message || 'Could not send input.'
        setSendNote(pending.sessionId, message)
        resolveSendWaiter(reqId, { ok: false, reason: 'error', message })
      }
      return
    }

    if (msg.op === 'core_session_keys') {
      const reqId = errorRequestID(msg.request_id, pendingKeysByReqId)
      if (!reqId) return
      const pending = pendingKeysByReqId.get(reqId)
      if (!pending) return
      pendingKeysByReqId.delete(reqId)
      if (pending.epoch !== connEpoch || pending.scope !== relayScope.value) return
      if (pending.sessionId !== activeSessionId.value) return
      // Key failures never unlock an in-flight core_session_send request.
      if (!activeSendReqBySession.value[pending.sessionId]) {
        setSendNote(pending.sessionId, msg.message || 'Could not send keys.')
      }
      return
    }

    if (msg.op === 'core_session_run') {
      if (msg.key === 'uncertain') {
        runNote.value = 'Launch unconfirmed: the request timed out. No automatic retry. Refresh the session list to check before trying again.'
      } else {
        runNote.value = msg.message || 'Could not launch session.'
      }
      return
    }

    if (msg.op === 'core_session_approve') {
      const approveReqId = errorRequestID(msg.request_id, pendingApproveByReqId)
      if (approveReqId) {
        const pending = pendingApproveByReqId.get(approveReqId)
        if (!pending) return
        pendingApproveByReqId.delete(approveReqId)
        if (pending.epoch !== connEpoch || pending.scope !== relayScope.value) return
        if (activeApproveReqBySession.value[pending.sessionId] === approveReqId) {
          const nextActive = { ...activeApproveReqBySession.value }
          delete nextActive[pending.sessionId]
          activeApproveReqBySession.value = nextActive
        }
        if (msg.key === 'stale' || msg.key === 'stale_boot') {
          clearApproval(pending.sessionId)
          setApprovalNote(pending.sessionId, 'Prompt changed — refreshed. Please review before approving.')
          requestRead(pending.sessionId)
        } else {
          setApprovalNote(pending.sessionId, msg.message || 'Quick approval failed.')
        }
      }
      return
    }

    if (msg.op === 'core_attach_open') {
      const openReqId = errorRequestID(msg.req_id, pendingAttachOpenByReqId)
      if (openReqId && pendingAttachOpenByReqId.has(openReqId)) {
        const pending = pendingAttachOpenByReqId.get(openReqId)!
        pendingAttachOpenByReqId.delete(openReqId)
        if (
          pending.epoch !== connEpoch ||
          pending.scope !== relayScope.value ||
          activeAttachOpenReqBySession.get(pending.sessionId) !== openReqId
        ) {
          return
        }
        activeAttachOpenReqBySession.delete(pending.sessionId)
        attachBySession.value = {
          ...attachBySession.value,
          [pending.sessionId]: {
            status: 'error',
            attachId: '',
            sessionId: pending.sessionId,
            mode: pending.mode,
            cols: pending.cols,
            rows: pending.rows,
            resizeNotifications: false,
            automaticInput: false,
            error: msg.message || 'Could not open live attach stream.',
          },
        }
      }
      return
    }

    if (msg.op === 'core_attach_input') {
      if (msg.request_id && pendingAttachInputByReqId.has(msg.request_id)) {
        const pending = pendingAttachInputByReqId.get(msg.request_id)!
        pendingAttachInputByReqId.delete(msg.request_id)
        if (pending.epoch !== connEpoch || pending.scope !== relayScope.value) return
        if (msg.key === 'unsupported' && pending.kind === 'prefill' && pending.text) {
          keepAttachPrefillDraft(pending.sessionId, pending.text)
        }
        if (msg.key === 'stale') {
          const message = 'Prompt changed, not sent.'
          setSendNote(pending.sessionId, message)
          resolveSendWaiter(msg.request_id, { ok: false, reason: 'stale', message })
        } else {
          const message = msg.message || 'Could not send live input.'
          setSendNote(pending.sessionId, message)
          resolveSendWaiter(msg.request_id, { ok: false, reason: 'error', message })
        }
      }
      return
    }

    if (msg.op === 'core_session_read') {
      const reqId = errorRequestID(msg.req_id, pendingReadByReqId)
      if (!reqId) return
      const pending = pendingReadByReqId.get(reqId)
      if (!pending) return
      pendingReadByReqId.delete(reqId)
      if (pending.epoch !== connEpoch || pending.scope !== relayScope.value) return
      if (pending.sessionId !== activeSessionId.value) return
      loading.value = false
      if (!activeSendReqBySession.value[pending.sessionId]) {
        setSendNote(pending.sessionId, msg.message || 'Could not read terminal output.')
      }
      return
    }
  }

  /**
   * Called when a new WebSocket `hello` arrives (including after relay restart
   * with a new boot_id): resets the per-connection snapshot rev baseline so
   * small revision numbers from a restarted relay are never dropped.
   */
  function noteHello() {
    lastSnapshotRev = 0
  }

  /**
   * Called on WebSocket disconnect (including same-relay auto-reconnect):
   * resets the per-connection snapshot rev baseline, marks any in-flight
   * unconfirmed text sends as uncertain, releases their send lock, preserves
   * the local draft, and never auto-retries.
   */
  function noteDisconnect() {
    connEpoch++
    lastSnapshotRev = 0
    hasSnapshot.value = false
    loading.value = false
    pendingKeysByReqId.clear()
    cancelDelayedRead()
    pendingReadByReqId.clear()
    pendingAttachOpenByReqId.clear()
    activeAttachOpenReqBySession.clear()
    for (const [reqId] of pendingAttachInputByReqId.entries()) {
      resolveSendWaiter(reqId, { ok: false, reason: 'unconfirmed', message: 'Send unconfirmed: the connection dropped.' })
    }
    pendingAttachInputByReqId.clear()
    for (const [reqId] of spaceOpWaiters.entries()) {
      resolveSpaceOp(reqId, { ok: false, error: 'Connection dropped.' })
    }
    // Mark any open attach streams as closed on disconnect (client can re-attach with resumed=true).
    if (Object.keys(attachBySession.value).length > 0) {
      const nextAttach: Record<string, CoreAttachSessionState> = {}
      for (const [sid, st] of Object.entries(attachBySession.value)) {
        nextAttach[sid] = st.status === 'open' || st.status === 'opening'
          ? { ...st, status: 'closed', closeReason: 'disconnected' }
          : st
      }
      attachBySession.value = nextAttach
    }
    if (pendingApproveByReqId.size > 0) {
      const nextApprove = { ...activeApproveReqBySession.value }
      for (const [reqId, pending] of pendingApproveByReqId.entries()) {
        if (nextApprove[pending.sessionId] === reqId) delete nextApprove[pending.sessionId]
        if (pending.scope === relayScope.value) {
          setApprovalNote(pending.sessionId, 'Approval unconfirmed: connection dropped. Refresh to verify.')
        }
      }
      pendingApproveByReqId.clear()
      activeApproveReqBySession.value = nextApprove
    }
    if (pendingSendByReqId.size === 0) return
    const nextActive = { ...activeSendReqBySession.value }
    for (const [reqId, pending] of pendingSendByReqId.entries()) {
      if (nextActive[pending.sessionId] === reqId) {
        delete nextActive[pending.sessionId]
      }
      if (pending.scope === relayScope.value) {
        setSendNote(pending.sessionId, 'Send unconfirmed: the connection dropped. No automatic retry. Your draft was kept.')
      }
      resolveSendWaiter(reqId, {
        ok: false,
        reason: 'unconfirmed',
        message: 'Send unconfirmed: the connection dropped. No automatic retry. Your draft was kept.',
      })
    }
    pendingSendByReqId.clear()
    activeSendReqBySession.value = nextActive
  }

  function requestList() {
    ws.send({ type: 'core_sessions_list', req_id: uid() })
  }

  function openSession(sessionId: string) {
    cancelDelayedRead()
    activeSessionId.value = sessionId
    loading.value = requestRead(sessionId)
  }

  function closeSession() {
    cancelDelayedRead()
    activeSessionId.value = ''
    loading.value = false
  }

  function requestRead(sessionId = activeSessionId.value, lines = 300) {
    if (!sessionId) return false
    // A session absent from an already-received authoritative snapshot was
    // removed — skip the read entirely instead of racing a doomed request.
    if (hasSnapshot.value && !sessions.value.some((s) => s.session_id === sessionId)) return false
    const reqId = uid()
    pendingReadByReqId.set(reqId, { sessionId, scope: relayScope.value, epoch: connEpoch })
    const ok = ws.send({
      type: 'core_session_read',
      session_id: sessionId,
      lines,
      req_id: reqId,
    })
    if (!ok) {
      pendingReadByReqId.delete(reqId)
    }
    return ok
  }

  function startSendDraft(sessionId: string, text: string, force = false): string | null {
    if (!sessionId || !text || activeSendReqBySession.value[sessionId]) return null
    const requestId = uid()
    const scope = relayScope.value
    const epoch = connEpoch
    activeSendReqBySession.value = { ...activeSendReqBySession.value, [sessionId]: requestId }
    setSendNote(sessionId, 'Sending...')
    pendingSendByReqId.set(requestId, { sessionId, text, scope, epoch })
    const ok = ws.send({
      type: 'core_session_send',
      session_id: sessionId,
      text,
      submit: true,
      force: force || undefined,
      request_id: requestId,
    })
    if (!ok) {
      pendingSendByReqId.delete(requestId)
      const nextActive = { ...activeSendReqBySession.value }
      delete nextActive[sessionId]
      activeSendReqBySession.value = nextActive
      setSendNote(sessionId, 'Not connected. Input was not sent.')
      return null
    }
    return requestId
  }

  /**
   * Submits text once via `core_session_send` (submit=true).
   * Editing drafts stays strictly local; never sends while in-flight.
   */
  function sendDraft(sessionId: string, text: string, force = false): boolean {
    return startSendDraft(sessionId, text, force) !== null
  }

  /** Submits text via `core_session_send` and resolves when acknowledged or failed. */
  function sendDraftAsync(sessionId: string, text: string, force = false): Promise<TerminalSendResult> {
    if (!sessionId || !text || activeSendReqBySession.value[sessionId]) {
      return Promise.resolve({ ok: false, reason: 'error', message: 'Send already in progress.' })
    }
    const requestId = startSendDraft(sessionId, text, force)
    if (!requestId) {
      return Promise.resolve({ ok: false, reason: 'unconfirmed', message: 'Not connected. Input was not sent.' })
    }
    return new Promise<TerminalSendResult>((resolve) => {
      sendWaiters.set(requestId, resolve)
    })
  }

  /** Sends named keys (e.g. ['enter'], ['up'], ['ctrl+c']) via `core_session_keys`. */
  function sendKeys(sessionId: string, keys: string[]): boolean {
    if (!sessionId || !keys.length) return false
    const requestId = uid()
    // Bound the pending map: drop the oldest entry once the cap is reached.
    if (pendingKeysByReqId.size >= 256) {
      const oldest = pendingKeysByReqId.keys().next().value
      if (oldest !== undefined) pendingKeysByReqId.delete(oldest)
    }
    pendingKeysByReqId.set(requestId, { sessionId, scope: relayScope.value, epoch: connEpoch })
    const ok = ws.send({
      type: 'core_session_keys',
      session_id: sessionId,
      keys,
      request_id: requestId,
    })
    if (!ok) {
      pendingKeysByReqId.delete(requestId)
      if (!activeSendReqBySession.value[sessionId]) {
        setSendNote(sessionId, 'Not connected. Keys were not sent.')
      }
      return false
    }
    return true
  }

  function runSession(opts: Omit<CoreSessionRunReq, 'type' | 'req_id'>): boolean {
    runNote.value = ''
    return ws.send({
      type: 'core_session_run',
      ...opts,
      req_id: uid(),
    })
  }

  /** Executes a server-verified Core quick approval option using prompt_id + operation_id. */
  function approveSession(sessionId: string, promptId: string, optionIndex: number): boolean {
    if (!sessionId || !promptId || activeApproveReqBySession.value[sessionId]) return false
    const requestId = uid()
    activeApproveReqBySession.value = { ...activeApproveReqBySession.value, [sessionId]: requestId }
    setApprovalNote(sessionId, 'Approving...')
    pendingApproveByReqId.set(requestId, { sessionId, promptId, scope: relayScope.value, epoch: connEpoch })
    const ok = ws.send({
      type: 'core_session_approve',
      session_id: sessionId,
      prompt_id: promptId,
      option_index: optionIndex,
      ...operationFields(),
      request_id: requestId,
    })
    if (!ok) {
      pendingApproveByReqId.delete(requestId)
      const nextActive = { ...activeApproveReqBySession.value }
      delete nextActive[sessionId]
      activeApproveReqBySession.value = nextActive
      setApprovalNote(sessionId, 'Not connected. Approval was not sent.')
      return false
    }
    return true
  }

  function openAttach(
    sessionId: string,
    mode: CoreAttachMode,
    cols = 80,
    rows = 24,
    opts: { history?: number; resumed?: boolean } = {},
  ): boolean {
    if (!sessionId) return false
    const existing = attachBySession.value[sessionId]
    if (existing?.attachId && (existing.status === 'open' || existing.status === 'opening')) {
      ws.send({ type: 'core_attach_close', attach_id: existing.attachId })
    }
    const reqId = uid()
    activeAttachOpenReqBySession.set(sessionId, reqId)
    pendingAttachOpenByReqId.set(reqId, { sessionId, mode, cols, rows, scope: relayScope.value, epoch: connEpoch })
    attachBySession.value = {
      ...attachBySession.value,
      [sessionId]: {
        status: 'opening',
        attachId: '',
        sessionId,
        mode,
        cols,
        rows,
        resizeNotifications: false,
        automaticInput: false,
      },
    }
    const ok = ws.send({
      type: 'core_attach_open',
      session_id: sessionId,
      mode,
      cols,
      rows,
      history: opts.history ?? 200,
      resumed: opts.resumed || undefined,
      req_id: reqId,
    })
    if (!ok) {
      pendingAttachOpenByReqId.delete(reqId)
      if (activeAttachOpenReqBySession.get(sessionId) === reqId) {
        activeAttachOpenReqBySession.delete(sessionId)
      }
      attachBySession.value = {
        ...attachBySession.value,
        [sessionId]: {
          status: 'error',
          attachId: '',
          sessionId,
          mode,
          cols,
          rows,
          resizeNotifications: false,
          automaticInput: false,
          error: 'Not connected.',
        },
      }
      return false
    }
    return true
  }

  function closeAttach(sessionId: string): boolean {
    const hadActiveOpen = activeAttachOpenReqBySession.delete(sessionId)
    const cur = attachBySession.value[sessionId]
    if (!cur) return hadActiveOpen
    const next = { ...attachBySession.value }
    delete next[sessionId]
    attachBySession.value = next
    if (!cur.attachId || cur.status === 'closed' || cur.status === 'error') return true
    return ws.send({ type: 'core_attach_close', attach_id: cur.attachId, req_id: uid() })
  }

  function sendAttachBytes(sessionId: string, bytes: Uint8Array, automatic = false): boolean {
    const cur = attachBySession.value[sessionId]
    if (!cur || cur.status !== 'open' || cur.mode !== 'interactive' || !cur.attachId || !bytes.length) {
      return false
    }
    return ws.send({
      type: 'core_attach_input',
      attach_id: cur.attachId,
      data_b64: bytesToBase64(bytes),
      automatic: automatic && cur.automaticInput ? true : undefined,
    })
  }

  function keepAttachPrefillDraft(sessionId: string, text: string) {
    const existing = getDraft(sessionId)
    if (`\n${existing}\n`.includes(`\n${text}\n`)) return
    setDraft(sessionId, existing ? `${existing}\n${text}` : text)
  }

  function startAttachPrefill(
    sessionId: string,
    text: string,
    opts: { paste?: boolean; submit?: boolean } = {},
  ): string | null {
    const cur = attachBySession.value[sessionId]
    if (!cur || cur.status !== 'open' || cur.mode !== 'interactive' || !cur.attachId || !text) {
      return null
    }
    if (!opts.submit && /[\r\n]/.test(text)) {
      keepAttachPrefillDraft(sessionId, text)
      setSendNote(sessionId, 'Multi-line pre-fill stays in your local draft. Use Send to submit it.')
      return null
    }
    const requestId = uid()
    pendingAttachInputByReqId.set(requestId, { sessionId, kind: 'prefill', text, scope: relayScope.value, epoch: connEpoch })
    const ok = ws.send({
      type: 'core_attach_input',
      attach_id: cur.attachId,
      text,
      paste: opts.paste,
      submit: opts.submit,
      request_id: requestId,
    })
    if (!ok) {
      pendingAttachInputByReqId.delete(requestId)
      setSendNote(sessionId, 'Not connected. Pre-fill was not sent.')
      return null
    }
    return requestId
  }

  function sendAttachPrefill(
    sessionId: string,
    text: string,
    opts: { paste?: boolean; submit?: boolean } = {},
  ): boolean {
    return startAttachPrefill(sessionId, text, opts) !== null
  }

  function sendAttachPrefillAsync(
    sessionId: string,
    text: string,
    opts: { paste?: boolean; submit?: boolean } = {},
  ): Promise<TerminalSendResult> {
    const requestId = startAttachPrefill(sessionId, text, opts)
    if (!requestId) {
      return Promise.resolve({ ok: false, reason: 'error', message: sendNote(sessionId) || 'Pre-fill was not sent.' })
    }
    return new Promise<TerminalSendResult>((resolve) => {
      sendWaiters.set(requestId, resolve)
    })
  }

  function startAttachSecret(sessionId: string, secretText: string, expectTail: string): string | null {
    const cur = attachBySession.value[sessionId]
    if (!cur || cur.status !== 'open' || cur.mode !== 'interactive' || !cur.attachId || !secretText || !expectTail) {
      return null
    }
    const requestId = uid()
    pendingAttachInputByReqId.set(requestId, { sessionId, kind: 'secret', scope: relayScope.value, epoch: connEpoch })
    const ok = ws.send({
      type: 'core_attach_input',
      attach_id: cur.attachId,
      text: secretText,
      secret: true,
      submit: true,
      expect_tail: expectTail,
      request_id: requestId,
    })
    if (!ok) {
      pendingAttachInputByReqId.delete(requestId)
      setSendNote(sessionId, 'Not connected. Password was not sent.')
      return null
    }
    return requestId
  }

  function sendAttachSecret(sessionId: string, secretText: string, expectTail: string): boolean {
    return startAttachSecret(sessionId, secretText, expectTail) !== null
  }

  function sendAttachSecretAsync(sessionId: string, secretText: string, expectTail: string): Promise<TerminalSendResult> {
    const requestId = startAttachSecret(sessionId, secretText, expectTail)
    if (!requestId) {
      return Promise.resolve({ ok: false, reason: 'unconfirmed', message: sendNote(sessionId) || 'Password was not sent.' })
    }
    return new Promise<TerminalSendResult>((resolve) => {
      sendWaiters.set(requestId, resolve)
    })
  }

  function resizeAttach(sessionId: string, cols: number, rows: number): boolean {
    const cur = attachBySession.value[sessionId]
    if (!cur || cur.status !== 'open' || cur.mode !== 'interactive' || !cur.attachId) return false
    if (cols < 1 || rows < 1) return false
    return ws.send({ type: 'core_attach_resize', attach_id: cur.attachId, cols, rows })
  }

  function focusAttach(sessionId: string, focused: boolean): boolean {
    const cur = attachBySession.value[sessionId]
    if (!cur || cur.status !== 'open' || cur.mode !== 'interactive' || !cur.attachId) return false
    return ws.send({ type: 'core_attach_focus', attach_id: cur.attachId, focused })
  }

  function sendSpaceOp(msg: Record<string, unknown>): Promise<{ ok: boolean; error?: string; spaceId?: string }> {
    const reqId = uid()
    return new Promise((resolve) => {
      spaceOpWaiters.set(reqId, resolve)
      if (!ws.send({ ...msg, req_id: reqId } as Parameters<typeof ws.send>[0])) {
        spaceOpWaiters.delete(reqId)
        resolve({ ok: false, error: 'Not connected.' })
      }
    })
  }

  function createSpace(params: { instance_id?: string; machine_id?: string; label: string; cwd?: string }) {
    return sendSpaceOp({ type: 'core_space_create', ...params })
  }

  function renameSpace(params: { instance_id?: string; machine_id?: string; space_id: string; label: string }) {
    return sendSpaceOp({ type: 'core_space_rename', ...params })
  }

  function reorderSpace(params: { instance_id?: string; machine_id?: string; space_id: string; insert_index: number }) {
    return sendSpaceOp({ type: 'core_space_reorder', ...params })
  }

  function deleteSpace(params: { instance_id?: string; machine_id?: string; space_id: string }) {
    return sendSpaceOp({ type: 'core_space_delete', ...params })
  }

  function moveSessionToSpace(sessionId: string, spaceId: string) {
    return sendSpaceOp({ type: 'core_session_move_space', session_id: sessionId, space_id: spaceId })
  }

  async function removeSession(sessionId: string) {
    if (!sessionId) return { ok: false, error: 'Missing session id.' }
    const res = await sendSpaceOp({ type: 'core_session_remove', session_id: sessionId })
    if (res.ok) {
      const key = scopedKey(sessionId)
      if (contentCache.value[key]) {
        const nextCache = { ...contentCache.value }
        delete nextCache[key]
        contentCache.value = nextCache
        saveCache()
      }
      if (drafts.value[key] !== undefined) {
        const nextDrafts = { ...drafts.value }
        delete nextDrafts[key]
        drafts.value = nextDrafts
      }
      clearApproval(sessionId)
      clearSendNote(sessionId)
    }
    return res
  }

  /** Clears all cached Core outputs and unsent drafts (relay switch / clear cache & reload). */
  function markSessionRead(sessionId: string): boolean {
    if (!sessionId) return false
    const s = sessions.value.find((x) => x.session_id === sessionId)
    if (!s || s.terminal_state === 'finished' || s.agent_state !== 'done') return false
    ws.send({ type: 'core_session_mark_read', session_id: sessionId })
    return true
  }

  function clearScopeCache(url?: string) {
    removeCoreListCacheEntry(url ? normalizeRelayScope(url) : relayScope.value)
  }

  function clearAllCache() {
    contentCache.value = {}
    drafts.value = {}
    safeStorage.removeItem(CORE_CACHE_KEY)
    safeStorage.removeItem(CORE_LIST_CACHE_KEY)
  }

  function reset() {
    connEpoch++
    lastSnapshotRev = 0
    sessions.value = []
    hasSnapshot.value = false
    sources.value = []
    spaces.value = []
    activeSessionId.value = ''
    loading.value = false
    activeSendReqBySession.value = {}
    sendNoteBySession.value = {}
    runNote.value = ''
    approvals.value = {}
    activeApproveReqBySession.value = {}
    approvalNoteBySession.value = {}
    attachBySession.value = {}
    pendingSendByReqId.clear()
    pendingReadByReqId.clear()
    pendingKeysByReqId.clear()
    pendingApproveByReqId.clear()
    pendingAttachOpenByReqId.clear()
    activeAttachOpenReqBySession.clear()
    pendingAttachInputByReqId.clear()
    for (const [reqId] of spaceOpWaiters.entries()) {
      resolveSpaceOp(reqId, { ok: false, error: 'Connection dropped.' })
    }
    for (const fn of sendWaiters.values()) {
      fn({ ok: false, reason: 'unconfirmed', message: 'Session reset.' })
    }
    sendWaiters.clear()
    for (const fn of spaceOpWaiters.values()) {
      fn({ ok: false, error: 'Session reset.' })
    }
    spaceOpWaiters.clear()
    cancelDelayedRead()
  }

  return {
    relayScope,
    sessions,
    hasSnapshot,
    sources,
    spaces,
    activeSessionId,
    activeSession,
    activeContent,
    degradedSources,
    liveCount,
    blockedCount,
    uncommittedSummary,
    loading,
    drafts,
    fillSignal,
    runNote,
    contentCache,
    approvals,
    attachBySession,
    getContent,
    getDraft,
    setDraft,
    isSending,
    fillDraftPath,
    requestFill,
    sendNote,
    setSendNote,
    clearSendNote,
    getApproval,
    isApproving,
    approvalNote,
    setApprovalNote,
    clearApproval,
    getAttach,
    onAttachEvent,
    setRelayScope,
    noteHello,
    noteDisconnect,
    applySnapshot,
    applyDetail,
    applyStarted,
    applyContent,
    applyAck,
    applyAttachOpened,
    applyAttachResize,
    applyAttachData,
    applyAttachClosed,
    applyError,
    requestList,
    openSession,
    closeSession,
    requestRead,
    sendDraft,
    sendDraftAsync,
    sendKeys,
    runSession,
    approveSession,
    openAttach,
    closeAttach,
    sendAttachBytes,
    sendAttachPrefill,
    sendAttachPrefillAsync,
    sendAttachSecret,
    sendAttachSecretAsync,
    resizeAttach,
    focusAttach,
    createSpace,
    renameSpace,
    reorderSpace,
    deleteSpace,
    moveSessionToSpace,
    removeSession,
    markSessionRead,
    clearScopeCache,
    clearAllCache,
    reset,
  }
})
