<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import AnsiStream from './AnsiStream.vue'
import { useCoreSessionsStore } from '../../stores/coreSessions'
import { EINK_TERM_PAINT_MS, useTheme } from '../../composables/useTheme'
import { hasSoftKeyboard } from '../../utils/softKeyboard'
import {
  VtEmulator,
  base64ToBytes,
  encodeKeyNameToVt,
  encodeKeyboardEventToVt,
} from '../../utils/vtEmulator'
import type { CoreAttachMode } from '../../api/types'

const props = withDefaults(
  defineProps<{
    sessionId: string
    mode: CoreAttachMode
    initialCols?: number
    initialRows?: number
    /** When omitted/undefined, AnsiStream uses built-in path extension matching; pass `[]` to disable links. */
    validPaths?: string[]
    highlight?: string
    zoom?: number
    fullscreen?: boolean
    underlayOverlap?: boolean
  }>(),
  {
    initialCols: 80,
    initialRows: 24,
    highlight: '',
    zoom: 1,
    fullscreen: false,
    underlayOverlap: false,
  },
)

const emit = defineEmits<{
  screenChange: [payload: {
    visibleText: string
    cols: number
    rows: number
    bracketedPaste: boolean
    appCursorKeys: boolean
  }]
  closed: [payload: { reason: string; exitCode?: number | null }]
  openFile: [payload: { path: string; line: number | null }]
  hits: [count: number]
}>()

const coreStore = useCoreSessionsStore()
const { isEink } = useTheme()

const viewportEl = ref<HTMLElement | null>(null)
const wrapEl = ref<HTMLElement | null>(null)
const ansiRef = ref<InstanceType<typeof AnsiStream> | null>(null)
const focused = ref(false)
const renderedSgr = ref('')
const hasPainted = ref(false)
const hasNewOutput = ref(false)
const gridCols = ref(props.initialCols || 80)
const gridRows = ref(props.initialRows || 24)
const bracketedPaste = ref(false)
const appCursorKeys = ref(false)

const SYNC_OUTPUT_TIMEOUT_MS = 150
const INITIAL_RESIZE_SETTLE_MS = 90

let emulator = new VtEmulator(gridCols.value, gridRows.value)
let unsubEvents: (() => void) | null = null
let paintTimer: ReturnType<typeof setTimeout> | null = null
let paintFrame: number | null = null
let syncFallbackTimer: ReturnType<typeof setTimeout> | null = null
let initialSettleTimer: ReturnType<typeof setTimeout> | null = null
let resizeTimer: ReturnType<typeof setTimeout> | null = null
let resizeObserver: ResizeObserver | null = null
let activeOpenedSessionId = ''
let charWidth = 8
let lineHeight = 19
let lastWrapWidth = 0
let lastWrapHeight = 0
let lastWindowHeight = 0
let stableTouchWidth = 0
let stableTouchHeight = 0
let stickBottom = true
let unmounted = false

const attachState = computed(() => coreStore.getAttach(props.sessionId))
const isOpen = computed(() => attachState.value?.status === 'open')
const isInteractive = computed(() => props.mode === 'interactive')
const showStatusBar = computed(() => {
  const st = attachState.value?.status
  return st === 'opening' || st === 'closed' || st === 'error'
})

function onViewportScroll() {
  const el = viewportEl.value
  if (!el) return
  const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight <= 32
  stickBottom = atBottom
  if (atBottom) {
    hasNewOutput.value = false
  }
}

function jumpToBottom() {
  stickBottom = true
  hasNewOutput.value = false
  const el = viewportEl.value
  if (el) el.scrollTop = el.scrollHeight
}

function publishScreen() {
  emit('screenChange', {
    visibleText: emulator.visiblePlainText(),
    cols: emulator.cols,
    rows: emulator.rows,
    bracketedPaste: emulator.bracketedPaste,
    appCursorKeys: emulator.appCursorKeys,
  })
}

