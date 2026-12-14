<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useTerminalStore } from '../../stores/terminal'
import { useAgentsStore, bucket, paneTitle, workspaceLabel, paneKind } from '../../stores/connection'
import { useConnectionStore } from '../../stores/connection'
import { useFilesStore } from '../../stores/files'
import { useDiffStore } from '../../stores/diff'
import { useTodoStore } from '../../stores/todo'
import { usePrefsStore } from '../../stores/prefs'
import { useCmdHistoryStore } from '../../stores/cmdHistory'
import { useTermZoom } from '../../composables/useTermZoom'
import { useLayoutMode } from '../../composables/useLayoutMode'
import { EINK_INPUT_ECHO_MS, EINK_TERM_PAINT_MS, termPollMsForTheme, useTheme } from '../../composables/useTheme'
import { useWakeLockSession } from '../../composables/useWakeLock'
import { useDoneAutoMark } from '../../composables/useDoneAutoMark'
import { ws } from '../../api/ws'
import TermInput from './TermInput.vue'
import ShellKeys from './ShellKeys.vue'
import AnsiStream from './AnsiStream.vue'
import FindBar from '../common/FindBar.vue'
import HistorySuggest from './HistorySuggest.vue'
import HistoryPanel from './HistoryPanel.vue'
import { MAX_HITS } from '../../utils/domHighlight'
import { useHistorySuggest } from '../../composables/useHistorySuggest'
import { whereOf } from '../../utils/cmdHistory'
import { tailWindow } from '../../utils/tailWindow'
import { insertSnippet, prependSnippet } from '../../utils/inputFill'
import { autoFocus } from '../../utils/softKeyboard'
import { uid } from '../../utils/id'
import { isSecretPrompt, lastNonEmptyLine } from '../../utils/secret'
import { waitAck } from '../../stores/sendAck'
import { caretOnEdgeLine } from '../../composables/useWrappingInput'
import { createTuiTerminalTransport } from '../../composables/tuiTerminalTransport'
import { ensureShellShortcuts, isShortcutActive, isTextInput, register, shellActions, shortcutChord, shortcutVersion } from '../../composables/useShortcuts'
import TodoPanel from '../todo/TodoPanel.vue'
import TermIcon from './TermIcon.vue'
import type { TodoBinding } from '../../api/types'

const props = withDefaults(
  defineProps<{
    paneId: string
    underlayEls?: HTMLElement[]
    underlayOverlap?: boolean
  }>(),
  {
    underlayOverlap: undefined,
  },
)
const emit = defineEmits<{
  back: []
  openFile: [payload: { path: string; line: number | null; paneId: string }]
  editCommands: [section: 'shell_cmds' | 'skills' | 'agent_cmds']
  openSettings: []
}>()

const term = useTerminalStore()
const { resolvedTheme, isEink } = useTheme()
const { isDesktop } = useLayoutMode()
const agents = useAgentsStore()
const conn = useConnectionStore()
const files = useFilesStore()
const diff = useDiffStore()
const todo = useTodoStore()
const prefs = usePrefsStore()
const history = useCmdHistoryStore()

const rootEl = ref<HTMLElement | null>(null)

const showTodo = ref(false)
const showMenu = ref(false)

const pane = computed(() => agents.agents.find((a) => a.pane_id === props.paneId) || null)
const tuiTransport = createTuiTerminalTransport(() => pane.value)
const todoBinding = computed<TodoBinding>(() => ({
  host: pane.value?.host || 'local',
  workspace_id: pane.value?.workspace_id || 'default',
  workspace_label: pane.value?.workspace_label,
}))
const hasTodo = computed(() => todo.hasItems(todoBinding.value))
const statusBucket = computed(() => bucket(pane.value?.status))
const isShell = computed(() => pane.value ? paneKind(pane.value) === 'shell' : false)
const title = computed(() => pane.value ? paneTitle(pane.value) : props.paneId)
const subTitle = computed(() => {
  if (!pane.value) return props.paneId
  const parts: string[] = []
  const ws = workspaceLabel(pane.value)
  if (ws) parts.push(ws)
  if (pane.value.branch) parts.push(`⎇ ${pane.value.branch}`)
  parts.push(pane.value.pane_id)
  return parts.join(' · ')
})

const scrollEl = ref<HTMLElement | null>(null)
const zoom = useTermZoom(scrollEl)

function rectsOverlap(a: DOMRect, b: DOMRect): boolean {
  return (
    Math.min(a.right, b.right) > Math.max(a.left, b.left) &&
    Math.min(a.bottom, b.bottom) > Math.max(a.top, b.top)
  )
}

const measuredUnderlayOverlap = ref(false)
let underlayResizeObserver: ResizeObserver | null = null

function updateUnderlayOverlap() {
  if (!term.fullscreen || !scrollEl.value) {
    measuredUnderlayOverlap.value = false
    return
  }
  const els = props.underlayEls
  if (!els || els.length === 0) {
    measuredUnderlayOverlap.value = false
    return
  }
  const scrollRect = scrollEl.value.getBoundingClientRect()
  measuredUnderlayOverlap.value = els.some(
    (el) => el.isConnected && rectsOverlap(scrollRect, el.getBoundingClientRect()),
  )
}

function syncUnderlayObserver() {
  underlayResizeObserver?.disconnect()
  if (!term.fullscreen || typeof ResizeObserver === 'undefined') return
  underlayResizeObserver = new ResizeObserver(() => {
    updateUnderlayOverlap()
  })
  if (scrollEl.value) underlayResizeObserver.observe(scrollEl.value)
  for (const el of props.underlayEls ?? []) {
    if (el.isConnected) underlayResizeObserver.observe(el)
  }
}

const effectiveUnderlayOverlap = computed(() =>
  props.underlayOverlap !== undefined ? props.underlayOverlap : measuredUnderlayOverlap.value,
)

watch(
  [() => term.fullscreen, resolvedTheme, () => props.underlayEls],
  () => {
    syncUnderlayObserver()
    updateUnderlayOverlap()
  },
  { flush: 'post' },
)

