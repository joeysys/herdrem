<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import {
  canMarkCoreSessionRead,
  coreAgentStateMeta,
  coreCwdBase,
  coreSessionTitle,
  formatCorePlainText,
  loadCoreViewMode,
  saveCoreViewMode,
  useCoreSessionsStore,
  type CoreViewMode,
} from '../../stores/coreSessions'
import { useConnectionStore } from '../../stores/connection'
import { useFilesStore } from '../../stores/files'
import { usePrefsStore } from '../../stores/prefs'
import { useTerminalStore } from '../../stores/terminal'
import { useTodoStore } from '../../stores/todo'
import { createCoreTerminalTransport } from '../../composables/coreTerminalTransport'
import { useDoneAutoMark } from '../../composables/useDoneAutoMark'
import { useHaptic } from '../../composables/useHaptic'
import { useLayoutMode } from '../../composables/useLayoutMode'
import { useTermZoom } from '../../composables/useTermZoom'
import { useWakeLockSession } from '../../composables/useWakeLock'
import {
  ensureShellShortcuts,
  isShortcutActive,
  isTextInput,
  register,
  shellActions,
  shortcutChord,
  shortcutVersion,
} from '../../composables/useShortcuts'
import { MAX_HITS } from '../../utils/domHighlight'
import { isSecretPrompt, lastNonEmptyLine } from '../../utils/secret'
import { coreSessionTodoBinding } from '../../utils/sessionCard'
import AnsiStream from '../term/AnsiStream.vue'
import CoreLiveTerminal from '../term/CoreLiveTerminal.vue'
import FindBar from '../common/FindBar.vue'
import HistoryPanel from '../term/HistoryPanel.vue'
import ShellKeys from '../term/ShellKeys.vue'
import TermIcon from '../term/TermIcon.vue'
import TermInput from '../term/TermInput.vue'
import TodoPanel from '../todo/TodoPanel.vue'
import type { CoreSession, TodoBinding } from '../../api/types'

const props = defineProps<{
  sessionId: string
  /** Elements sitting behind the fullscreen terminal (split list, update bar) for contrast checks. */
  underlayEls?: HTMLElement[]
}>()

const emit = defineEmits<{
  back: []
  openFiles: [session: CoreSession]
  openGit: [session: CoreSession]
  openFile: [payload: { path: string; line: number | null; sessionId: string }]
  editCommands: [section: 'shell_cmds' | 'skills' | 'agent_cmds']
  openSettings: []
}>()

const coreStore = useCoreSessionsStore()
const conn = useConnectionStore()
const files = useFilesStore()
const prefs = usePrefsStore()
const term = useTerminalStore()
const todo = useTodoStore()
const { haptic } = useHaptic()
const { isDesktop } = useLayoutMode()

const rootEl = ref<HTMLElement | null>(null)
const scrollEl = ref<HTMLElement | null>(null)
const activeZoomEl = ref<HTMLElement | null>(null)
const zoom = useTermZoom(activeZoomEl)
const liveTermRef = ref<InstanceType<typeof CoreLiveTerminal> | null>(null)
const textAnsiRef = ref<InstanceType<typeof AnsiStream> | null>(null)
const searchRef = ref<InstanceType<typeof FindBar> | null>(null)
const termInputEl = ref<InstanceType<typeof TermInput> | null>(null)
const shellKeysEl = ref<InstanceType<typeof ShellKeys> | null>(null)

const preferredViewMode = ref<CoreViewMode>(loadCoreViewMode())
const viewMode = ref<CoreViewMode>('text')
const liveScreenText = ref('')
const liveBracketedPaste = ref(false)
const showHistory = ref(false)
const showTodo = ref(false)
const showMenu = ref(false)
const textHasNewOutput = ref(false)
let textStickBottom = true
let textScrollResize: ResizeObserver | null = null
const measuredUnderlayOverlap = ref(false)
let underlayResizeObserver: ResizeObserver | null = null

// --- output search (shared across Observe / Live / Text modes) ---
const SEARCH_LINES = 3000
const searchOpen = ref(false)
const searchQuery = ref('')
const appliedQuery = ref('')
const hitCount = ref(0)
const hitIndex = ref(0)
let deepLoadedFor = ''
let pendingJump = false
let searchDebounce: ReturnType<typeof setTimeout> | null = null
let pollTimer: ReturnType<typeof setInterval> | null = null
let boundZoomEl: HTMLElement | null = null
let offShortcuts: Array<() => void> = []

const session = computed<CoreSession | null>(
  () => coreStore.sessions.find((s) => s.session_id === props.sessionId) || null,
)
const sourceStatus = computed(() =>
  session.value ? coreStore.sources.find((src) => src.instance_id === session.value!.instance_id) || null : null,
)
const contentEntry = computed(() => coreStore.getContent(props.sessionId))
const formattedText = computed(() =>
  contentEntry.value ? formatCorePlainText(contentEntry.value.text, contentEntry.value.how) : '',
)
const stateMeta = computed(() =>
  session.value ? coreAgentStateMeta(session.value) : { label: 'Unknown', tone: 'idle' },
)
const isFinished = computed(() => session.value?.terminal_state === 'finished')
const canRemove = computed(() => Boolean(isFinished.value && session.value?.capabilities.remove))
const removing = ref(false)
const isRemoved = computed(() => coreStore.hasSnapshot && !session.value)
const isBlocked = computed(() => !isFinished.value && session.value?.agent_state === 'blocked')
const canMarkDone = computed(() =>
  canMarkCoreSessionRead(session.value, conn.hasFeature('core-mark-read')),
)
const sessionIdentity = computed(() => props.sessionId)
const autoMarkReadMs = computed(() => prefs.autoMarkReadMs)
function markDone() {
  if (!canMarkDone.value) return
  haptic(12)
  coreStore.markSessionRead(props.sessionId)
}
async function removeCurrentSession() {
  if (!canRemove.value || removing.value) return
  haptic(12)
  removing.value = true
  try {
    const res = await coreStore.removeSession(props.sessionId)
    if (res.ok) {
      emit('back')
    }
  } finally {
    removing.value = false
  }
}
useDoneAutoMark(canMarkDone, autoMarkReadMs, sessionIdentity, markDone)
const verifiedApproval = computed(() =>
  conn.hasFeature('core-approval') && isBlocked.value ? coreStore.getApproval(props.sessionId) : null,
)
const attachState = computed(() => coreStore.getAttach(props.sessionId))
const isLoading = computed(
  () => coreStore.loading || (viewMode.value !== 'text' && attachState.value?.status === 'opening'),
)
const isLiveInteractiveOpen = computed(
  () => viewMode.value === 'interactive' && attachState.value?.status === 'open',
)
const canAttach = computed(
  () => conn.hasFeature('core-attach') && Boolean(session.value?.capabilities.attach) && !isFinished.value,
)

