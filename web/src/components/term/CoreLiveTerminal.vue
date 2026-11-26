<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import AnsiStream from './AnsiStream.vue'
import { useCoreSessionsStore } from '../../stores/coreSessions'
import { EINK_TERM_PAINT_MS, useTheme } from '../../composables/useTheme'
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
  }>(),
  {
    initialCols: 80,
    initialRows: 24,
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
}>()

const coreStore = useCoreSessionsStore()
const { isEink } = useTheme()

const viewportEl = ref<HTMLElement | null>(null)
const focused = ref(false)
const renderedSgr = ref('')
const gridCols = ref(props.initialCols || 80)
const gridRows = ref(props.initialRows || 24)
const bracketedPaste = ref(false)
const appCursorKeys = ref(false)

let emulator = new VtEmulator(gridCols.value, gridRows.value)
let unsubEvents: (() => void) | null = null
let paintTimer: ReturnType<typeof setTimeout> | null = null
let resizeTimer: ReturnType<typeof setTimeout> | null = null
let resizeObserver: ResizeObserver | null = null
let activeOpenedSessionId = ''
let charWidth = 8
let lineHeight = 19

const attachState = computed(() => coreStore.getAttach(props.sessionId))
const isOpen = computed(() => attachState.value?.status === 'open')
const isInteractive = computed(() => props.mode === 'interactive')

function flushPaint() {
  if (paintTimer) {
    clearTimeout(paintTimer)
    paintTimer = null
  }
  renderedSgr.value = emulator.renderSgrText({
    includeScrollback: !emulator.altScreen,
    maxScrollback: 300,
    showCursor: isInteractive.value && focused.value,
  })
  gridCols.value = emulator.cols
  gridRows.value = emulator.rows
  bracketedPaste.value = emulator.bracketedPaste
  appCursorKeys.value = emulator.appCursorKeys
  emit('screenChange', {
    visibleText: emulator.visiblePlainText(),
    cols: emulator.cols,
    rows: emulator.rows,
    bracketedPaste: emulator.bracketedPaste,
    appCursorKeys: emulator.appCursorKeys,
  })
  void nextTick(() => {
    const el = viewportEl.value
    if (el && !emulator.altScreen) {
      el.scrollTop = el.scrollHeight
    }
  })
}

function schedulePaint() {
  if (isEink.value) {
    if (paintTimer) return
    paintTimer = setTimeout(flushPaint, EINK_TERM_PAINT_MS)
    return
  }
  flushPaint()
}

function measureCellMetrics(): { cols: number; rows: number } | null {
  const el = viewportEl.value
  if (!el || typeof getComputedStyle === 'undefined') return null
  const w = el.clientWidth
  const h = el.clientHeight
  if (w <= 0 || h <= 0) return null
  try {
    const probe = document.createElement('span')
    const cs = getComputedStyle(el)
    probe.style.fontFamily = cs.fontFamily || 'monospace'
    probe.style.fontSize = cs.fontSize || '13px'
    probe.style.lineHeight = cs.lineHeight || '1.45'
    probe.style.visibility = 'hidden'
    probe.style.position = 'absolute'
    probe.textContent = 'M'.repeat(40)
    el.appendChild(probe)
    const rect = probe.getBoundingClientRect()
    el.removeChild(probe)
    if (rect.width > 0) charWidth = rect.width / 40
    if (rect.height > 0) lineHeight = rect.height
  } catch {
    /* keep defaults in jsdom */
  }
  const cols = Math.max(20, Math.min(300, Math.floor((w - 24) / Math.max(4, charWidth))))
  const rows = Math.max(8, Math.min(120, Math.floor((h - 16) / Math.max(10, lineHeight))))
  return { cols, rows }
}