// Render only the tail of the pane content instead of the full 500-line read.
// Full reads can be ~100KB of ANSI producing thousands of styled spans; on a
// phone each full re-render costs ~130ms of main-thread time (DOM rebuild +
// layout) every poll. The terminal viewport shows at most ~40 lines, so
// keeping a bounded tail window (with a small scroll-back buffer) cuts that
// to single-digit milliseconds while preserving bottom-anchored streaming.
const RENDER_WINDOW_LINES = 200

// When windowing is active (pinned to bottom), the rendered content is the
// tail window. When the user scrolls up, stickBottom flips and the view
// switches to the full content; without compensation that transition would
// jump the viewport into the middle of the history (see the stickBottom watch).
// While the user reads back, hold the view on the content as it was when
// they left the bottom. An agent TUI that keeps redrawing its status area
// makes the relay send full snapshots of a rolling window rather than append
// deltas; re-rendering each one would drop the lines that scrolled off the
// top and slide the text under the reader by however many lines were just
// printed. New output waits behind the "new output" button, and returning to
// the bottom catches up. Search reads deeper history, so it stays live.
const frozen = ref<string | null>(null)
watch(
  () => term.stickBottom,
  (pinned) => {
    // Freeze what is actually on screen. Under e-ink that is `painted`, not
    // `term.content`: inside the merge window the raw buffer can hold lines
    // that were never shown, and freezing them would both jump the viewport
    // and satisfy shownContent === term.content, hiding the new-output chip.
    frozen.value = pinned ? null : (isEink.value && !searchOpen.value ? painted.value : term.content)
  },
  { flush: 'sync' }, // at the flip, before any further content lands
)

// E-ink: keep the store live, paint the pre at most every EINK_TERM_PAINT_MS
// so observe-append storms do not full-refresh the panel. First paint, empty
// (manual refresh), and the first chunk arriving right after local user input
// land immediately. Search reads the live buffer.
const painted = ref(term.content)
let paintTimer: ReturnType<typeof setTimeout> | null = null
let awaitingInputEcho = false

watch(
  () => term.lastInput,
  (sig) => {
    if (sig.seq > 0) awaitingInputEcho = true
  },
  { flush: 'sync' },
)

function flushPaint() {
  if (paintTimer) {
    clearTimeout(paintTimer)
    paintTimer = null
  }
  painted.value = term.content
}

watch(
  () => term.content,
  (raw) => {
    const echoDue = awaitingInputEcho && Date.now() - term.lastInput.at <= EINK_INPUT_ECHO_MS
    if (awaitingInputEcho) awaitingInputEcho = false
    if (!isEink.value || !raw || !painted.value || echoDue) {
      flushPaint()
      return
    }
    if (paintTimer) return
    paintTimer = setTimeout(flushPaint, EINK_TERM_PAINT_MS)
  },
)
watch(isEink, (eink) => {
  if (!eink) flushPaint()
})

const shownContent = computed(() => {
  const live = !isEink.value || searchOpen.value ? term.content : painted.value
  return frozen.value !== null && !searchOpen.value ? frozen.value : live
})
const hasNewOutput = computed(() =>
  !term.stickBottom && shownContent.value !== term.content,
)

function jumpToNewOutput() {
  flushPaint()
  term.stickBottom = true // the stickBottom watch scrolls to the end
}

const renderContent = computed(() => {
  const raw = shownContent.value
  if (!raw) return raw
  // When the user scrolls up to read history, render the full content so the
  // scroll-back window stays intact; windowing only applies when pinned to the
  // bottom (the streaming case that dominates cost during agent output).
  // Searching needs every retained line, not just the tail window.
  if (!term.stickBottom || searchOpen.value) return raw
  return tailWindow(raw, RENDER_WINDOW_LINES)
})

// Preserve the visible line when switching between windowed (bottom) and full
// rendering on stickBottom flips, so scrolling up does not jump into the
// history. The window is exactly the tail of the full content, so the
// viewport's distance from the bottom is the same in both renderings: keep
// that instead of estimating the height of the lines added above. A line
// height estimate is always short — glyphs from fallback fonts (box drawing,
// emoji, CJK) make real lines taller — and the error adds up over every
// dropped line, landing the view far above where the user was.
// Runs as a pre-flush watcher, so the distance is read before the re-render.
watch(
  () => term.stickBottom,
  async (now, before) => {
    const el = scrollEl.value
    if (!el) return
    const fromBottom = el.scrollHeight - el.scrollTop
    await nextTick()
    if (!now && before) {
      el.scrollTop = Math.max(0, el.scrollHeight - fromBottom)
    } else if (now && !before) {
      // back to bottom: jump straight to the end.
      el.scrollTop = el.scrollHeight
    }
  },
)
const shellText = ref('')
const shellFocused = ref(false)
const shellInputEl = ref<HTMLInputElement | null>(null)
const shellKeysEl = ref<InstanceType<typeof ShellKeys> | null>(null)
const termInputEl = ref<InstanceType<typeof TermInput> | null>(null)
const shellNote = ref('')
const shellPhase = ref<'idle' | 'sending'>('idle')
const capturedTail = ref('')
let shellGen = 0

// Shell panes use the same secret-input gate as the agent composer. The
// visible echo is the span below, not the input (the input is opacity 0).
const shellSecretLine = computed(() => {
  if (!isShell.value || !conn.hasFeature('secret-input')) return ''
  const line = lastNonEmptyLine(term.content)
  return isSecretPrompt(line) ? line : ''
})
const secretMode = computed(() => shellSecretLine.value !== '')
const shellEcho = computed(() => (secretMode.value ? '•'.repeat(shellText.value.length) : shellText.value))

watch(shellSecretLine, (line, prev) => {
  if (line === prev) return
  if (prev) shellText.value = ''
  capturedTail.value = line
}, { immediate: true })
watch(secretMode, (on, was) => {
  if (on) {
    shellText.value = ''
    return
  }
  if (was && props.paneId) shellText.value = term.getInputDraft(props.paneId)
})