const canOpenFiles = computed(
  () => !!session.value?.capabilities.files && !!session.value?.cwd && conn.hasFeature('files'),
)
const canOpenGit = computed(
  () => !!session.value?.capabilities.git && !!session.value?.cwd && conn.hasFeature('git-diff'),
)

const todoBinding = computed<TodoBinding>(() => coreSessionTodoBinding(session.value))
const hasTodo = computed(() => todo.hasItems(todoBinding.value))
const zoomed = computed(() => zoom.percent.value !== 100)
const effectiveUnderlayOverlap = computed(() => term.fullscreen && measuredUnderlayOverlap.value)

function rectsOverlap(a: DOMRect, b: DOMRect): boolean {
  return (
    Math.min(a.right, b.right) > Math.max(a.left, b.left) &&
    Math.min(a.bottom, b.bottom) > Math.max(a.top, b.top)
  )
}

function updateUnderlayOverlap() {
  const target = viewMode.value === 'text' ? scrollEl.value : liveTermRef.value?.getViewportEl?.()
  const els = props.underlayEls
  if (!term.fullscreen || !target || !els || els.length === 0) {
    measuredUnderlayOverlap.value = false
    return
  }
  const rect = target.getBoundingClientRect()
  measuredUnderlayOverlap.value = els.some((el) => el.isConnected && rectsOverlap(rect, el.getBoundingClientRect()))
}

function syncUnderlayObserver() {
  textScrollResize?.disconnect()
  textScrollResize = null
  underlayResizeObserver?.disconnect()
  if (!term.fullscreen || typeof ResizeObserver === 'undefined') {
    updateUnderlayOverlap()
    return
  }
  underlayResizeObserver = new ResizeObserver(updateUnderlayOverlap)
  const target = viewMode.value === 'text' ? scrollEl.value : liveTermRef.value?.getViewportEl?.()
  if (target) underlayResizeObserver.observe(target)
  for (const el of props.underlayEls ?? []) {
    if (el.isConnected) underlayResizeObserver.observe(el)
  }
  updateUnderlayOverlap()
}

watch([() => term.fullscreen, () => props.underlayEls, viewMode], () => {
  void nextTick(syncUnderlayObserver)
})

// Keep screen awake while viewing a Core terminal (respects device wake lock setting).
useWakeLockSession()

const activeScreenSource = computed(() => {
  if (viewMode.value !== 'text' && liveScreenText.value) return liveScreenText.value
  return contentEntry.value?.text || ''
})

const secretPromptLine = computed(() => {
  const src = activeScreenSource.value
  if (!src) return ''
  const line = lastNonEmptyLine(src)
  return isSecretPrompt(line) ? line : ''
})

const passwordPromptDetected = computed(() => secretPromptLine.value !== '')

const title = computed(() => (session.value ? coreSessionTitle(session.value) : props.sessionId))
const subTitle = computed(() => {
  const s = session.value
  if (!s) return props.sessionId
  const parts: string[] = []
  const loc = s.space_label
    ? (s.tab_label ? `${s.space_label} / ${s.tab_label}` : s.space_label)
    : coreCwdBase(s)
  if (loc) parts.push(loc)
  if (s.branch) parts.push(`⎇ ${s.branch}`)
  if (s.native_address) parts.push(s.native_address)
  if (s.machine_id && s.machine_id !== 'local') parts.push(s.machine_id)
  return parts.join(' · ') || props.sessionId
})

const coreTransport = createCoreTerminalTransport({
  sessionId: () => props.sessionId,
  isLiveInteractiveOpen: () => isLiveInteractiveOpen.value,
  liveScreenText: () => activeScreenSource.value,
  liveBracketedPaste: () => liveBracketedPaste.value,
  sendLiveKey: (key) => Boolean(liveTermRef.value?.sendKeyName(key)),
})

const isAgentMode = computed(() => coreTransport.meta.value.kind === 'agent')
const showStatusBadge = computed(() => isAgentMode.value || isFinished.value || isBlocked.value)

function liveChord(id: string, name: string) {
  void shortcutVersion.value
  if (!isShortcutActive(id)) return name
  const chord = shortcutChord(id)
  return chord ? `${name} (${chord})` : name
}
const fileTitle = computed(() => liveChord('term.files', 'Files'))
const diffTitle = computed(() => liveChord('term.diff', conn.hasFeature('git-commit') ? 'Git status' : 'Diff'))
const todoTitle = computed(() => liveChord('term.todo', 'Todo'))
const searchTitle = computed(() => liveChord('term.find', 'Search output'))
const historyTitle = computed(() => liveChord('term.history', 'Input history'))

function resolveInitialViewMode(): CoreViewMode {
  return canAttach.value ? preferredViewMode.value : 'text'
}

function syncZoomBinding() {
  const next = viewMode.value === 'text' ? scrollEl.value : (liveTermRef.value?.getViewportEl?.() ?? null)
  if (next === boundZoomEl) return
  if (boundZoomEl) zoom.unbind(boundZoomEl)
  boundZoomEl = next
  activeZoomEl.value = next
  if (next) zoom.bind(next)
}

