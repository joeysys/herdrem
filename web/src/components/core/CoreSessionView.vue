<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import {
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
import { useTerminalStore } from '../../stores/terminal'
import { useTodoStore } from '../../stores/todo'
import { createCoreTerminalTransport } from '../../composables/coreTerminalTransport'
import { useLayoutMode } from '../../composables/useLayoutMode'
import { useTermZoom } from '../../composables/useTermZoom'
import { isShortcutActive, isTextInput, register, shortcutChord, shortcutVersion } from '../../composables/useShortcuts'
import { MAX_HITS } from '../../utils/domHighlight'
import { isSecretPrompt, lastNonEmptyLine } from '../../utils/secret'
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
}>()

const emit = defineEmits<{
  back: []
  openFiles: [session: CoreSession]
  openGit: [session: CoreSession]
  editCommands: [section: 'shell_cmds' | 'skills' | 'agent_cmds']
  openSettings: []
}>()

const coreStore = useCoreSessionsStore()
const conn = useConnectionStore()
const files = useFilesStore()
const term = useTerminalStore()
const todo = useTodoStore()
const { isDesktop } = useLayoutMode()

const rootEl = ref<HTMLElement | null>(null)
const scrollEl = ref<HTMLElement | null>(null)
const activeZoomEl = ref<HTMLElement | null>(null)
const zoom = useTermZoom(activeZoomEl)
const liveTermRef = ref<InstanceType<typeof CoreLiveTerminal> | null>(null)
const textAnsiRef = ref<InstanceType<typeof AnsiStream> | null>(null)
const searchRef = ref<InstanceType<typeof FindBar> | null>(null)

const preferredViewMode = ref<CoreViewMode>(loadCoreViewMode())
const viewMode = ref<CoreViewMode>('text')
const liveScreenText = ref('')
const liveBracketedPaste = ref(false)
const showHistory = ref(false)
const showTodo = ref(false)
const showMenu = ref(false)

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
const isRemoved = computed(() => coreStore.hasSnapshot && !session.value)
const isBlocked = computed(() => !isFinished.value && session.value?.agent_state === 'blocked')
const verifiedApproval = computed(() =>
  conn.hasFeature('core-approval') && isBlocked.value ? coreStore.getApproval(props.sessionId) : null,
)
const attachState = computed(() => coreStore.getAttach(props.sessionId))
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

const todoBinding = computed<TodoBinding>(() => {
  const s = session.value
  const label = s?.space_label || (s ? coreCwdBase(s) : '') || s?.native_address || 'default'
  return {
    host: s?.file_host || s?.machine_id || 'local',
    workspace_id: s?.space_id || (s?.cwd ? `core:${s.cwd}` : s?.session_id || 'default'),
    workspace_label: label,
  }
})
const hasTodo = computed(() => todo.hasItems(todoBinding.value))
const zoomed = computed(() => zoom.percent.value !== 100)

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

const readModeLabel = computed(() => {
  if (!contentEntry.value) return ''
  const how = contentEntry.value.how || 'history'
  const comp = contentEntry.value.complete ? 'Complete' : 'Partial output'
  return `${how} · ${comp}`
})

const coreTransport = createCoreTerminalTransport({
  sessionId: () => props.sessionId,
  isLiveInteractiveOpen: () => isLiveInteractiveOpen.value,
  liveScreenText: () => activeScreenSource.value,
  liveBracketedPaste: () => liveBracketedPaste.value,
  sendLiveKey: (key) => Boolean(liveTermRef.value?.sendKeyName(key)),
})

const isAgentMode = computed(() => coreTransport.meta.value.kind === 'agent')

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