// Restore/persist shell input draft per pane. A password never enters the draft.
watch(
  () => props.paneId,
  (id) => {
    shellNote.value = ''
    shellPhase.value = 'idle'
    shellGen++
    capturedTail.value = shellSecretLine.value
    if (!id) {
      shellText.value = ''
      return
    }
    shellText.value = secretMode.value ? '' : term.getInputDraft(id)
  },
  { immediate: true },
)
watch(shellText, (t) => {
  if (secretMode.value) return
  if (props.paneId) term.setInputDraft(props.paneId, t)
})
watch(() => conn.status, (s) => {
  if (s === 'disconnected' && secretMode.value) shellText.value = ''
})

function shellSubmit(): boolean {
  if (shellPhase.value === 'sending') return false
  const t = shellText.value
  if (!t) return false
  if (secretMode.value) {
    submitShellSecret(t)
    return true
  }
  const where = whereOf(pane.value)
  if (!conn.hasFeature('send-ack')) {
    term.sendText(t, true)
    history.record(t, { kind: 'sh', ...where })
    shellText.value = ''
    return true
  }
  const requestId = uid()
  const ok = term.sendText(t, true, { requestId })
  if (!ok) {
    shellNote.value = 'Unconfirmed'
    return true
  }
  const paneId = props.paneId
  const gen = ++shellGen
  shellPhase.value = 'sending'
  shellNote.value = 'Sending'
  void waitAck(requestId, paneId, 'input').then((result) => {
    if (gen !== shellGen || props.paneId !== paneId) return
    shellPhase.value = 'idle'
    if (result.ok) {
      history.record(t, { kind: 'sh', ...where })
      if (shellText.value === t) shellText.value = ''
      shellNote.value = ''
      return
    }
    shellNote.value = result.reason === 'unconfirmed' ? 'Unconfirmed' : (result.message || 'Send failed')
  })
  return true
}

function onInlineEnter(e: KeyboardEvent) {
  if (e.isComposing) return
  e.preventDefault()
  if (e.repeat || shellPhase.value === 'sending') return
  if (shellSubmit()) return
  if (shellKeysEl.value) shellKeysEl.value.sendKey('Enter')
  else term.sendKey('Enter')
}

// Clear the password immediately. send-ack, when advertised, only surfaces
// stale/error on the note — the secret is not kept until the receipt.
function submitShellSecret(body: string) {
  const ack = conn.hasFeature('send-ack')
  const requestId = ack ? uid() : undefined
  const extra = requestId || capturedTail.value
    ? { requestId, expectTail: capturedTail.value || undefined }
    : undefined
  const ok = extra ? term.sendText(body, true, extra) : term.sendText(body, true)
  shellText.value = ''
  if (!ack || !requestId) {
    shellNote.value = ''
    return
  }
  if (!ok) {
    shellPhase.value = 'idle'
    shellNote.value = 'Unconfirmed'
    return
  }
  const paneId = props.paneId
  const gen = ++shellGen
  shellPhase.value = 'sending'
  shellNote.value = 'Sending'
  void waitAck(requestId, paneId, 'input').then((result) => {
    if (gen !== shellGen || props.paneId !== paneId) return
    shellPhase.value = 'idle'
    shellNote.value = result.ok ? '' : result.reason === 'unconfirmed' ? 'Unconfirmed' : result.message
  })
}

function cancelShellSecret() {
  shellGen++
  shellPhase.value = 'idle'
  shellNote.value = ''
  shellText.value = ''
  term.sendKey('Ctrl+c')
}

// The shell's active text input: the ShellKeys input box when it is toggled
// on, otherwise the inline input rendered inside the terminal output.
function activeShellInput(): HTMLInputElement | HTMLTextAreaElement | null {
  return shellKeysEl.value?.inputEl?.() || shellInputEl.value
}

// Merge fill text into the shell input: 'prepend' (quick-command chips) puts
// the command at the front with a trailing space; 'append' (todo items, file
// paths) inserts at the cursor with space padding. Focus lands after it.
function fillShellInput(snippet: string, kind: 'append' | 'prepend') {
  if (secretMode.value) return
  const el = activeShellInput()
  const r = kind === 'prepend'
    ? prependSnippet(shellText.value, snippet)
    : insertSnippet(shellText.value, el ? el.selectionStart : null, snippet)
  shellText.value = r.text
  nextTick(() => {
    if (autoFocus(el)) el!.setSelectionRange(r.cursor, r.cursor)
  })
}

function onShellFill(t: string) {
  fillShellInput(t, 'prepend')
}

// Todo/path fills (fillSignal) — TermInput only exists on agent panes, so the
// shell inline input consumes them here.
watch(
  () => term.fillSignal,
  (sig) => {
    if (!sig || !isShell.value) return
    if (sig.kind === 'replace') setShellText(sig.text)
    else fillShellInput(sig.text, sig.kind)
  },
)

function focusShellInput() {
  activeShellInput()?.focus()
}

// Convenience focus (pane opened, output tapped, panel closed): never raises
// the soft keyboard on its own — see utils/softKeyboard.
function autoFocusShellInput() {
  autoFocus(activeShellInput())
}

// --- input history (per-relay): suggestions + panel ---
const boxFocused = ref(false)
const showHistory = ref(false)

// Replace the whole shell input with `cmd`, caret at the end.
function setShellText(cmd: string) {
  if (secretMode.value) return
  const el = activeShellInput()
  shellText.value = cmd
  nextTick(() => {
    if (!el) return
    el.focus()
    el.setSelectionRange(cmd.length, cmd.length)
  })
}

function openHistory() {
  if (secretMode.value) return
  showTodo.value = false
  showHistory.value = true
}
function closeHistory() {
  showHistory.value = false
  if (isShell.value) nextTick(() => autoFocusShellInput())
}
// Picking never runs anything: it only fills the current pane's input, so an
// agent prompt can be reused in a shell and vice versa.
function pickHistory(text: string) {
  showHistory.value = false
  if (secretMode.value) return
  if (isShell.value) setShellText(text)
  else term.requestFill(text, 'replace')
}

// Shell prompt suggestions (the agent input has its own, in TermInput). Shown
// while typing in either shell input, hidden while the history panel is open.
const shellSuggest = useHistorySuggest({
  text: shellText,
  kind: 'sh',
  where: () => whereOf(pane.value),
  enabled: () => isShell.value && !secretMode.value && (shellFocused.value || boxFocused.value) && !showHistory.value,
  accept: setShellText,
  openHistory,
})
const suggestions = shellSuggest.suggestions
const activeSuggest = shellSuggest.active