function toggleZoom() {
  zoom.setZoom(zoomed.value ? 1 : 1.5)
}

function onToggleFullscreen() {
  term.toggleFullscreen()
}

function setActiveSearchHit(index: number, scroll = false) {
  if (viewMode.value === 'text') textAnsiRef.value?.setActiveHit(index, scroll)
  else liveTermRef.value?.setActiveHit?.(index, scroll)
}

watch(searchQuery, (q) => {
  if (searchDebounce) clearTimeout(searchDebounce)
  if (!q) {
    appliedQuery.value = ''
    hitCount.value = 0
    return
  }
  searchDebounce = setTimeout(() => {
    pendingJump = true
    appliedQuery.value = q
  }, 120)
})

function openSearch() {
  if (searchOpen.value) {
    searchRef.value?.focus()
    return
  }
  searchOpen.value = true
  pendingJump = true
  if (viewMode.value === 'text' && deepLoadedFor !== props.sessionId && session.value) {
    deepLoadedFor = props.sessionId
    coreStore.requestRead(props.sessionId, SEARCH_LINES)
  }
  void nextTick(() => searchRef.value?.focus())
}

function closeSearch() {
  if (searchDebounce) clearTimeout(searchDebounce)
  searchOpen.value = false
  searchQuery.value = ''
  appliedQuery.value = ''
  hitCount.value = 0
  hitIndex.value = 0
  pendingJump = false
}

function onHits(n: number) {
  hitCount.value = n
  if (!n) {
    hitIndex.value = 0
    return
  }
  if (pendingJump) {
    pendingJump = false
    hitIndex.value = n - 1
    setActiveSearchHit(hitIndex.value, true)
  } else {
    hitIndex.value = Math.min(hitIndex.value, n - 1)
  }
}

function stepHit(delta: number) {
  const n = hitCount.value
  if (!n) return
  hitIndex.value = (hitIndex.value + delta + n) % n
  setActiveSearchHit(hitIndex.value, true)
}

function toggleTodo() {
  showHistory.value = false
  showTodo.value = !showTodo.value
}

function onTodoFill(text: string) {
  coreTransport.requestFill(text)
  showTodo.value = false
}

function closeMenu() {
  showMenu.value = false
}

function onCloseTodoPanel() {
  showTodo.value = false
}

function termFindOk(): boolean {
  if (files.preview) return false
  const active = document.activeElement
  return !active || active === document.body || !!rootEl.value?.contains(active)
}

function inputHasSelection(e: KeyboardEvent): boolean {
  const t = e.target
  if ((t instanceof HTMLInputElement || t instanceof HTMLTextAreaElement) && t.selectionStart !== t.selectionEnd) return true
  const sel = window.getSelection()
  return !!sel && !sel.isCollapsed && sel.toString().length > 0
}

function focusPrompt() {
  if (isAgentMode.value) termInputEl.value?.focusInput()
  else shellKeysEl.value?.focusInput()
}

function insertSlash() {
  if (isAgentMode.value) termInputEl.value?.insertText('/')
  else shellKeysEl.value?.insertText('/')
}

function onOpenFile(payload: { path: string; line: number | null }) {
  emit('openFile', { ...payload, sessionId: props.sessionId })
}

function bindCoreShortcuts() {
  ensureShellShortcuts()
  shellActions.active = () => !isAgentMode.value && Boolean(shellKeysEl.value?.isFocused?.())
  shellActions.interrupt = (e) => {
    if (inputHasSelection(e)) return false
    coreTransport.sendKey('Ctrl+c')
    shellKeysEl.value?.clearInput?.()
    return true
  }
  shellActions.eof = (e) => {
    if (inputHasSelection(e)) return false
    coreTransport.sendKey('Ctrl+d')
    return true
  }
  shellActions.clear = (e) => {
    if (inputHasSelection(e)) return false
    coreTransport.sendKey('Ctrl+l')
    return true
  }
  const add = (def: Parameters<typeof register>[0]) => offShortcuts.push(register(def))
  add({ id: 'term.find', label: 'Search output', scope: 'global', key: 'f', mod: true, browserTab: 'blocked', blockedNote: 'In a normal browser tab, Ctrl/⌘+F is the browser find. Use the ⌕ search button', when: termFindOk, run: () => openSearch() })
  add({ id: 'term.history', label: 'Input history', scope: 'terminal', key: 'r', mod: true, browserTab: 'blocked', blockedNote: 'In a normal browser tab, Ctrl/⌘+R reloads the page. Use the history button', when: () => termFindOk() && !isTextInput(document.activeElement) && !isFinished.value, run: () => openHistory() })
  add({ id: 'term.insert', label: 'Focus the input', scope: 'terminal', key: 'i', when: () => !isFinished.value, run: () => focusPrompt() })
  add({ id: 'term.slash', label: 'Focus the input and type /', scope: 'terminal', key: '/', when: () => !isFinished.value, run: () => insertSlash() })
  add({ id: 'term.files', label: 'File tree', scope: 'terminal', key: 'e', when: () => canOpenFiles.value && !!session.value, run: () => { if (session.value) emit('openFiles', session.value) } })
  add({ id: 'term.diff', label: 'Git Diff', scope: 'terminal', key: 'g', when: () => canOpenGit.value && !!session.value, run: () => { if (session.value) emit('openGit', session.value) } })
  add({ id: 'term.todo', label: 'Todo', scope: 'terminal', key: 't', run: () => toggleTodo() })
}

watch(
  () => props.sessionId,
  (id) => {
    liveScreenText.value = ''
    liveBracketedPaste.value = false
    showHistory.value = false
    showTodo.value = false
    showMenu.value = false
    deepLoadedFor = ''
    closeSearch()
    viewMode.value = resolveInitialViewMode()
    coreStore.openSession(id)
  },
  { immediate: true },
)

watch(viewMode, (mode) => {
  if (mode !== 'interactive') {
    liveBracketedPaste.value = false
  }
  if (mode === 'text') {
    liveScreenText.value = ''
  }
  void nextTick(syncZoomBinding)
})