function clearSyncFallbackTimer() {
  if (syncFallbackTimer) {
    clearTimeout(syncFallbackTimer)
    syncFallbackTimer = null
  }
}

function clearInitialSettleTimer() {
  if (initialSettleTimer) {
    clearTimeout(initialSettleTimer)
    initialSettleTimer = null
  }
}

function flushPaint() {
  clearSyncFallbackTimer()
  clearInitialSettleTimer()
  if (paintTimer) {
    clearTimeout(paintTimer)
    paintTimer = null
  }
  if (paintFrame !== null) {
    cancelAnimationFrame(paintFrame)
    paintFrame = null
  }
  // Sticky scroll: only pin to bottom when the viewport is already at (or near)
  // the bottom so reading scrollback isn't yanked away by incoming output.
  const el = viewportEl.value
  const stick = el ? el.scrollHeight - el.scrollTop - el.clientHeight <= 32 : true
  stickBottom = stick
  const prevSgr = renderedSgr.value
  const nextSgr = emulator.renderSgrText({
    includeScrollback: !emulator.altScreen,
    maxScrollback: 300,
    showCursor: isInteractive.value && focused.value,
  })
  renderedSgr.value = nextSgr
  hasPainted.value = true
  gridCols.value = emulator.cols
  gridRows.value = emulator.rows
  bracketedPaste.value = emulator.bracketedPaste
  appCursorKeys.value = emulator.appCursorKeys
  publishScreen()
  if (!stick && !emulator.altScreen && prevSgr && nextSgr !== prevSgr) {
    hasNewOutput.value = true
  } else if (stick) {
    hasNewOutput.value = false
  }
  void nextTick(() => {
    const cur = viewportEl.value
    if (cur && cur === el && stick && !emulator.altScreen) {
      cur.scrollTop = cur.scrollHeight
    }
  })
}

function schedulePaint() {
  if (isEink.value) {
    if (paintTimer) return
    paintTimer = setTimeout(flushPaint, EINK_TERM_PAINT_MS)
    return
  }
  if (paintFrame !== null) return
  paintFrame = requestAnimationFrame(() => {
    paintFrame = null
    flushPaint()
  })
}

function scheduleSyncFallbackPaint() {
  if (syncFallbackTimer) return
  syncFallbackTimer = setTimeout(() => {
    syncFallbackTimer = null
    flushPaint()
  }, SYNC_OUTPUT_TIMEOUT_MS)
}

function measureCellMetrics(): { cols: number; rows: number } | null {
  const el = viewportEl.value
  if (!el || typeof getComputedStyle === 'undefined') return null
  const w = el.clientWidth
  const h = el.clientHeight
  if (w <= 0 || h <= 0) return null
  try {
    // Measure against a real .ansi-stream <pre> so cell metrics match what the
    // painted stream actually renders, not the viewport's shorthand font.
    const probe = document.createElement('pre')
    probe.className = 'ansi-stream'
    probe.style.cssText = 'visibility:hidden;position:absolute;width:max-content;pointer-events:none'
    probe.textContent = 'M'.repeat(40)
    el.appendChild(probe)
    try {
      const rect = probe.getBoundingClientRect()
      if (rect.width > 0) charWidth = rect.width / 40
      if (rect.height > 0) lineHeight = rect.height
    } finally {
      probe.remove()
    }
  } catch {
    /* keep defaults in jsdom */
  }
  const cs = getComputedStyle(el)
  const px = (value: string) => Number.parseFloat(value) || 0
  let effectiveHeight = h
  if (hasSoftKeyboard()) {
    if (stableTouchWidth === 0 || Math.abs(w - stableTouchWidth) > 2) {
      stableTouchWidth = w
      stableTouchHeight = h
    } else if (h > stableTouchHeight) {
      stableTouchHeight = h
    }
    effectiveHeight = stableTouchHeight
  }
  const contentWidth = w - px(cs.paddingLeft) - px(cs.paddingRight)
  const contentHeight = effectiveHeight - px(cs.paddingTop) - px(cs.paddingBottom)
  const cols = Math.max(20, Math.min(300, Math.floor(contentWidth / Math.max(4, charWidth))))
  const rows = Math.max(8, Math.min(120, Math.floor(contentHeight / Math.max(10, lineHeight))))
  return { cols, rows }
}