let recalling = false
let histCursor = -1
let histDraft = ''
// flush sync: the default pre watcher runs after this turn, by which time
// recallShellHistory has already cleared `recalling`, so every ArrowUp looked
// like a user edit and snapped the cursor back to the newest entry.
watch(shellText, () => { if (!recalling) histCursor = -1 }, { flush: 'sync' })

function recallShellHistory(dir: 1 | -1): boolean {
  const list = history.entries.filter((e) => (e.k ?? 'sh') === 'sh').map((e) => e.c)
  if (!list.length) return false
  if (histCursor < 0) histDraft = shellText.value
  const next = histCursor + dir
  if (next < -1 || next >= list.length) return false
  histCursor = next
  recalling = true
  shellText.value = next < 0 ? histDraft : list[next]
  recalling = false
  nextTick(() => {
    const el = activeShellInput()
    const at = shellText.value.length
    el?.setSelectionRange(at, at)
  })
  return true
}

function onShellKeydown(e: KeyboardEvent) {
  if (e.isComposing || secretMode.value) return
  if (!suggestions.value.length && (e.key === 'ArrowUp' || e.key === 'ArrowDown') && !e.altKey && !e.ctrlKey && !e.metaKey) {
    // in multi-line text ↑ / ↓ move between lines until the first / last
    const up = e.key === 'ArrowUp'
    if (caretOnEdgeLine(e.target, up ? 'up' : 'down') && recallShellHistory(up ? 1 : -1)) {
      e.preventDefault()
      return
    }
  }
  shellSuggest.onKeydown(e)
}

function inputHasSelection(e: KeyboardEvent): boolean {
  const t = e.target
  if ((t instanceof HTMLInputElement || t instanceof HTMLTextAreaElement) && t.selectionStart !== t.selectionEnd) return true
  const sel = window.getSelection()
  return !!sel && !sel.isCollapsed && sel.toString().length > 0
}

// --- output search ---
// Searches every line the view retains. Opening it asks the relay once for a
// deeper scrollback (SEARCH_LINES) so older output is findable too.
const SEARCH_LINES = 3000
const searchOpen = ref(false)
watch(searchOpen, (open) => {
  // leaving search while scrolled up: hold what search was showing
  if (!open && !term.stickBottom) frozen.value = term.content
})
const searchQuery = ref('')
const appliedQuery = ref('')
const hitCount = ref(0)
const hitIndex = ref(0)
const searchRef = ref<InstanceType<typeof FindBar> | null>(null)
const ansiRef = ref<InstanceType<typeof AnsiStream> | null>(null)
let deepLoadedFor = ''
let pendingJump = false
let searchDebounce: ReturnType<typeof setTimeout> | null = null

// Debounced so typing does not re-highlight a large DOM on every keystroke.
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
  if (deepLoadedFor !== props.paneId) {
    deepLoadedFor = props.paneId
    term.requestRead(SEARCH_LINES, true)
  }
  nextTick(() => {
    // Windowed → full render keeps the scroll offset, which would land in the
    // middle of the history; stay pinned to the bottom until a hit is chosen.
    const el = scrollEl.value
    if (el && term.stickBottom) el.scrollTop = el.scrollHeight
    searchRef.value?.focus()
  })
}

function closeSearch() {
  if (searchDebounce) clearTimeout(searchDebounce)
  searchOpen.value = false
  searchQuery.value = ''
  appliedQuery.value = ''
  hitCount.value = 0
  hitIndex.value = 0
  pendingJump = false
  nextTick(() => {
    const el = scrollEl.value
    if (el && term.stickBottom) el.scrollTop = el.scrollHeight
    if (isShell.value) autoFocusShellInput()
  })
}

// Newest match first: terminal output grows downwards, so the hit closest to
// the prompt is the one you usually want.
function onHits(n: number) {
  hitCount.value = n
  if (!n) {
    hitIndex.value = 0
    return
  }
  if (pendingJump) {
    pendingJump = false
    hitIndex.value = n - 1
    markScrollIntent() // jumping to a hit may leave the bottom
    ansiRef.value?.setActiveHit(hitIndex.value, true)
  } else {
    hitIndex.value = Math.min(hitIndex.value, n - 1)
  }
}

function stepHit(delta: number) {
  const n = hitCount.value
  if (!n) return
  hitIndex.value = (hitIndex.value + delta + n) % n
  markScrollIntent()
  ansiRef.value?.setActiveHit(hitIndex.value, true)
}

function focusPrompt() {
  if (isShell.value) focusShellInput()
  else termInputEl.value?.focusInput()
}

function insertSlash() {
  if (isShell.value) {
    const el = activeShellInput()
    const value = shellText.value
    const here = document.activeElement === el
    const start = here ? (el?.selectionStart ?? value.length) : value.length
    const end = here ? (el?.selectionEnd ?? start) : start
    shellText.value = value.slice(0, start) + '/' + value.slice(end)
    nextTick(() => {
      const input = activeShellInput()
      input?.focus()
      const at = start + 1
      input?.setSelectionRange(at, at)
    })
    return
  }
  termInputEl.value?.insertText('/')
}

function termFindOk(): boolean {
  if (files.preview) return false
  const active = document.activeElement
  return !active || active === document.body || !!rootEl.value?.contains(active)
}

let offTermShortcuts: Array<() => void> = []