// Auto-refresh screen and sync attach availability when turn or status changes.
watch(
  () => [
    session.value?.turn,
    session.value?.agent_state,
    session.value?.terminal_state,
    canAttach.value,
    conn.hasLiveHello,
    coreStore.hasSnapshot,
  ] as const,
  ([, , , attachable, liveHello, hasSnapshot], prev) => {
    const wasAttachable = prev?.[3] ?? false
    const hadSnapshot = prev?.[5] ?? false
    if (!attachable && viewMode.value !== 'text') {
      // Only fall back to Text mode when the session genuinely finished or a
      // live server hello confirmed attach is unavailable — never on a
      // transient WebSocket disconnect, so CoreLiveTerminal stays mounted and
      // resumes in-place without flashing Text mode or resizing the PTY.
      if (isFinished.value || liveHello) {
        viewMode.value = 'text'
      }
    } else if (attachable && (!wasAttachable || (hasSnapshot && !hadSnapshot))) {
      if (viewMode.value === 'text' && preferredViewMode.value !== 'text') {
        viewMode.value = preferredViewMode.value
      } else if (viewMode.value !== 'text') {
        const st = attachState.value?.status
        if (st === 'closed' || st === 'error') {
          liveTermRef.value?.reconnect?.()
        }
      }
    }
    if (session.value && liveHello && (viewMode.value === 'text' || isBlocked.value)) {
      coreStore.requestRead(props.sessionId)
    }
  },
)

// Scroll to bottom when new text arrives — only when the reader was already
// near the bottom, so reviewing earlier output isn't yanked away.
function onTextScroll() {
  const el = scrollEl.value
  if (!el) return
  const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight <= 32
  textStickBottom = atBottom
  if (atBottom) {
    textHasNewOutput.value = false
  }
}

function jumpTextToBottom() {
  textStickBottom = true
  textHasNewOutput.value = false
  const el = scrollEl.value
  if (el) el.scrollTop = el.scrollHeight
}

function syncTextScrollObserver() {
  textScrollResize?.disconnect()
  textScrollResize = null
  const el = scrollEl.value
  if (!el || typeof ResizeObserver === 'undefined') return
  textScrollResize = new ResizeObserver(() => {
    if (textStickBottom) el.scrollTop = el.scrollHeight
  })
  textScrollResize.observe(el)
}

watch(scrollEl, () => {
  syncTextScrollObserver()
})

watch(formattedText, async (nextVal, prevVal) => {
  const el = scrollEl.value
  const nearBottom = !el || el.scrollHeight - el.scrollTop - el.clientHeight <= 32
  textStickBottom = nearBottom
  if (!nearBottom && prevVal && nextVal !== prevVal) {
    textHasNewOutput.value = true
    return
  }
  textHasNewOutput.value = false
  await nextTick()
  const cur = scrollEl.value
  if (cur && (cur === el || !el) && nearBottom) {
    cur.scrollTop = cur.scrollHeight
  }
})

function startPoll() {
  if (pollTimer) return
  pollTimer = setInterval(() => {
    if (props.sessionId && session.value && !isFinished.value && conn.status === 'connected') {
      // While attached, still poll occasionally if blocked so verified approval
      // metadata stays synced, otherwise skip redundant text polling.
      if (viewMode.value === 'text' || isBlocked.value) {
        coreStore.requestRead(props.sessionId)
      }
    }
  }, 4000)
}