function startAttach(resumed = false, preserveScreen = false) {
  stopAttach()
  const sid = props.sessionId
  if (!sid) return
  const wrap = wrapEl.value
  if (wrap) {
    lastWrapWidth = wrap.clientWidth
    lastWrapHeight = wrap.clientHeight
  }
  const openViewportWidth = viewportEl.value?.clientWidth ?? 0
  const openWindowHeight = typeof window !== 'undefined' ? window.innerHeight : 0
  lastWindowHeight = openWindowHeight

  const measured = isInteractive.value ? measureCellMetrics() : null
  const cols = measured?.cols || props.initialCols || 80
  const rows = measured?.rows || props.initialRows || 24
  const keepPainted = preserveScreen && renderedSgr.value !== ''
  let hasReceivedData = !keepPainted
  // When a fresh interactive attach changes width (e.g. a 160-col desktop
  // session opened on a narrow phone), Core pushes an immediate VT-reflow
  // snapshot and the TUI app redraws on SIGWINCH ~50-90ms later. Coalesce the
  // first paint briefly so the user sees one clean layout instead of watching
  // the temporary reflow snap into the real redraw.
  let initialResizeSettlePending =
    isInteractive.value &&
    !resumed &&
    !keepPainted &&
    Boolean(props.initialCols) &&
    cols !== props.initialCols

  emulator = new VtEmulator(cols, rows)
  gridCols.value = cols
  gridRows.value = rows
  bracketedPaste.value = false
  if (!keepPainted) {
    renderedSgr.value = ''
    hasPainted.value = false
    hasNewOutput.value = false
    stickBottom = true
  }

  unsubEvents = coreStore.onAttachEvent(sid, (ev) => {
    if (ev.kind === 'opened') {
      emulator.reset()
      emulator.resize(ev.msg.cols || cols, ev.msg.rows || rows)
      if (isInteractive.value && !resumed) {
        const current = measureCellMetrics()
        const elW = viewportEl.value?.clientWidth ?? 0
        const winH = typeof window !== 'undefined' ? window.innerHeight : 0
        const colsChanged = Boolean(current && current.cols !== emulator.cols)
        const rowsChanged = Boolean(current && current.rows !== emulator.rows)
        // Avoid sending a spurious height-only SIGWINCH right after mount when
        // sibling composer fit() (or a mobile soft keyboard) adjusted height
        // without changing viewport width or desktop window height.
        const realHeightChange =
          rowsChanged &&
          !hasSoftKeyboard() &&
          (ev.msg.rows !== rows || winH !== openWindowHeight || elW !== openViewportWidth)
        if (current && (colsChanged || realHeightChange)) {
          emulator.resize(current.cols, current.rows)
          coreStore.resizeAttach(sid, current.cols, current.rows)
        }
      }
      if (isInteractive.value && focused.value) coreStore.focusAttach(sid, true)
      gridCols.value = emulator.cols
      gridRows.value = emulator.rows
      bracketedPaste.value = emulator.bracketedPaste
      appCursorKeys.value = emulator.appCursorKeys
      return
    }
    if (ev.kind === 'resize') {
      // Per Core 0.1.21 protocol: apply incoming RESIZE before consuming the
      // replacement paint DATA frames that follow it.
      emulator.resize(ev.msg.cols, ev.msg.rows)
      gridCols.value = emulator.cols
      gridRows.value = emulator.rows
      return
    }
    if (ev.kind === 'data') {
      hasReceivedData = true
      const bytes = base64ToBytes(ev.msg.data_b64)
      const prevSyncSeq = emulator.syncFrameSeq
      emulator.writeBytes(bytes)
      if (emulator.syncOutput) {
        // Program is mid-frame inside DEC 2026 (?2026h..l): hold painting
        // until ?2026l arrives (capped by SYNC_OUTPUT_TIMEOUT_MS).
        initialResizeSettlePending = false
        clearInitialSettleTimer()
        scheduleSyncFallbackPaint()
      } else if (emulator.syncFrameSeq !== prevSyncSeq) {
        // A complete ?2026h..l synchronized frame just finished (in one chunk
        // or across multiple chunks) — paint promptly.
        initialResizeSettlePending = false
        clearInitialSettleTimer()
        clearSyncFallbackTimer()
        schedulePaint()
      } else if (initialResizeSettlePending) {
        if (!initialSettleTimer) {
          initialSettleTimer = setTimeout(() => {
            initialSettleTimer = null
            initialResizeSettlePending = false
            flushPaint()
          }, INITIAL_RESIZE_SETTLE_MS)
        }
      } else {
        clearSyncFallbackTimer()
        schedulePaint()
      }
      return
    }
    if (ev.kind === 'closed') {
      if (hasReceivedData) {
        flushPaint()
      }
      emit('closed', { reason: ev.msg.reason, exitCode: ev.msg.exit_code })
    }
  })

  activeOpenedSessionId = sid
  coreStore.openAttach(sid, props.mode, cols, rows, { history: 200, resumed })
}