function bindTermShortcuts() {
  ensureShellShortcuts()
  shellActions.active = () => isShell.value && (shellFocused.value || boxFocused.value)
  shellActions.interrupt = (e) => {
    if (inputHasSelection(e)) return false
    term.sendKey('Ctrl+c')
    shellText.value = ''
    if (secretMode.value) {
      shellGen++
      shellPhase.value = 'idle'
      shellNote.value = ''
    }
    return true
  }
  shellActions.eof = (e) => {
    if (inputHasSelection(e)) return false
    term.sendKey('Ctrl+d')
    return true
  }
  shellActions.clear = (e) => {
    if (inputHasSelection(e)) return false
    term.sendKey('Ctrl+l')
    return true
  }
  const add = (def: Parameters<typeof register>[0]) => offTermShortcuts.push(register(def))
  add({ id: 'term.find', label: 'Search output', scope: 'global', key: 'f', mod: true, browserTab: 'blocked', blockedNote: 'In a normal browser tab, Ctrl/⌘+F is the browser find. Use the ⌕ search button', when: termFindOk, run: () => openSearch() })
  add({ id: 'term.history', label: 'Input history', scope: 'terminal', key: 'r', mod: true, browserTab: 'blocked', blockedNote: 'In a normal browser tab, Ctrl/⌘+R reloads the page. Use the history button', when: () => termFindOk() && !isTextInput(document.activeElement), run: () => openHistory() })
  add({ id: 'term.insert', label: 'Focus the input', scope: 'terminal', key: 'i', run: () => focusPrompt() })
  add({ id: 'term.slash', label: 'Focus the input and type /', scope: 'terminal', key: '/', run: () => insertSlash() })
  add({ id: 'term.files', label: 'File tree', scope: 'terminal', key: 'e', when: () => conn.hasFeature('files'), run: () => openFiles() })
  add({ id: 'term.diff', label: 'Git Diff', scope: 'terminal', key: 'g', when: () => conn.hasFeature('git-diff'), run: () => openDiff() })
  add({ id: 'term.todo', label: 'Todo', scope: 'terminal', key: 't', run: () => { showTodo.value = !showTodo.value } })
}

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

// Auto-focus shell input when entering a shell pane or when pane data loads
// after mount (agents snapshot may be delayed). Keyed on isShell, not pane:
// pane is a new object on every snapshot, which would re-steal focus.
watch(isShell, (v) => {
  if (v) nextTick(() => autoFocusShellInput())
})

// Only the user leaves the bottom. Layout fires scroll events too — the soft
// keyboard opening, the input box growing with a paste — and treating those
// as "the user scrolled up" unpinned the view while the user was at the
// bottom: output stopped following, and the full re-render that unpinning
// switches to could land far up in the history. So a scroll away from the
// bottom only unpins within a moment of input that moves the view up: an
// upward wheel, a finger dragged down, a press on the scrollbar, up-scroll
// keys, or a search jump. A tap is not one — tapping a shell's prompt (it
// sits inside the scroller) opens the soft keyboard right after. Scroll
// events away from the bottom, e.g. a fling's momentum, keep the gesture
// alive; those at the bottom (following output) do not.
const SCROLL_INTENT_MS = 700
const SCROLL_UP_KEYS = new Set(['PageUp', 'ArrowUp', 'Home'])
const TOUCH_SLOP = 8
let scrollIntentAt = -Infinity
function markScrollIntent() {
  scrollIntentAt = performance.now()
}
function onScrollKey(e: KeyboardEvent) {
  if (isTextInput(e.target)) return
  if (SCROLL_UP_KEYS.has(e.key) || (e.key === ' ' && e.shiftKey)) markScrollIntent()
}
function onWheel(e: WheelEvent) {
  if (e.deltaY < 0) markScrollIntent()
}
// highest point the finger reached this touch; dragging down from it past
// the slop scrolls the view up
let touchTop: number | null = null
function onTouchStart(e: TouchEvent) {
  touchTop = e.touches[0]?.clientY ?? null
}
function onTouchMove(e: TouchEvent) {
  const y = e.touches[0]?.clientY
  if (touchTop === null || y === undefined) return
  if (y < touchTop) touchTop = y
  else if (y - touchTop > TOUCH_SLOP) markScrollIntent()
}
function onScrollerPointerDown(e: PointerEvent) {
  // the scrollbar belongs to the scroller itself; a press on the text hits a child
  if (e.target === e.currentTarget && e.pointerType !== 'touch') markScrollIntent()
}

function onScroll() {
  const el = scrollEl.value
  if (!el) return
  const near = el.scrollHeight - el.scrollTop - el.clientHeight < 48
  if (near) {
    term.stickBottom = true
    return
  }
  const now = performance.now()
  if (now - scrollIntentAt < SCROLL_INTENT_MS) {
    scrollIntentAt = now
    term.stickBottom = false
    return
  }
  // moved by layout, not by the user: stay at the bottom
  if (term.stickBottom) el.scrollTop = el.scrollHeight
}

// The scroller shrinking (keyboard, a taller input box) keeps its scrollTop,
// hiding the last lines below the fold; while pinned, follow the bottom.
let scrollResize: ResizeObserver | null = null
function watchScrollerSize(el: HTMLElement) {
  if (typeof ResizeObserver === 'undefined') return
  scrollResize = new ResizeObserver(() => {
    if (term.stickBottom) el.scrollTop = el.scrollHeight
  })
  scrollResize.observe(el)
}

// Keep the view pinned to the bottom as fresh output arrives. This watches
// renderContent — what AnsiStream actually gets — not term.content: under
// e-ink the buffer moves ahead of the paint, and only the paint grows the DOM.
watch(renderContent, async () => {
  if (!term.stickBottom) return
  await nextTick()
  const el = scrollEl.value
  if (el) el.scrollTop = el.scrollHeight
})

function onOpenFile(p: { path: string; line: number | null }) {
  emit('openFile', { ...p, paneId: props.paneId })
}

function openFiles() {
  const cwd = pane.value?.cwd || '/'
  const h = pane.value?.host || 'local'
  files.openBrowser(cwd, h, props.paneId)
}

function openDiff() {
  if (!conn.hasFeature('git-diff')) return
  const cwd = pane.value?.cwd || '/'
  const h = pane.value?.host || 'local'
  // One entry. Land on status when the relay can show it; the diff tabs are
  // inside the panel.
  diff.openDiff(cwd, h, conn.hasFeature('git-commit') ? 'status' : 'unstaged', '', '', props.paneId)
}

// Any zoom other than 100% — larger or smaller — is "zoomed": the menu item
// shows it, a header chip shows the value, and the toggle goes back to 100%.
const zoomed = computed(() => zoom.percent.value !== 100)

function toggleZoom() {
  zoom.setZoom(zoomed.value ? 1 : 1.5)
}

