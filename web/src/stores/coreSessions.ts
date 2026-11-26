import { defineStore } from 'pinia'
import { computed, ref, watch } from 'vue'
import { ws } from '../api/ws'
import { safeStorage } from '../utils/storage'
import { uid } from '../utils/id'
import { operationFields } from '../utils/session'
import { bytesToBase64 } from '../utils/vtEmulator'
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

export type SourceFilter = 'all' | 'tui' | 'core'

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
const CORE_SOURCE_FILTER_KEY = 'herdrem_core_source_filter'
const MAX_CACHE_ENTRIES = 20
const MAX_CACHE_TEXT = 200_000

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

export function coreCwdBase(s: CoreSession): string {
  if (!s.cwd) return ''
  return s.cwd.replace(/\/+$/, '').split('/').pop() || s.cwd
}

export function coreAgentStateMeta(s: CoreSession): { label: string; tone: string } {
  if (s.terminal_state === 'finished' || s.agent_state === 'finished') {
    const code = s.exit_code !== undefined && s.exit_code !== null ? ` (${s.exit_code})` : s.reason ? ` (${s.reason})` : ''
    return { label: `Finished${code}`, tone: 'finished' }
  }
  switch (s.agent_state) {
    case 'blocked': {
      const kind = s.raw_status?.kind ? ` · ${s.raw_status.kind}` : ''
      return { label: `Action required${kind}`, tone: 'blocked' }
    }
    case 'working':
      return { label: 'Running', tone: 'working' }
    case 'done':
      return { label: 'Turn complete', tone: 'done' }
    case 'error':
      return { label: 'Error', tone: 'error' }
    case 'recovered_shell':
      return { label: 'Restored to shell', tone: 'recovered' }
    case 'no_agent':
      return { label: 'Terminal', tone: 'shell' }
    case 'idle':
    default:
      return { label: 'Idle', tone: 'idle' }
  }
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
  const sources = ref<CoreSourceStatus[]>([])
  const spaces = ref<CoreSpaceInfo[]>([])
  const activeSessionId = ref('')
  const loading = ref(false)

  // Keyed by `${relayScope}::${sessionId}` so switching relays never leaks
  // cached terminal text or unsent drafts across relays sharing `core:local:local:t1`.
  const drafts = ref<Record<string, string>>({})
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
  const pendingReadByReqId = new Map<string, { sessionId: string; scope: string; epoch: number }>()
  const pendingApproveByReqId = new Map<string, { sessionId: string; promptId: string; scope: string; epoch: number }>()
  const pendingAttachOpenByReqId = new Map<string, { sessionId: string; mode: CoreAttachMode; cols: number; rows: number; scope: string; epoch: number }>()
  const activeAttachOpenReqBySession = new Map<string, string>()
  const pendingAttachInputByReqId = new Map<string, { sessionId: string; kind: 'prefill' | 'secret' | 'raw'; text?: string; scope: string; epoch: number }>()
  const attachListeners = new Map<string, Set<(ev: CoreAttachStreamEvent) => void>>()

  const storedFilter = safeStorage.getItem(CORE_SOURCE_FILTER_KEY)
  const sourceFilter = ref<SourceFilter>(
    storedFilter === 'tui' || storedFilter === 'core' ? storedFilter : 'all',
  )
  watch(sourceFilter, (v) => {
    safeStorage.setItem(CORE_SOURCE_FILTER_KEY, v)
  })

  function scopedKey(sessionId: string, scope = relayScope.value): string {
    return `${scope}::${sessionId}`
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

  function sendNote(sessionId: string): string {
    return sendNoteBySession.value[sessionId] || ''
  }

  function setSendNote(sessionId: string, note: string) {
    sendNoteBySession.value = { ...sendNoteBySession.value, [sessionId]: note }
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
    const normalized = (url || 'default').replace(/\/ws$/i, '').replace(/\/+$/, '') || 'default'
    if (normalized !== relayScope.value) {
      relayScope.value = normalized
    }
    reset()
  }

  function applySnapshot(msg: CoreSessionsSnapshot) {
    if (msg.rev !== undefined) {
      if (msg.rev < lastSnapshotRev) return
      lastSnapshotRev = msg.rev
    }
    sessions.value = msg.sessions || []
    sources.value = msg.sources || []
    spaces.value = msg.spaces || []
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
      // on relay switch or disconnect) or belongs to a prior epoch/scope.
      if (!pending || pending.epoch !== connEpoch || pending.scope !== relayScope.value) {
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
      if (pending.sessionId === activeSessionId.value) {
        setTimeout(() => requestRead(pending.sessionId), 350)
      }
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
      if (pending.sessionId === activeSessionId.value) {
        setTimeout(() => requestRead(pending.sessionId), 350)
      }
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
        setSendNote(pending.sessionId, 'Pre-filled into live terminal (not submitted).')
      } else if (pending.kind === 'secret') {
        setSendNote(pending.sessionId, '')
      }
      return
    }

    // Key acknowledgements (`core_session_keys`) never release a pending text send lock.
    if (sid && sid === activeSessionId.value) {
      setTimeout(() => requestRead(sid), 350)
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
    if (!cur || cur.attachId !== msg.attach_id) return
    attachBySession.value = {
      ...attachBySession.value,
      [msg.session_id]: { ...cur, cols: msg.cols, rows: msg.rows },
    }
    emitAttachEvent(msg.session_id, { kind: 'resize', msg })
  }

  function applyAttachData(msg: CoreAttachData) {
    const cur = attachBySession.value[msg.session_id]
    if (!cur || cur.attachId !== msg.attach_id) return
    emitAttachEvent(msg.session_id, { kind: 'data', msg })
  }

  function applyAttachClosed(msg: CoreAttachClosed) {
    const cur = attachBySession.value[msg.session_id]
    if (!cur || !cur.attachId || cur.attachId !== msg.attach_id) return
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
    if (msg.op === 'core_session_send') {
      if (!msg.request_id) return
      const pending = pendingSendByReqId.get(msg.request_id)
      if (!pending) return
      pendingSendByReqId.delete(msg.request_id)
      if (pending.epoch !== connEpoch || pending.scope !== relayScope.value) return

      if (activeSendReqBySession.value[pending.sessionId] === msg.request_id) {
        const nextActive = { ...activeSendReqBySession.value }
        delete nextActive[pending.sessionId]
        activeSendReqBySession.value = nextActive
      }
      if (msg.key === 'uncertain') {
        setSendNote(pending.sessionId, 'Send unconfirmed: the request timed out. No automatic retry. Refresh the terminal output to check before resending.')
      } else if (msg.key === 'unsupported') {
        setSendNote(pending.sessionId, 'This Core session does not support remote prefilling. Edit your local draft, then click Send.')
      } else {
        setSendNote(pending.sessionId, msg.message || 'Could not send input.')
      }
      return
    }

    if (msg.op === 'core_session_keys') {
      // Key failures never unlock an in-flight core_session_send request.
      const sid = activeSessionId.value
      if (sid && !activeSendReqBySession.value[sid]) {
        setSendNote(sid, msg.message || 'Could not send keys.')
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
      if (msg.request_id) {
        const pending = pendingApproveByReqId.get(msg.request_id)
        if (!pending) return
        pendingApproveByReqId.delete(msg.request_id)
        if (pending.epoch !== connEpoch || pending.scope !== relayScope.value) return
        if (activeApproveReqBySession.value[pending.sessionId] === msg.request_id) {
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
      if (msg.req_id && pendingAttachOpenByReqId.has(msg.req_id)) {
        const pending = pendingAttachOpenByReqId.get(msg.req_id)!
        pendingAttachOpenByReqId.delete(msg.req_id)
        if (
          pending.epoch !== connEpoch ||
          pending.scope !== relayScope.value ||
          activeAttachOpenReqBySession.get(pending.sessionId) !== msg.req_id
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
          setSendNote(pending.sessionId, 'Prompt changed, not sent.')
        } else {
          setSendNote(pending.sessionId, msg.message || 'Could not send live input.')
        }
      }
      return
    }

    if (msg.op === 'core_session_read') {
      if (msg.req_id && pendingReadByReqId.has(msg.req_id)) {
        const pending = pendingReadByReqId.get(msg.req_id)!
        pendingReadByReqId.delete(msg.req_id)
        if (pending.epoch !== connEpoch || pending.scope !== relayScope.value) return
      }
      if (activeSessionId.value) {
        loading.value = false
        if (!activeSendReqBySession.value[activeSessionId.value]) {
          setSendNote(activeSessionId.value, msg.message || 'Could not read terminal output.')
        }
      }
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
    pendingReadByReqId.clear()
    pendingAttachOpenByReqId.clear()
    activeAttachOpenReqBySession.clear()
    pendingAttachInputByReqId.clear()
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
    }
    pendingSendByReqId.clear()
    activeSendReqBySession.value = nextActive
  }

  function requestList() {
    ws.send({ type: 'core_sessions_list', req_id: uid() })
  }

  function openSession(sessionId: string) {
    activeSessionId.value = sessionId
    loading.value = true
    requestRead(sessionId)
  }

  function closeSession() {
    activeSessionId.value = ''
    loading.value = false
  }

  function requestRead(sessionId = activeSessionId.value, lines = 300) {
    if (!sessionId) return false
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

  /**
   * Submits text once via `core_session_send` (submit=true).
   * Editing drafts stays strictly local; never sends while in-flight.
   */
  function sendDraft(sessionId: string, text: string, force = false): boolean {
    if (!sessionId || !text || activeSendReqBySession.value[sessionId]) return false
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
      return false
    }
    return true
  }

  /** Sends named keys (e.g. ['enter'], ['up'], ['ctrl+c']) via `core_session_keys`. */
  function sendKeys(sessionId: string, keys: string[]): boolean {
    if (!sessionId || !keys.length) return false
    const requestId = uid()
    const ok = ws.send({
      type: 'core_session_keys',
      session_id: sessionId,
      keys,
      request_id: requestId,
    })
    if (!ok && !activeSendReqBySession.value[sessionId]) {
      setSendNote(sessionId, 'Not connected. Keys were not sent.')
      return false
    }
    return ok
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

  function sendAttachPrefill(
    sessionId: string,
    text: string,
    opts: { paste?: boolean; submit?: boolean } = {},
  ): boolean {
    const cur = attachBySession.value[sessionId]
    if (!cur || cur.status !== 'open' || cur.mode !== 'interactive' || !cur.attachId || !text) {
      return false
    }
    if (!opts.submit && /[\r\n]/.test(text)) {
      keepAttachPrefillDraft(sessionId, text)
      setSendNote(sessionId, 'Multi-line pre-fill stays in your local draft. Use Send to submit it.')
      return false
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
    }
    return ok
  }

  function sendAttachSecret(sessionId: string, secretText: string, expectTail: string): boolean {
    const cur = attachBySession.value[sessionId]
    if (!cur || cur.status !== 'open' || cur.mode !== 'interactive' || !cur.attachId || !secretText || !expectTail) {
      return false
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
    }
    return ok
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

  /** Clears all cached Core outputs and unsent drafts (relay switch / clear cache & reload). */
  function clearAllCache() {
    contentCache.value = {}
    drafts.value = {}
    safeStorage.removeItem(CORE_CACHE_KEY)
  }

  function reset() {
    connEpoch++
    lastSnapshotRev = 0
    sessions.value = []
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
    pendingApproveByReqId.clear()
    pendingAttachOpenByReqId.clear()
    activeAttachOpenReqBySession.clear()
    pendingAttachInputByReqId.clear()
  }

  return {
    relayScope,
    sessions,
    sources,
    spaces,
    sourceFilter,
    activeSessionId,
    activeSession,
    activeContent,
    degradedSources,
    liveCount,
    blockedCount,
    loading,
    drafts,
    runNote,
    contentCache,
    approvals,
    attachBySession,
    getContent,
    getDraft,
    setDraft,
    isSending,
    sendNote,
    setSendNote,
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
    sendKeys,
    runSession,
    approveSession,
    openAttach,
    closeAttach,
    sendAttachBytes,
    sendAttachPrefill,
    sendAttachSecret,
    resizeAttach,
    focusAttach,
    clearAllCache,
    reset,
  }
})