function stopAttach() {
  clearSyncFallbackTimer()
  clearInitialSettleTimer()
  if (paintTimer) {
    clearTimeout(paintTimer)
    paintTimer = null
  }
  if (paintFrame !== null) {
    cancelAnimationFrame(paintFrame)
    paintFrame = null
  }
  if (resizeTimer) {
    clearTimeout(resizeTimer)
    resizeTimer = null
  }
  if (unsubEvents) {
    unsubEvents()
    unsubEvents = null
  }
  if (activeOpenedSessionId) {
    coreStore.closeAttach(activeOpenedSessionId)
    activeOpenedSessionId = ''
  }
}

function handleInteractiveResize(allowHeightOnly = false) {
  if (!isInteractive.value || !isOpen.value) return
  if (resizeTimer) clearTimeout(resizeTimer)
  resizeTimer = setTimeout(() => {
    resizeTimer = null
    if (!isInteractive.value || !isOpen.value) return
    const m = measureCellMetrics()
    if (!m) return
    const colsChanged = m.cols !== emulator.cols
    const rowsChanged = m.rows !== emulator.rows
    if (!colsChanged && (!rowsChanged || !allowHeightOnly)) return
    emulator.resize(m.cols, m.rows)
    coreStore.resizeAttach(props.sessionId, m.cols, m.rows)
    flushPaint()
  }, 150)
}

function onFocus() {
  focused.value = true
  if (isInteractive.value && isOpen.value) {
    coreStore.focusAttach(props.sessionId, true)
    flushPaint()
  }
}

function onBlur() {
  focused.value = false
  if (isInteractive.value && isOpen.value) {
    coreStore.focusAttach(props.sessionId, false)
    flushPaint()
  }
}

function onKeydown(e: KeyboardEvent) {
  if (!isInteractive.value) return
  e.stopPropagation()
  if (!isOpen.value) return
  const bytes = encodeKeyboardEventToVt(e, emulator.appCursorKeys)
  if (!bytes) return
  e.preventDefault()
  coreStore.sendAttachBytes(props.sessionId, bytes)
}

function onPaste(e: ClipboardEvent) {
  if (!isInteractive.value || !isOpen.value) return
  const text = e.clipboardData?.getData('text/plain') || ''
  if (!text) return
  e.preventDefault()
  e.stopPropagation()
  coreStore.sendAttachPrefill(props.sessionId, text, { paste: emulator.bracketedPaste, submit: false })
}