// Overlay fullscreen (covers app chrome) plus the browser Fullscreen API
// (hides browser controls), both driven by the term.fullscreen flag — the
// store watcher requests/releases the API on the document root. The API can
// fail (iOS PWA, no gesture); the overlay still applies.
function onToggleFullscreen() {
  term.toggleFullscreen()
}

function markDone() {
  if (!pane.value || statusBucket.value !== 'done') return
  ws.send({ type: 'mark_pane_read', pane_id: pane.value.pane_id })
}

// Viewing a finished pane for auto_mark_read_ms auto-marks it read → idle.
// paneId is passed so a done→done switch on a reused view (mobile) restarts
// the delay for the new pane instead of firing the old pane's timer.
const isDone = computed(() => statusBucket.value === 'done')
const autoMarkReadMs = computed(() => prefs.autoMarkReadMs)
const paneIdentity = computed(() => props.paneId)
useDoneAutoMark(isDone, autoMarkReadMs, paneIdentity, markDone)
// Screen wake lock follows this view. The device switch defaults off.
useWakeLockSession()

function onTodoFill(text: string) {
  term.requestFill(text)
  showTodo.value = false
}

let pollTimer: ReturnType<typeof setInterval> | null = null

// Interval comes from relay-side prefs (terminal.poll_ms); 6s is the default
// when unset. E-ink floors this at 15s (still under the 30s subscriber TTL).
// Changing the pref or theme restarts the timer live.
const pollMs = computed(() => termPollMsForTheme(prefs.termPollMs, resolvedTheme.value))

function startPoll() {
  if (!pollTimer) pollTimer = setInterval(() => term.requestRead(50, false, true), pollMs.value)
}

function stopPoll() {
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
}

watch(pollMs, () => {
  if (pollTimer) {
    stopPoll()
    startPoll()
  }
})

// While the page is hidden the subscription poll stops (the relay lets the
// pane subscription expire); on return, re-read immediately before resuming.
function onVisibility() {
  if (document.hidden) {
    stopPoll()
    if (secretMode.value) shellText.value = ''
  } else {
    term.requestRead(50, false, true)
    startPoll()
  }
}

onMounted(() => {
  term.openPane(props.paneId)
  if (scrollEl.value) {
    zoom.bind(scrollEl.value)
    watchScrollerSize(scrollEl.value)
  }
  syncUnderlayObserver()
  updateUnderlayOverlap()
  window.addEventListener('resize', updateUnderlayOverlap)
  window.addEventListener('keydown', onScrollKey, true)
  if (!document.hidden) startPoll()
  document.addEventListener('visibilitychange', onVisibility)
  bindTermShortcuts()
  // Focus shell input on mount if this is a shell pane
  if (isShell.value) nextTick(() => autoFocusShellInput())
  // Close mobile menu on outside click
  document.addEventListener('click', closeMenu)
  // Close todo panel on external close-todo-panel event (from App.vue global click)
  document.addEventListener('close-todo-panel', () => { showTodo.value = false })
})

function closeMenu() {
  showMenu.value = false
}

// React to pane switches while staying mounted (desktop split mode)
watch(
  () => props.paneId,
  (id) => {
    term.openPane(id)
    // The view keeps its instance across panes: drop the old pane's frozen
    // view and paint the new pane's content now, or e-ink's merge window
    // would keep showing the previous pane for up to EINK_TERM_PAINT_MS.
    frozen.value = null
    awaitingInputEcho = false
    flushPaint()
    deepLoadedFor = ''
    closeSearch()
    showHistory.value = false
    if (isShell.value) nextTick(() => autoFocusShellInput())
  },
)

onUnmounted(() => {
  stopPoll()
  if (scrollEl.value) zoom.unbind(scrollEl.value)
  scrollResize?.disconnect()
  underlayResizeObserver?.disconnect()
  window.removeEventListener('resize', updateUnderlayOverlap)
  window.removeEventListener('keydown', onScrollKey, true)
  document.removeEventListener('click', closeMenu)
  document.removeEventListener('visibilitychange', onVisibility)
  offTermShortcuts.forEach((fn) => fn())
  offTermShortcuts = []
  shellActions.active = () => false
  shellActions.interrupt = () => false
  shellActions.eof = () => false
  shellActions.clear = () => false
  if (searchDebounce) clearTimeout(searchDebounce)
  if (paintTimer) {
    clearTimeout(paintTimer)
    paintTimer = null
  }
  term.closePane()
})
</script>