function bindCoreShortcuts() {
  const add = (def: Parameters<typeof register>[0]) => offShortcuts.push(register(def))
  add({ id: 'term.find', label: 'Search output', scope: 'global', key: 'f', mod: true, browserTab: 'blocked', blockedNote: 'In a normal browser tab, Ctrl/⌘+F is the browser find. Use the ⌕ search button', when: termFindOk, run: () => openSearch() })
  add({ id: 'term.history', label: 'Input history', scope: 'terminal', key: 'r', mod: true, browserTab: 'blocked', blockedNote: 'In a normal browser tab, Ctrl/⌘+R reloads the page. Use the history button', when: () => termFindOk() && !isTextInput(document.activeElement) && !isFinished.value, run: () => openHistory() })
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
  () => [session.value?.turn, session.value?.agent_state, session.value?.terminal_state, canAttach.value],
  ([, , , attachable], prev) => {
    const wasAttachable = prev?.[3]
    if (!attachable && viewMode.value !== 'text') {
      viewMode.value = 'text'
    } else if (attachable && !wasAttachable && viewMode.value === 'text' && preferredViewMode.value !== 'text') {
      viewMode.value = preferredViewMode.value
    }
    if (session.value) coreStore.requestRead(props.sessionId)
  },
)

// Scroll to bottom when new text arrives — only when the reader was already
// near the bottom, so reviewing earlier output isn't yanked away.
watch(formattedText, async () => {
  const el = scrollEl.value
  const nearBottom = !el || el.scrollHeight - el.scrollTop - el.clientHeight <= 24
  await nextTick()
  const cur = scrollEl.value
  if (cur && (cur === el || !el) && nearBottom) {
    cur.scrollTop = cur.scrollHeight
  }
})

onMounted(() => {
  syncZoomBinding()
  bindCoreShortcuts()
  document.addEventListener('click', closeMenu)
  document.addEventListener('close-todo-panel', onCloseTodoPanel)
  pollTimer = setInterval(() => {
    if (props.sessionId && session.value && !isFinished.value && conn.status === 'connected') {
      // While attached, still poll occasionally if blocked so verified approval
      // metadata stays synced, otherwise skip redundant text polling.
      if (viewMode.value === 'text' || isBlocked.value) {
        coreStore.requestRead(props.sessionId)
      }
    }
  }, 4000)
})