function sendKeyName(key: string): boolean {
  if (!isInteractive.value || !isOpen.value) return false
  const bytes = encodeKeyNameToVt(key, emulator.appCursorKeys)
  return coreStore.sendAttachBytes(props.sessionId, bytes)
}

function reconnect() {
  // Interactive reconnects pass resumed=true so we don't clobber desktop App's
  // grid size until the user interacts here. Keep the last painted screen
  // visible across reconnect so there is no blank flash while re-attaching.
  startAttach(isInteractive.value, Boolean(renderedSgr.value))
}

function focusTerminal() {
  viewportEl.value?.focus()
}

function setActiveHit(index: number, scroll = false) {
  ansiRef.value?.setActiveHit(index, scroll)
}

function getViewportEl(): HTMLElement | null {
  return viewportEl.value
}

defineExpose({ sendKeyName, focusTerminal, reconnect, setActiveHit, getViewportEl })

watch(
  () => [props.sessionId, props.mode] as const,
  () => {
    startAttach(false)
  },
)

watch(
  () => props.zoom,
  () => {
    void nextTick(() => handleInteractiveResize(true))
  },
)

watch(
  () => props.fullscreen,
  () => {
    stableTouchWidth = 0
    stableTouchHeight = 0
    void nextTick(() => handleInteractiveResize(true))
  },
)

const onFontReady = () => {
  if (!unmounted) handleInteractiveResize(false)
}

onMounted(() => {
  if (typeof ResizeObserver !== 'undefined' && wrapEl.value) {
    // Observe the wrapper, not the viewport: the internal status bar height must
    // not feed back into terminal resizes.
    resizeObserver = new ResizeObserver(() => {
      const w = wrapEl.value
      if (!w) return
      const nextW = w.clientWidth
      const nextH = w.clientHeight
      if (nextW === lastWrapWidth && nextH === lastWrapHeight) return
      const widthChanged = nextW !== lastWrapWidth
      const winH = typeof window !== 'undefined' ? window.innerHeight : 0
      const windowHeightChanged = winH !== lastWindowHeight
      lastWrapWidth = nextW
      lastWrapHeight = nextH
      lastWindowHeight = winH
      if (stickBottom && !emulator.altScreen && viewportEl.value) {
        viewportEl.value.scrollTop = viewportEl.value.scrollHeight
      }
      // On touch/soft-keyboard devices, height-only shrinks/expands come from
      // the virtual keyboard, browser chrome, or composer growth — never
      // SIGWINCH the PTY unless width actually changed. On desktop, only resize
      // on height-only change when the browser window itself resized (not when
      // TermInput auto-grows a line).
      if (widthChanged) {
        handleInteractiveResize(true)
      } else if (!hasSoftKeyboard() && windowHeightChanged) {
        handleInteractiveResize(true)
      }
    })
    resizeObserver.observe(wrapEl.value)
  }
  if (typeof document !== 'undefined' && document.fonts) {
    document.fonts.addEventListener?.('loadingdone', onFontReady)
    void document.fonts.ready?.then(onFontReady)
  }
  startAttach(false)
})

onUnmounted(() => {
  unmounted = true
  resizeObserver?.disconnect()
  resizeObserver = null
  if (typeof document !== 'undefined' && document.fonts) {
    document.fonts.removeEventListener?.('loadingdone', onFontReady)
  }
  stopAttach()
})
</script>