<template>
  <!-- No view-enter here: the fade-in would reveal the page background image
       through the translucent section on every pane switch (jarring flash). -->
  <section ref="rootEl" class="term-view" :class="{ fullscreen: term.fullscreen }" aria-label="Terminal" :aria-busy="term.loading">
    <header class="term-head">
      <button class="icon-btn" aria-label="Back to agent list" title="Back" @click="emit('back')">‹</button>
      <div class="term-title">
        <span class="name" :class="[conn.status, { loading: term.loading }]">{{ title }}</span>
        <span class="pane-id">{{ subTitle }}</span>
      </div>
      <span
        v-if="!isShell"
        class="status-badge"
        :class="[statusBucket, { clickable: statusBucket === 'done' }]"
        :role="statusBucket === 'done' ? 'button' : undefined"
        :title="statusBucket === 'done' ? 'Click to mark as idle' : undefined"
        @click="statusBucket === 'done' && markDone()"
      >
        <i class="dot"></i>{{ pane?.status || '—' }}
      </span>

      <button
        v-if="zoomed"
        type="button"
        class="zoom-chip"
        :aria-label="`Zoom ${zoom.percent.value}%, reset to 100%`"
        title="Reset zoom to 100%"
        @click="zoom.setZoom(1)"
      >{{ zoom.percent.value }}%</button>

      <!-- Desktop: show all buttons inline -->
      <div class="head-actions desktop-only">
        <button class="icon-btn" aria-label="Browse files" :title="fileTitle" @click.stop="openFiles"><TermIcon name="files" /></button>
        <button v-if="conn.hasFeature('git-diff')" class="icon-btn" aria-label="Git diff" :title="diffTitle" @click.stop="openDiff"><TermIcon name="diff" /></button>
        <button
          class="icon-btn"
          :class="{ active: hasTodo }"
          aria-label="Todo notes"
          :title="todoTitle"
          @click="showTodo = !showTodo"
        ><TermIcon name="todo" /></button>
        <button
          class="icon-btn"
          :class="{ active: searchOpen }"
          aria-label="Search output"
          :title="searchTitle"
          :aria-pressed="searchOpen"
          @click="searchOpen ? closeSearch() : openSearch()"
        ><TermIcon name="search" /></button>
        <button
          class="icon-btn"
          :class="{ active: showHistory }"
          aria-label="Input history"
          :title="historyTitle"
          :aria-pressed="showHistory"
          @click="showHistory ? closeHistory() : openHistory()"
        ><TermIcon name="history" /></button>
        <button
          class="icon-btn"
          :class="{ active: term.fullscreen }"
          aria-label="Toggle fullscreen"
          title="Fullscreen"
          :aria-pressed="term.fullscreen"
          @click="onToggleFullscreen"
        ><TermIcon name="fullscreen" /></button>
        <button class="icon-btn" aria-label="Refresh output" title="Refresh" @click="term.clearPaneCache(props.paneId)"><TermIcon name="refresh" /></button>
        <button v-if="!isDesktop" class="icon-btn" aria-label="Open settings" title="Settings" @click="emit('openSettings')"><TermIcon name="settings" /></button>
      </div>

      <!-- Mobile: collapse into dropdown menu -->
      <div class="head-actions mobile-only">
        <button class="icon-btn" :class="{ active: showMenu }" aria-label="More actions" title="More" aria-haspopup="menu" :aria-expanded="showMenu" @click.stop="showMenu = !showMenu"><TermIcon name="more" /></button>
        <div v-if="showMenu" class="head-menu" role="menu" aria-label="Terminal actions" @click.stop>
          <button type="button" role="menuitem" aria-label="Browse files" @click.stop="openFiles(); showMenu = false"><TermIcon name="files" />Files</button>
          <button v-if="conn.hasFeature('git-diff')" type="button" role="menuitem" aria-label="Git diff" @click.stop="openDiff(); showMenu = false"><TermIcon name="diff" />Diff</button>
          <button type="button" role="menuitem" aria-label="Todo notes" :class="{ active: hasTodo }" @click="showTodo = !showTodo; showMenu = false"><TermIcon name="todo" />Todo</button>
          <button type="button" role="menuitem" aria-label="Search output" :class="{ active: searchOpen }" @click="searchOpen ? closeSearch() : openSearch(); showMenu = false"><TermIcon name="search" />Search</button>
          <button type="button" role="menuitem" aria-label="Input history" :class="{ active: showHistory }" @click="showHistory ? closeHistory() : openHistory(); showMenu = false"><TermIcon name="history" />History</button>
          <button type="button" role="menuitem" :aria-label="`Toggle zoom (now ${zoom.percent.value}%)`" :class="{ active: zoomed }" @click="toggleZoom(); showMenu = false"><TermIcon name="zoom" />Zoom<span class="menu-val">{{ zoom.percent.value }}%</span></button>
          <button type="button" role="menuitemcheckbox" aria-label="Toggle fullscreen" :class="{ active: term.fullscreen }" :aria-checked="term.fullscreen" @click="onToggleFullscreen(); showMenu = false"><TermIcon name="fullscreen" />Fullscreen</button>
          <button type="button" role="menuitem" aria-label="Refresh output" @click="term.clearPaneCache(props.paneId); showMenu = false"><TermIcon name="refresh" />Refresh</button>
          <button v-if="!isDesktop" type="button" role="menuitem" aria-label="Open settings" @click="emit('openSettings'); showMenu = false"><TermIcon name="settings" />Settings</button>
        </div>
      </div>
    </header>

    <div class="term-main">
      <div
        ref="scrollEl"
        class="term-scroll"
        @scroll.passive="onScroll"
        @wheel.passive="onWheel"
        @touchstart.passive="onTouchStart"
        @touchmove.passive="onTouchMove"
        @pointerdown="onScrollerPointerDown"
        @click="isShell && autoFocusShellInput()"
      >
        <div v-if="term.loading && !term.content" class="term-loading" aria-live="polite">
          <span class="bar"></span>
          <span class="bar"></span>
          <span class="bar"></span>
        </div>
        <div class="term-body" :class="{ shell: isShell }">
          <AnsiStream
            ref="ansiRef"
            :raw="renderContent"
            :valid-paths="pane?.valid_paths"
            :highlight="searchOpen ? appliedQuery : ''"
            :zoom="zoom.zoom.value"
            :fullscreen="term.fullscreen"
            :underlay-overlap="effectiveUnderlayOverlap"
            @open-file="onOpenFile"
            @hits="onHits"
          >
            <!-- Shell: inline input inside <pre>, directly after content on same line -->
            <span v-if="isShell" class="inline-input-wrap" :class="{ focused: shellFocused }" @click.stop="focusShellInput">
              <span class="inline-text">{{ shellEcho }}<span class="inline-cursor" aria-hidden="true"></span></span>
              <input
                ref="shellInputEl"
                v-model="shellText"
                class="inline-input"
                :type="secretMode ? 'password' : 'text'"
                autocomplete="off"
                autocapitalize="off"
                autocorrect="off"
                spellcheck="false"
                enterkeyhint="send"
                :aria-label="secretMode ? 'Password' : 'Command input'"
                :readonly="shellPhase === 'sending'"
                @focus="shellFocused = true"
                @blur="shellFocused = false"
                @keydown.enter="onInlineEnter"
                @keydown="onShellKeydown"
              />
            </span>
          </AnsiStream>
        </div>
      </div>
      <!-- Output that arrived while reading back (the view holds still). -->
      <button
        v-if="hasNewOutput"
        type="button"
        class="new-output"
        aria-label="Jump to new output"
        title="Jump to new output"
        @click="jumpToNewOutput"
      >↓ new output</button>
      <!-- Floating (absolute) so showing/hiding never shifts the layout. -->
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
      <HistorySuggest
        v-if="isShell && !secretMode"
        class="suggest-float"
        :items="suggestions"
        :typed="shellText"
        :active="activeSuggest"
        @pick="setShellText"
      />
      <!-- Over the output, not a row under it, so sending never resizes the term. -->
      <p v-if="isShell && shellNote" class="shell-note" role="status" :title="shellNote">{{ shellNote }}</p>
    </div>

    <!-- Shell: special keys + quick chips; the ❯ toggle reveals an optional
         input box that shares the inline prompt's draft (v-model). -->
    <TermInput v-if="!isShell" ref="termInputEl" :pane="pane" :transport="tuiTransport" @edit="emit('editCommands', 'skills')" @history="openHistory" />
    <ShellKeys
      v-else
      ref="shellKeysEl"
      v-model="shellText"
      :pane="pane"
      :transport="tuiTransport"
      :secret="secretMode"
      :busy="shellPhase === 'sending'"
      @fill="onShellFill"
      @edit="emit('editCommands', 'shell_cmds')"
      @submit="shellSubmit"
      @cancel="cancelShellSecret"
      @input-keydown="onShellKeydown"
      @input-focus="boxFocused = $event"
    />
    <HistoryPanel
      v-if="showHistory"
      :where="whereOf(pane)"
      :default-kind="isShell ? 'sh' : 'ag'"
      @pick="pickHistory"
      @close="closeHistory"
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
.term-view {
  display: flex;
  flex-direction: column;
  flex: 1;
  min-height: 0;
}
.term-view.fullscreen {
  position: fixed;
  inset: 0;
  z-index: 60;
  background: var(--term-bg);
}
:global(html.vv-active) .term-view.fullscreen {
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
.icon-btn:hover { color: var(--text); background: var(--surface-3); }
.icon-btn:active { transform: scale(0.92); }
.icon-btn.active { color: var(--blue); border-color: var(--blue-border, rgba(96,165,250,.5)); background: var(--blue-soft); }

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
.head-menu button:hover { background: var(--surface-2); color: var(--text); }
.head-menu button.active { color: var(--blue); }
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
  border: var(--ui-bw, 1px) solid var(--blue-border, rgba(96, 165, 250, .5));
  border-radius: 999px;
}
.zoom-chip:hover { filter: brightness(1.15); }