onUnmounted(() => {
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
  if (searchDebounce) clearTimeout(searchDebounce)
  if (boundZoomEl) {
    zoom.unbind(boundZoomEl)
    boundZoomEl = null
  }
  document.removeEventListener('click', closeMenu)
  document.removeEventListener('close-todo-panel', onCloseTodoPanel)
  offShortcuts.forEach((fn) => fn())
  offShortcuts = []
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
  <section ref="rootEl" class="core-view" :class="{ fullscreen: term.fullscreen }" aria-label="Core session">
    <header class="term-head core-head">
      <button type="button" class="icon-btn" aria-label="Back to list" title="Back" @click="emit('back')">‹</button>
      <div class="core-head-main">
        <div class="core-title-row">
          <span class="core-badge">CORE</span>
          <h2 class="core-title">{{ session ? coreSessionTitle(session) : sessionId }}</h2>
          <span class="state-pill" :class="stateMeta.tone">{{ stateMeta.label }}</span>
        </div>
        <div class="core-sub">
          <span v-if="session?.machine_id">{{ session.machine_id }}</span>
          <span v-if="session?.native_address">{{ session.native_address }}</span>
          <span v-if="session?.space_label" class="space-tag">
            {{ session.space_label }}<template v-if="session.tab_label"> / {{ session.tab_label }}</template>
          </span>
          <span v-else-if="session && coreCwdBase(session)" class="cwd-tag" :title="session.cwd">
            {{ coreCwdBase(session) }}
          </span>
          <span v-if="session?.branch" class="branch-tag">⎇ {{ session.branch }}</span>
          <span v-if="viewMode === 'text' && readModeLabel" class="read-mode-tag">{{ readModeLabel }}</span>
        </div>
      </div>

      <button
        v-if="zoomed"
        type="button"
        class="zoom-chip"
        :aria-label="`Zoom ${zoom.percent.value}%, reset to 100%`"
        title="Reset zoom to 100%"
        @click="zoom.setZoom(1)"
      >{{ zoom.percent.value }}%</button>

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

      <!-- Desktop / wide: show all action icons inline (aligned with TermView) -->
      <div class="head-actions desktop-only">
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

      <!-- Mobile: collapse into dropdown menu (aligned with TermView) -->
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

    <div v-if="isFinished" class="core-banner info" role="status">
      Terminal process exited
      <template v-if="session?.exit_code !== undefined && session?.exit_code !== null">
        (exit code {{ session.exit_code }})
      </template>
      <template v-else-if="session?.reason"> ({{ session.reason }})</template>.
      Output remains readable; input is disabled.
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
        :highlight="searchOpen ? appliedQuery : ''"
        :zoom="zoom.zoom.value"
        :fullscreen="term.fullscreen"
        @screen-change="onLiveScreenChange"
        @hits="onHits"
      />

      <div v-else ref="scrollEl" class="core-reader-wrap">
        <div v-if="coreStore.loading && !formattedText && !isRemoved" class="core-empty">Reading Core terminal output...</div>
        <AnsiStream
          v-else
          ref="textAnsiRef"
          class="core-reader"
          :raw="formattedText || '(No output yet)'"
          :valid-paths="[]"
          :highlight="searchOpen ? appliedQuery : ''"
          :zoom="zoom.zoom.value"
          :fullscreen="term.fullscreen"
          @hits="onHits"
        />
      </div>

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
      :transport="coreTransport"
      @edit="emit('editCommands', 'skills')"
      @history="openHistory"
    />
    <ShellKeys
      v-else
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
  background: var(--bg);
  color: var(--text);
}
.core-view.fullscreen {
  position: fixed;
  inset: 0;
  z-index: 60;
  background: var(--term-bg);
}
.core-head {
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
.core-head-main {
  flex: 1;
  min-width: 0;
}
.core-title-row {
  display: flex;
  align-items: center;
  gap: 7px;
  min-width: 0;
}
.core-title {
  margin: 0;
  font-size: var(--text-md);
  font-weight: 600;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.core-badge {
  font-family: var(--font-mono);
  font-size: 10px;
  font-weight: 700;
  letter-spacing: 0.06em;
  padding: 2px 6px;
  border-radius: 4px;
  background: var(--blue-soft, rgba(96, 165, 250, 0.16));
  color: var(--blue);
  border: 1px solid var(--blue-border, rgba(96, 165, 250, 0.35));
  flex-shrink: 0;
}
.state-pill {
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  padding: 2px 7px;
  border-radius: 999px;
  background: var(--surface-2);
  color: var(--muted);
  border: 1px solid var(--border);
  flex-shrink: 0;
}
.state-pill.working { color: var(--orange); border-color: var(--orange); }
.state-pill.blocked, .state-pill.error { color: var(--red); border-color: var(--red); }
.state-pill.done { color: var(--green); border-color: var(--green); }
.state-pill.finished { color: var(--muted); opacity: 0.85; }
.state-pill.recovered { color: var(--blue); border-color: var(--blue); }

.core-sub {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
  margin-top: 3px;
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  color: var(--muted);
}
.branch-tag {
  color: var(--blue);
}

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

.head-actions { display: flex; gap: 6px; flex-shrink: 0; }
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
  min-width: 140px;
  animation: view-in 0.15s ease both;
}
.head-menu button {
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
.head-menu button:hover:not(:disabled) { background: var(--surface-2); color: var(--text); }
.head-menu button.active { color: var(--blue); }
.head-menu button:disabled { opacity: 0.45; cursor: not-allowed; }
.menu-val { margin-left: auto; padding-left: 12px; font-size: var(--text-2xs); color: var(--muted); }
.head-menu button.active .menu-val { color: var(--blue); }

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
  background: var(--term-bg, var(--bg));
  font-size: calc(var(--text-sm) * var(--term-zoom, 1));
}
.core-empty {
  color: var(--muted);
  font-size: var(--text-sm);
  padding: 20px 0;
}

.core-mode-switch {
  display: inline-flex;
  flex-shrink: 0;
  border: 1px solid var(--border);
  border-radius: var(--radius);
  overflow: hidden;
  background: var(--surface-2);
}
.mode-btn {
  padding: 4px 8px;
  border: none;
  background: transparent;
  color: var(--muted);
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  cursor: pointer;
}
.mode-btn.active {
  background: var(--blue);
  color: #fff;
  font-weight: 600;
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