<template>
  <div
    ref="wrapEl"
    class="core-live-wrap"
    :data-grid="`${gridCols}×${gridRows}`"
    :data-bracketed-paste="bracketedPaste ? 'true' : 'false'"
  >
    <div v-if="showStatusBar" class="core-live-status" role="status">
      <span class="live-mode-pill" :class="mode">
        {{ mode === 'interactive' ? 'Live' : 'Observe' }}
      </span>
      <span v-if="attachState?.status === 'opening'" class="live-state-text">Connecting…</span>
      <span v-else-if="attachState?.status === 'closed'" class="live-state-text warn">
        Stream ended ({{ attachState.closeReason || 'closed' }})
      </span>
      <span v-else-if="attachState?.status === 'error'" class="live-state-text warn">
        {{ attachState.error || 'Attach error' }}
      </span>
      <button
        v-if="attachState?.status === 'closed' || attachState?.status === 'error'"
        type="button"
        class="live-reconnect-btn"
        @click="reconnect"
      >
        Reconnect
      </button>
    </div>

    <div
      ref="viewportEl"
      class="core-live-viewport"
      :class="{ interactive: isInteractive, focused: isInteractive && focused }"
      :style="{ '--term-zoom': props.zoom.toFixed(3) }"
      :tabindex="isInteractive ? 0 : -1"
      :role="isInteractive ? 'application' : 'region'"
      :aria-label="isInteractive ? 'Live interactive Core terminal' : 'Live read-only Core terminal'"
      @scroll.passive="onViewportScroll"
      @focus="onFocus"
      @blur="onBlur"
      @keydown="onKeydown"
      @paste="onPaste"
    >
      <div
        v-if="!renderedSgr && (attachState?.status === 'opening' || (attachState?.status === 'open' && !hasPainted))"
        class="term-loading"
        aria-live="polite"
      >
        <span class="bar"></span>
        <span class="bar"></span>
        <span class="bar"></span>
      </div>
      <AnsiStream
        v-else
        ref="ansiRef"
        :raw="renderedSgr || '(Waiting for terminal paint…)'"
        :valid-paths="validPaths"
        :highlight="highlight"
        :zoom="zoom"
        :fullscreen="fullscreen"
        :underlay-overlap="underlayOverlap"
        :padding-reserve="2"
        @open-file="emit('openFile', $event)"
        @hits="emit('hits', $event)"
      />
    </div>
    <button
      v-if="hasNewOutput"
      type="button"
      class="new-output"
      aria-label="Jump to new output"
      title="Jump to new output"
      @click="jumpToBottom"
    >↓ new output</button>
  </div>
</template>

<style scoped>
.core-live-wrap {
  position: relative;
  display: flex;
  flex-direction: column;
  flex: 1;
  min-height: 0;
}
.core-live-status {
  position: absolute;
  top: 0;
  left: 0;
  right: 0;
  z-index: 6;
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  padding: 6px 14px;
  border-bottom: 1px solid var(--border);
  background: var(--surface-2);
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  color: var(--muted);
}
.live-mode-pill {
  padding: 1px 7px;
  border-radius: 999px;
  border: 1px solid var(--border-strong);
  font-weight: 600;
}
.live-mode-pill.interactive {
  color: var(--green);
  border-color: var(--green);
}
.live-mode-pill.observe {
  color: var(--blue);
  border-color: var(--blue);
}
.live-grid-pill,
.live-meta-pill {
  padding: 1px 6px;
  border-radius: 4px;
  background: var(--surface);
  border: 1px solid var(--border);
}
.live-state-text.warn {
  color: var(--orange);
}
.live-reconnect-btn {
  margin-left: auto;
  padding: 2px 9px;
  border-radius: var(--radius);
  border: 1px solid var(--blue);
  background: transparent;
  color: var(--blue);
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  cursor: pointer;
}
.core-live-viewport {
  flex: 1;
  min-height: 0;
  overflow: auto;
  padding: 10px 14px;
  background:
    radial-gradient(50% 150% at 50% 0%, #60a5fa0a, var(--term-bg) 70%),
    var(--term-bg);
  font-size: calc(12.5px * var(--term-zoom, 1));
  outline: none;
}
@media (min-width: 900px) {
  .core-live-viewport { font-size: calc(14px * var(--term-zoom, 1)); }
}
@media (min-width: 1800px) {
  .core-live-viewport { font-size: calc(14.5px * var(--term-zoom, 1)); }
}
.core-live-viewport.interactive {
  cursor: text;
}
.core-live-viewport.focused {
  box-shadow: inset 0 0 0 1px var(--blue);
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
</style>