@media (max-width: 639px) {
  .desktop-only { display: none; }
  .mobile-only { display: flex; }
}

.term-title { flex: 1; min-width: 0; }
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
.status-badge.working { color: var(--orange); border-color: var(--orange-border, rgba(251,146,60,.4)); background: var(--orange-soft); }
.status-badge.working .dot { background: var(--orange); animation: pulse 1.6s ease-in-out infinite; }
.status-badge.blocked { color: var(--red); border-color: var(--red-border, rgba(248,113,113,.4)); background: var(--red-soft); }
.status-badge.blocked .dot { background: var(--red); animation: pulse 0.85s ease-in-out infinite; }
.status-badge.done { color: var(--green); border-color: var(--green-border, rgba(52,211,153,.4)); background: var(--green-soft); }
.status-badge.done .dot { background: var(--green); }
.status-badge.clickable { cursor: pointer; transition: filter 0.15s; }
.status-badge.clickable:hover { filter: brightness(1.15); }

.term-main {
  position: relative;
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
}
/* Bottom-right, above the prompt line, out of the way of the text. */
.new-output {
  position: absolute;
  right: 14px;
  bottom: 40px;
  z-index: 14;
  padding: 5px 11px;
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  color: var(--blue);
  background: var(--surface);
  border: var(--ui-bw, 1px) solid var(--blue-border, rgba(96, 165, 250, .5));
  border-radius: 999px;
  box-shadow: var(--shadow-2);
}
.new-output:hover { background: var(--blue-soft); }

/* Sits just above the prompt line (term-scroll bottom padding + one line), so
   it never covers what is being typed. */
.suggest-float {
  position: absolute;
  left: 8px;
  right: 8px;
  bottom: 40px;
  z-index: 15;
}
.shell-note {
  position: absolute;
  top: 8px;
  right: 12px;
  z-index: 14;
  max-width: min(70%, 28rem);
  margin: 0;
  padding: 2px 8px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  pointer-events: none;
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  color: var(--amber);
  background: var(--surface);
  border: var(--ui-bw, 1px) solid var(--amber-border, rgba(251, 191, 36, 0.45));
  border-radius: 999px;
}

.term-scroll {
  flex: 1;
  min-height: 0;
  overflow: auto;
  overscroll-behavior: contain;
  background:
    radial-gradient(50% 150% at 50% 0%, #60a5fa0a, var(--term-bg) 70%),
    var(--term-bg);
  padding: 14px 16px 20px;
}
.term-body { font-size: calc(12.5px * var(--term-zoom, 1)); }

/* Wide screens: bump terminal font for readability */
@media (min-width: 1800px) {
  .term-body { font-size: calc(14.5px * var(--term-zoom, 1)); }
}

/* Shell inline input — rendered inline after terminal content on same line */
.term-body.shell { cursor: text; }
.inline-input-wrap {
  display: inline;
  position: relative;
  cursor: text;
}
.inline-text {
  color: var(--term-fg);
  font-family: var(--font-mono);
  white-space: pre;
}
.inline-cursor {
  display: inline-block;
  width: 7px;
  height: 14px;
  vertical-align: -2px;
  background: var(--green);
  margin-left: 1px;
}
.inline-input-wrap.focused .inline-cursor {
  animation: blink 1.1s step-end infinite;
}
.inline-input-wrap:not(.focused) .inline-cursor {
  opacity: 0.4;
}
.inline-input {
  position: absolute;
  top: 0; left: 0;
  width: 100%;
  height: 100%;
  opacity: 0;
  background: transparent;
  border: none;
  outline: none;
  color: transparent;
  caret-color: transparent;
  font-family: var(--font-mono);
  font-size: calc(12.5px * var(--term-zoom, 1));
  z-index: 10;
}
@media (min-width: 1800px) {
  .inline-input { font-size: calc(14.5px * var(--term-zoom, 1)); }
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

/* Desktop: larger terminal text (12.5px is tuned for mobile) */
@media (min-width: 900px) {
  .term-body { font-size: calc(14px * var(--term-zoom, 1)); }
  .inline-input { font-size: calc(14px * var(--term-zoom, 1)); }
}


</style>