function startAttach(resumed = false) {
  stopAttach()
  const sid = props.sessionId
  if (!sid) return

  const measured = isInteractive.value ? measureCellMetrics() : null
  const cols = measured?.cols || props.initialCols || 80
  const rows = measured?.rows || props.initialRows || 24
  emulator = new VtEmulator(cols, rows)
  gridCols.value = cols
  gridRows.value = rows
  bracketedPaste.value = false
  renderedSgr.value = ''

  unsubEvents = coreStore.onAttachEvent(sid, (ev) => {
    if (ev.kind === 'opened') {
      emulator.reset()
      emulator.resize(ev.msg.cols || cols, ev.msg.rows || rows)
      if (isInteractive.value && !resumed) {
        const current = measureCellMetrics()
        if (current && (current.cols !== emulator.cols || current.rows !== emulator.rows)) {
          emulator.resize(current.cols, current.rows)
          coreStore.resizeAttach(sid, current.cols, current.rows)
        }
      }
      flushPaint()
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
      const bytes = base64ToBytes(ev.msg.data_b64)
      emulator.writeBytes(bytes)
      schedulePaint()
      return
    }
    if (ev.kind === 'closed') {
      flushPaint()
      emit('closed', { reason: ev.msg.reason, exitCode: ev.msg.exit_code })
    }
  })

  activeOpenedSessionId = sid
  coreStore.openAttach(sid, props.mode, cols, rows, { history: 200, resumed })
}

function stopAttach() {
  if (paintTimer) {
    clearTimeout(paintTimer)
    paintTimer = null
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

function handleInteractiveResize() {
  if (!isInteractive.value || !isOpen.value) return
  if (resizeTimer) clearTimeout(resizeTimer)
  resizeTimer = setTimeout(() => {
    resizeTimer = null
    if (!isInteractive.value || !isOpen.value) return
    const m = measureCellMetrics()
    if (!m) return
    if (m.cols !== emulator.cols || m.rows !== emulator.rows) {
      emulator.resize(m.cols, m.rows)
      coreStore.resizeAttach(props.sessionId, m.cols, m.rows)
      flushPaint()
    }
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
  if (!isInteractive.value || !isOpen.value) return
  const bytes = encodeKeyboardEventToVt(e, emulator.appCursorKeys)
  if (!bytes) return
  e.preventDefault()
  e.stopPropagation()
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
  // grid size until the user interacts here.
  startAttach(isInteractive.value)
}

function focusTerminal() {
  viewportEl.value?.focus()
}

defineExpose({ sendKeyName, focusTerminal, reconnect })

watch(
  () => [props.sessionId, props.mode] as const,
  () => {
    startAttach(false)
  },
)

onMounted(() => {
  if (typeof ResizeObserver !== 'undefined' && viewportEl.value) {
    resizeObserver = new ResizeObserver(() => handleInteractiveResize())
    resizeObserver.observe(viewportEl.value)
  }
  startAttach(false)
})

onUnmounted(() => {
  resizeObserver?.disconnect()
  resizeObserver = null
  stopAttach()
})
</script>

<template>
  <div class="core-live-wrap">
    <div class="core-live-status" role="status">
      <span class="live-mode-pill" :class="mode">
        {{ mode === 'interactive' ? 'Live Interactive' : 'Live Observe (read-only)' }}
      </span>
      <span class="live-grid-pill">{{ gridCols }}×{{ gridRows }}</span>
      <span v-if="mode === 'observe' && attachState?.resizeNotifications" class="live-meta-pill">
        grid-synced
      </span>
      <span v-if="mode === 'interactive' && bracketedPaste" class="live-meta-pill">
        bracketed-paste
      </span>
      <span v-if="attachState?.status === 'opening'" class="live-state-text">Connecting stream…</span>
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
      :tabindex="isInteractive ? 0 : -1"
      :role="isInteractive ? 'application' : 'region'"
      :aria-label="isInteractive ? 'Live interactive Core terminal' : 'Live read-only Core terminal'"
      @focus="onFocus"
      @blur="onBlur"
      @keydown="onKeydown"
      @paste="onPaste"
    >
      <div v-if="attachState?.status === 'opening' && !renderedSgr" class="live-empty">
        Opening framed VT stream…
      </div>
      <AnsiStream v-else :raw="renderedSgr || '(Waiting for terminal paint…)'" />
    </div>
  </div>
</template>

<style scoped>
.core-live-wrap {
  display: flex;
  flex-direction: column;
  flex: 1;
  min-height: 0;
}
.core-live-status {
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
  flex-shrink: 0;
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
  background: var(--term-bg, var(--bg));
  font-size: var(--text-sm);
  outline: none;
}
.core-live-viewport.interactive {
  cursor: text;
}
.core-live-viewport.focused {
  box-shadow: inset 0 0 0 1px var(--blue);
}
.live-empty {
  color: var(--muted);
  font-family: var(--font-mono);
  font-size: var(--text-xs);
  padding: 12px 0;
}
</style>