function stopPoll() {
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

function onVisibility() {
  if (document.hidden) {
    stopPoll()
    return
  }
  if (props.sessionId && session.value && !isFinished.value && conn.hasLiveHello) {
    if (viewMode.value !== 'text' && canAttach.value) {
      const st = attachState.value?.status
      if (st === 'closed' || st === 'error') liveTermRef.value?.reconnect?.()
    } else if (viewMode.value === 'text') {
      coreStore.requestRead(props.sessionId)
    }
  }
  startPoll()
}

onMounted(() => {
  syncZoomBinding()
  syncTextScrollObserver()
  syncUnderlayObserver()
  bindCoreShortcuts()
  document.addEventListener('click', closeMenu)
  document.addEventListener('close-todo-panel', onCloseTodoPanel)
  document.addEventListener('visibilitychange', onVisibility)
  window.addEventListener('resize', updateUnderlayOverlap)
  startPoll()
})

onUnmounted(() => {
  stopPoll()
  if (searchDebounce) clearTimeout(searchDebounce)
  if (boundZoomEl) {
    zoom.unbind(boundZoomEl)
    boundZoomEl = null
  }
  textScrollResize?.disconnect()
  textScrollResize = null
  underlayResizeObserver?.disconnect()
  underlayResizeObserver = null
  document.removeEventListener('click', closeMenu)
  document.removeEventListener('close-todo-panel', onCloseTodoPanel)
  document.removeEventListener('visibilitychange', onVisibility)
  window.removeEventListener('resize', updateUnderlayOverlap)
  offShortcuts.forEach((fn) => fn())
  offShortcuts = []
  shellActions.active = () => false
  shellActions.interrupt = () => false
  shellActions.eof = () => false
  shellActions.clear = () => false
})

function setViewMode(mode: CoreViewMode) {
  if (mode !== 'text' && !canAttach.value) return
  preferredViewMode.value = mode
  saveCoreViewMode(mode)
  viewMode.value = mode
  if (mode === 'text') {
    coreStore.requestRead(props.sessionId)
  }
}

function onLiveScreenChange(payload: {
  visibleText: string
  cols: number
  rows: number
  bracketedPaste: boolean
  appCursorKeys: boolean
}) {
  liveScreenText.value = payload.visibleText
  liveBracketedPaste.value = payload.bracketedPaste
}

function refresh() {
  if (!session.value) return
  if (viewMode.value !== 'text') {
    liveTermRef.value?.reconnect?.()
  }
  coreStore.requestRead(props.sessionId, 500)
}

function openHistory() {
  if (coreTransport.meta.value.readonly) return
  showTodo.value = false
  showHistory.value = true
}

function pickHistory(cmd: string) {
  showHistory.value = false
  coreTransport.requestFill(cmd, 'replace')
}
</script>

<template>
  <section ref="rootEl" class="core-view" :class="{ fullscreen: term.fullscreen }" aria-label="Core session" :aria-busy="isLoading">
    <header class="term-head">
      <button type="button" class="icon-btn" aria-label="Back to list" title="Back" @click="emit('back')">‹</button>
      <div class="term-title">
        <span class="name" :class="[conn.status, { loading: isLoading }]">{{ title }}</span>
        <span class="pane-id" :title="subTitle">{{ subTitle }}</span>
      </div>
      <span
        v-if="showStatusBadge"
        class="status-badge"
        :class="[stateMeta.tone, { clickable: canMarkDone }]"
        :role="canMarkDone ? 'button' : undefined"
        :tabindex="canMarkDone ? 0 : undefined"
        :title="canMarkDone ? 'Click to mark as idle' : undefined"
        @click="canMarkDone && markDone()"
        @keydown.enter.prevent="canMarkDone && markDone()"
        @keydown.space.prevent="canMarkDone && markDone()"
      >
        <i class="dot"></i>{{ stateMeta.label }}
      </span>

      <button
        v-if="zoomed"
        type="button"
        class="zoom-chip"
        :aria-label="`Zoom ${zoom.percent.value}%, reset to 100%`"
        title="Reset zoom to 100%"
        @click="zoom.setZoom(1)"
      >{{ zoom.percent.value }}%</button>

      <!-- Desktop / wide: show mode switch + action icons inline (aligned with TermView) -->
      <div class="head-actions desktop-only">
        <div
          v-if="canAttach"
          class="core-mode-switch"
          role="group"
          aria-label="Core terminal view mode"
        >
          <button
            type="button"
            class="mode-btn"
            :class="{ active: viewMode === 'observe' }"
            :aria-pressed="viewMode === 'observe'"
            @click="setViewMode('observe')"
          >
            Observe
          </button>
          <button
            type="button"
            class="mode-btn"
            :class="{ active: viewMode === 'interactive' }"
            :aria-pressed="viewMode === 'interactive'"
            @click="setViewMode('interactive')"
          >
            Live
          </button>
          <button
            type="button"
            class="mode-btn"
            :class="{ active: viewMode === 'text' }"
            :aria-pressed="viewMode === 'text'"
            @click="setViewMode('text')"
          >
            Text
          </button>
        </div>
        <button
          v-if="canOpenFiles && session"
          type="button"
          class="icon-btn"
          aria-label="Browse files"
          :title="fileTitle"
          @click.stop="emit('openFiles', session)"
        ><TermIcon name="files" /></button>
        <button
          v-if="canOpenGit && session"
          type="button"
          class="icon-btn"
          aria-label="Git diff"
          :title="diffTitle"
          @click.stop="emit('openGit', session)"
        ><TermIcon name="diff" /></button>
        <button
          type="button"
          class="icon-btn"
          :class="{ active: hasTodo }"
          aria-label="Todo notes"
          :title="todoTitle"
          @click="toggleTodo"
        ><TermIcon name="todo" /></button>
        <button
          type="button"
          class="icon-btn"
          :class="{ active: searchOpen }"
          aria-label="Search output"
          :title="searchTitle"
          :aria-pressed="searchOpen"
          @click="searchOpen ? closeSearch() : openSearch()"
        ><TermIcon name="search" /></button>
        <button
          type="button"
          class="icon-btn"
          :class="{ active: showHistory }"
          aria-label="Input history"
          :title="historyTitle"
          :aria-pressed="showHistory"
          :disabled="!session || isFinished"
          @click="showHistory ? (showHistory = false) : openHistory()"
        ><TermIcon name="history" /></button>
        <button
          type="button"
          class="icon-btn"
          :class="{ active: term.fullscreen }"
          aria-label="Toggle fullscreen"
          title="Fullscreen"
          :aria-pressed="term.fullscreen"
          @click="onToggleFullscreen"
        ><TermIcon name="fullscreen" /></button>
        <button
          type="button"
          class="icon-btn"
          aria-label="Refresh output"
          title="Refresh"
          :disabled="!session"
          @click="refresh"
        ><TermIcon name="refresh" /></button>
        <button
          v-if="!isDesktop"
          type="button"
          class="icon-btn"
          aria-label="Open settings"
          title="Settings"
          @click="emit('openSettings')"
        ><TermIcon name="settings" /></button>
      </div>

      <!-- Mobile: collapse mode switch + actions into dropdown menu (aligned with TermView) -->
      <div class="head-actions mobile-only">
        <button
          type="button"
          class="icon-btn"
          :class="{ active: showMenu }"
          aria-label="More actions"
          title="More"
          aria-haspopup="menu"
          :aria-expanded="showMenu"
          @click.stop="showMenu = !showMenu"
        ><TermIcon name="more" /></button>
        <div v-if="showMenu" class="head-menu" role="menu" aria-label="Terminal actions" @click.stop>
          <template v-if="canAttach">
            <div class="head-menu-mode" role="group" aria-label="Core terminal view mode">
              <button
                type="button"
                role="menuitemradio"
                class="menu-mode-btn"
                :class="{ active: viewMode === 'observe' }"
                :aria-checked="viewMode === 'observe'"
                @click="setViewMode('observe'); showMenu = false"
              >Observe</button>
              <button
                type="button"
                role="menuitemradio"
                class="menu-mode-btn"
                :class="{ active: viewMode === 'interactive' }"
                :aria-checked="viewMode === 'interactive'"
                @click="setViewMode('interactive'); showMenu = false"
              >Live</button>
              <button
                type="button"
                role="menuitemradio"
                class="menu-mode-btn"
                :class="{ active: viewMode === 'text' }"
                :aria-checked="viewMode === 'text'"
                @click="setViewMode('text'); showMenu = false"
              >Text</button>
            </div>
            <div class="head-menu-sep" role="separator"></div>
          </template>
          <button
            v-if="canOpenFiles && session"
            type="button"
            role="menuitem"
            aria-label="Browse files"
            @click.stop="emit('openFiles', session); showMenu = false"
          ><TermIcon name="files" />Files</button>
          <button
            v-if="canOpenGit && session"
            type="button"
            role="menuitem"
            aria-label="Git diff"
            @click.stop="emit('openGit', session); showMenu = false"
          ><TermIcon name="diff" />Diff</button>
          <button
            type="button"
            role="menuitem"
            aria-label="Todo notes"
            :class="{ active: hasTodo }"
            @click="toggleTodo(); showMenu = false"
          ><TermIcon name="todo" />Todo</button>
          <button
            type="button"
            role="menuitem"
            aria-label="Search output"
            :class="{ active: searchOpen }"
            @click="searchOpen ? closeSearch() : openSearch(); showMenu = false"
          ><TermIcon name="search" />Search</button>
          <button
            type="button"
            role="menuitem"
            aria-label="Input history"
            :class="{ active: showHistory }"
            :disabled="!session || isFinished"
            @click="showHistory ? (showHistory = false) : openHistory(); showMenu = false"
          ><TermIcon name="history" />History</button>
          <button
            type="button"
            role="menuitem"
            :aria-label="`Toggle zoom (now ${zoom.percent.value}%)`"
            :class="{ active: zoomed }"
            @click="toggleZoom(); showMenu = false"
          ><TermIcon name="zoom" />Zoom<span class="menu-val">{{ zoom.percent.value }}%</span></button>
          <button
            type="button"
            role="menuitemcheckbox"
            aria-label="Toggle fullscreen"
            :class="{ active: term.fullscreen }"
            :aria-checked="term.fullscreen"
            @click="onToggleFullscreen(); showMenu = false"
          ><TermIcon name="fullscreen" />Fullscreen</button>
          <button
            type="button"
            role="menuitem"
            aria-label="Refresh output"
            :disabled="!session"
            @click="refresh(); showMenu = false"
          ><TermIcon name="refresh" />Refresh</button>
          <button
            v-if="!isDesktop"
            type="button"
            role="menuitem"
            aria-label="Open settings"
            @click="emit('openSettings'); showMenu = false"
          ><TermIcon name="settings" />Settings</button>
        </div>
      </div>
    </header>

    <div v-if="sourceStatus && sourceStatus.health !== 'ready'" class="core-banner warn" role="status">
      Core source <strong>{{ sourceStatus.instance_id }}</strong> is {{ sourceStatus.health }}
      <span v-if="sourceStatus.detail">({{ sourceStatus.detail }})</span>
    </div>

    <div v-if="isBlocked" class="core-banner blocked" role="status">
      <strong>Agent blocked: action required</strong>
      <span v-if="session?.raw_status?.msg"> — {{ session.raw_status.msg }}</span>
      <span v-if="!verifiedApproval" class="banner-hint">Use the keys below or send a reply to continue in this terminal.</span>
    </div>

    <div v-if="isFinished" class="core-banner info core-banner-row" role="status">
      <span>
        Terminal process exited
        <template v-if="session?.exit_code !== undefined && session?.exit_code !== null">
          (exit code {{ session.exit_code }})
        </template>
        <template v-else-if="session?.reason"> ({{ session.reason }})</template>.
        Output remains readable; input is disabled.
      </span>
      <button
        v-if="canRemove"
        type="button"
        class="banner-danger-btn"
        :disabled="removing"
        @click="removeCurrentSession"
      >
        {{ removing ? 'Deleting…' : 'Delete session' }}
      </button>
    </div>

    <div v-if="isRemoved" class="core-banner warn" role="status">
      This Core session was removed or is no longer reported by its Core daemon.
    </div>

    <div v-if="viewMode === 'text' && contentEntry && (!contentEntry.complete || contentEntry.how === 'stitched')" class="core-banner info" role="status">
      Showing partial or stitched output ({{ contentEntry.how }}<template v-if="contentEntry.why"> · {{ contentEntry.why }}</template>).
      Use <strong>Refresh</strong> to re-read or open the full terminal in Core.
    </div>

    <div v-if="passwordPromptDetected && !isLiveInteractiveOpen" class="core-banner secret" role="alert">
      <strong>Password prompt detected.</strong>
      <template v-if="viewMode === 'interactive'">
        Live Attach is not connected. Reconnect to continue securely. Or use
        <code>hc attach {{ session?.native_address || sessionId }}</code> / <strong>herdr-app</strong>.
      </template>
      <template v-else>
        Remote password entry requires Live Attach. In a terminal, run
        <code>hc attach {{ session?.native_address || sessionId }}</code>
        or enter it in the <strong>herdr-app</strong> desktop app.
      </template>
      <button
        v-if="canAttach && viewMode !== 'interactive'"
        type="button"
        class="secret-switch-btn"
        @click="setViewMode('interactive')"
      >
        Switch to Live Attach
      </button>
    </div>

    <div class="core-main">
      <CoreLiveTerminal
        v-if="viewMode !== 'text'"
        ref="liveTermRef"
        :session-id="sessionId"
        :mode="viewMode"
        :initial-cols="session?.cols || 80"
        :initial-rows="session?.rows || 24"
        :valid-paths="canOpenFiles ? undefined : []"
        :highlight="searchOpen ? appliedQuery : ''"
        :zoom="zoom.zoom.value"
        :fullscreen="term.fullscreen"
        :underlay-overlap="effectiveUnderlayOverlap"
        @screen-change="onLiveScreenChange"
        @open-file="onOpenFile"
        @hits="onHits"
      />

      <div v-else ref="scrollEl" class="core-reader-wrap" @scroll.passive="onTextScroll">
        <div v-if="coreStore.loading && !formattedText && !isRemoved" class="term-loading" aria-live="polite">
          <span class="bar"></span>
          <span class="bar"></span>
          <span class="bar"></span>
        </div>
        <AnsiStream
          v-else
          ref="textAnsiRef"
          class="core-reader"
          :raw="formattedText || '(No output yet)'"
          :valid-paths="canOpenFiles ? undefined : []"
          :highlight="searchOpen ? appliedQuery : ''"
          :zoom="zoom.zoom.value"
          :fullscreen="term.fullscreen"
          :underlay-overlap="effectiveUnderlayOverlap"
          @open-file="onOpenFile"
          @hits="onHits"
        />
      </div>

      <button
        v-if="viewMode === 'text' && textHasNewOutput"
        type="button"
        class="new-output"
        aria-label="Jump to new output"
        title="Jump to new output"
        @click="jumpTextToBottom"
      >↓ new output</button>

      <FindBar
        v-if="searchOpen"
        ref="searchRef"
        v-model="searchQuery"
        label="output"
        :current="hitCount ? hitIndex + 1 : 0"
        :total="hitCount"
        :capped="hitCount >= MAX_HITS"
        @next="stepHit(1)"
        @prev="stepHit(-1)"
        @close="closeSearch"
      />
    </div>

    <TermInput
      v-if="isAgentMode"
      ref="termInputEl"
      :transport="coreTransport"
      @edit="emit('editCommands', 'skills')"
      @history="openHistory"
    />
    <ShellKeys
      v-else
      ref="shellKeysEl"
      :transport="coreTransport"
      @edit="emit('editCommands', 'shell_cmds')"
      @history="openHistory"
    />

    <HistoryPanel
      v-if="showHistory"
      :where="coreTransport.meta.value.where"
      :default-kind="isAgentMode ? 'ag' : 'sh'"
      @pick="pickHistory"
      @close="showHistory = false"
    />
    <TodoPanel
      v-if="showTodo"
      :binding="todoBinding"
      :title="`todo · ${todoBinding.workspace_label || todoBinding.workspace_id}`"
      @close="showTodo = false"
      @fill="onTodoFill"
    />
  </section>
</template>

<style scoped>
.core-view {
  display: flex;
  flex-direction: column;
  flex: 1;
  min-height: 0;
  color: var(--text);
}
.core-view.fullscreen {
  position: fixed;
  inset: 0;
  z-index: 60;
  background: var(--term-bg);
}
:global(html.vv-active) .core-view.fullscreen {
  top: var(--vv-top, 0px);
  bottom: auto;
  height: var(--vvh, 100dvh);
}
.term-head {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 12px;
  border-bottom: var(--ui-bw, 1px) solid var(--border);
  background: var(--surface);
  flex-shrink: 0;
  position: relative;
  z-index: 10;
}
.term-title {
  flex: 1;
  min-width: 0;
}
.term-title .name {
  display: block;
  font-weight: 700;
  font-size: var(--text-md);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.term-title .name.connected { color: var(--green); }
.term-title .name.connecting { color: var(--orange); animation: pulse 1.6s ease-in-out infinite; }
.term-title .name.disconnected { color: var(--red); }
.term-title .name.loading { color: var(--green); animation: pulse 1.6s ease-in-out infinite; }
.term-title .pane-id {
  display: block;
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  color: var(--faint);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  margin-top: 1px;
}

.status-badge {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  text-transform: uppercase;
  letter-spacing: 0.1em;
  padding: 4px 10px;
  border-radius: 999px;
  border: var(--ui-bw, 1px) solid var(--border);
  color: var(--muted);
  flex-shrink: 0;
}
.status-badge .dot { width: 6px; height: 6px; border-radius: 50%; background: var(--faint); }
.status-badge.working { color: var(--orange); border-color: var(--orange-border, rgba(251, 146, 60, 0.4)); background: var(--orange-soft); }
.status-badge.working .dot { background: var(--orange); animation: pulse 1.6s ease-in-out infinite; }
.status-badge.blocked,
.status-badge.error { color: var(--red); border-color: var(--red-border, rgba(248, 113, 113, 0.4)); background: var(--red-soft); }
.status-badge.blocked .dot,
.status-badge.error .dot { background: var(--red); animation: pulse 0.85s ease-in-out infinite; }
.status-badge.done { color: var(--green); border-color: var(--green-border, rgba(52, 211, 153, 0.4)); background: var(--green-soft); }
.status-badge.done .dot { background: var(--green); }
.status-badge.clickable { cursor: pointer; transition: filter 0.15s; }
.status-badge.clickable:hover { filter: brightness(1.15); }
.status-badge.recovered { color: var(--blue); border-color: var(--blue-border, rgba(96, 165, 250, 0.4)); background: var(--blue-soft); }
.status-badge.recovered .dot { background: var(--blue); }
.status-badge.exited { color: var(--muted); opacity: 0.85; }

.icon-btn {
  font-family: var(--font-mono);
  font-size: var(--text-md);
  line-height: 1;
  color: var(--muted);
  background: var(--surface-2);
  border: var(--ui-bw, 1px) solid var(--border);
  border-radius: var(--radius);
  width: 32px;
  height: 32px;
  display: grid;
  place-items: center;
  transition: color 0.15s, background 0.15s, transform 0.1s;
  flex-shrink: 0;
}
.icon-btn:hover:not(:disabled) { color: var(--text); background: var(--surface-3); }
.icon-btn:active:not(:disabled) { transform: scale(0.92); }
.icon-btn.active { color: var(--blue); border-color: var(--blue-border, rgba(96, 165, 250, 0.5)); background: var(--blue-soft); }
.icon-btn:disabled { opacity: 0.45; cursor: not-allowed; }

.head-actions { display: flex; align-items: center; gap: 6px; flex-shrink: 0; }
.desktop-only { display: flex; }
.mobile-only { display: none; position: relative; }
.head-menu {
  position: absolute;
  top: calc(100% + 4px);
  right: 0;
  z-index: 100;
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding: 4px;
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  box-shadow: var(--shadow-2);
  min-width: 176px;
  animation: view-in 0.15s ease both;
}
.head-menu > button {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 12px;
  font-family: var(--font-mono);
  font-size: var(--text-sm);
  color: var(--text-dim);
  background: transparent;
  border: none;
  border-radius: var(--radius);
  text-align: left;
  white-space: nowrap;
}
.head-menu > button:hover:not(:disabled) { background: var(--surface-2); color: var(--text); }
.head-menu > button.active { color: var(--blue); }
.head-menu > button:disabled { opacity: 0.45; cursor: not-allowed; }
.menu-val { margin-left: auto; padding-left: 12px; font-size: var(--text-2xs); color: var(--muted); }
.head-menu > button.active .menu-val { color: var(--blue); }

.head-menu-mode {
  display: grid;
  grid-template-columns: repeat(3, 1fr);
  gap: 2px;
  padding: 2px;
  margin: 2px 4px;
  background: var(--surface-2);
  border: 1px solid var(--border);
  border-radius: var(--radius);
}
.menu-mode-btn {
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 5px 6px;
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  color: var(--muted);
  background: transparent;
  border: none;
  border-radius: calc(var(--radius) - 2px);
  cursor: pointer;
  white-space: nowrap;
}
.menu-mode-btn:hover { color: var(--text); }
.menu-mode-btn.active {
  background: var(--blue-soft);
  color: var(--blue);
  font-weight: 700;
}
.head-menu-sep {
  height: 1px;
  background: var(--border);
  margin: 3px 4px;
}

.zoom-chip {
  flex-shrink: 0;
  height: 24px;
  padding: 0 8px;
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  color: var(--blue);
  background: var(--blue-soft);
  border: var(--ui-bw, 1px) solid var(--blue-border, rgba(96, 165, 250, 0.5));
  border-radius: 999px;
}
.zoom-chip:hover { filter: brightness(1.15); }

@media (max-width: 639px) {
  .desktop-only { display: none; }
  .mobile-only { display: flex; }
}

.core-banner {
  padding: 8px 14px;
  font-size: var(--text-xs);
  border-bottom: 1px solid var(--border);
  flex-shrink: 0;
}
.core-banner.warn { background: var(--orange-soft, rgba(251, 146, 60, 0.12)); color: var(--text); }
.core-banner.blocked { background: var(--red-soft, rgba(248, 113, 113, 0.14)); color: var(--text); }
.core-banner.secret { background: var(--red-soft, rgba(248, 113, 113, 0.18)); color: var(--text); }
.core-banner.info { background: var(--surface-2); color: var(--text-dim); }
.core-banner-row {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 8px;
}
.banner-danger-btn {
  padding: 2px 9px;
  border-radius: var(--radius);
  border: 1px solid var(--red-border, rgba(248, 113, 113, 0.5));
  background: var(--red-soft);
  color: var(--red);
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  font-weight: 600;
  cursor: pointer;
  flex-shrink: 0;
}
.banner-danger-btn:hover:not(:disabled) { filter: brightness(1.12); }
.banner-danger-btn:disabled { opacity: 0.5; cursor: not-allowed; }
.banner-hint { margin-left: 6px; color: var(--muted); }

.core-main {
  position: relative;
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
}
.core-reader-wrap {
  flex: 1;
  min-height: 0;
  overflow: auto;
  padding: 14px 16px;
  background:
    radial-gradient(50% 150% at 50% 0%, #60a5fa0a, var(--term-bg) 70%),
    var(--term-bg);
  font-size: calc(12.5px * var(--term-zoom, 1));
}
@media (min-width: 900px) {
  .core-reader-wrap { font-size: calc(14px * var(--term-zoom, 1)); }
}
@media (min-width: 1800px) {
  .core-reader-wrap { font-size: calc(14.5px * var(--term-zoom, 1)); }
}
.term-loading { display: flex; flex-direction: column; gap: 9px; padding-top: 6px; }
.term-loading .bar {
  height: 11px;
  border-radius: 3px;
  background: linear-gradient(90deg, var(--surface-2) 25%, var(--surface-3) 50%, var(--surface-2) 75%);
  background-size: 200% 100%;
  animation: shimmer 1.3s linear infinite;
}
.term-loading .bar:nth-child(1) { width: 82%; }
.term-loading .bar:nth-child(2) { width: 64%; animation-delay: 0.12s; }
.term-loading .bar:nth-child(3) { width: 73%; animation-delay: 0.24s; }

@keyframes pulse { 0%, 100% { opacity: 0.4; } 50% { opacity: 0.8; } }
.new-output {
  position: absolute;
  left: 50%;
  bottom: 12px;
  transform: translateX(-50%);
  z-index: 5;
  padding: 5px 12px;
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  color: var(--blue);
  background: var(--surface);
  border: var(--ui-bw, 1px) solid var(--blue-border, rgba(96, 165, 250, 0.5));
  border-radius: 999px;
  box-shadow: var(--shadow-2);
  cursor: pointer;
}
.new-output:hover { background: var(--blue-soft); }

.core-mode-switch {
  display: inline-flex;
  align-items: stretch;
  height: 32px;
  flex-shrink: 0;
  border: var(--ui-bw, 1px) solid var(--border);
  border-radius: var(--radius);
  overflow: hidden;
  background: var(--surface-2);
}
.mode-btn {
  padding: 0 8px;
  border: none;
  background: transparent;
  color: var(--muted);
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  cursor: pointer;
}
.mode-btn:hover { color: var(--text); }
.mode-btn.active {
  background: var(--blue-soft);
  color: var(--blue);
  font-weight: 700;
}
.secret-switch-btn {
  margin-left: 8px;
  padding: 2px 8px;
  border-radius: var(--radius);
  border: 1px solid var(--blue);
  background: var(--surface);
  color: var(--blue);
  font-size: var(--text-2xs);
  cursor: pointer;
}
</style>
