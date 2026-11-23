import { defineStore } from 'pinia'
import { computed, ref, watch } from 'vue'
import { ws } from '../api/ws'
import { safeStorage } from '../utils/storage'
import { uid } from '../utils/id'
import type {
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
  const pendingSendByReqId = new Map<string, { sessionId: string; text: string; scope: string; epoch: number }>()
  const pendingReadByReqId = new Map<string, { sessionId: string; scope: string; epoch: number }>()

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

    // Key acknowledgements (`core_session_keys`) never release a pending text send lock.
    if (sid && sid === activeSessionId.value) {
      setTimeout(() => requestRead(sid), 350)
    }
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
    pendingSendByReqId.clear()
    pendingReadByReqId.clear()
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
    getContent,
    getDraft,
    setDraft,
    isSending,
    sendNote,
    setSendNote,
    setRelayScope,
    noteHello,
    noteDisconnect,
    applySnapshot,
    applyDetail,
    applyStarted,
    applyContent,
    applyAck,
    applyError,
    requestList,
    openSession,
    closeSession,
    requestRead,
    sendDraft,
    sendKeys,
    runSession,
    clearAllCache,
    reset,
  }
})
