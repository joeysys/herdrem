<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useTerminalStore } from '../../stores/terminal'
import { useCmdHistoryStore } from '../../stores/cmdHistory'
import { agentTypeName, paneTitle, useConnectionStore } from '../../stores/connection'
import { useHistorySuggest } from '../../composables/useHistorySuggest'
import { useWrappingInput } from '../../composables/useWrappingInput'
import { whereOf } from '../../utils/cmdHistory'
import { useTunnelsStore } from '../../stores/tunnels'
import { useHaptic } from '../../composables/useHaptic'
import { useKeyRepeat } from '../../composables/useKeyRepeat'
import { useQuickPopover } from '../../composables/useQuickPopover'
import {
  detectMenu, isCursorAgent, cursorKeySequence, isStickyChoice, menuLabel,
} from '../../utils/menu'
import { insertSnippet, prependSnippet } from '../../utils/inputFill'
import { autoFocus } from '../../utils/softKeyboard'
import type { Pane } from '../../api/types'
import { uid } from '../../utils/id'
import { promptChecked } from '../../utils/guard'
import { isSecretPrompt, lastNonEmptyLine } from '../../utils/secret'
import { approvalNotes, waitAck, type AckResult } from '../../stores/sendAck'
import { useKeyRowConfig } from '../../composables/useKeyRowConfig'
import ArrowPad from './ArrowPad.vue'
import HistorySuggest from './HistorySuggest.vue'
import KeyRowConfigModal from './KeyRowConfigModal.vue'

const props = defineProps<{ pane: Pane | null }>()
const emit = defineEmits<{ edit: []; history: [] }>()
const term = useTerminalStore()
const history = useCmdHistoryStore()
const tunnelsStore = useTunnelsStore()
const { haptic } = useHaptic()
const { start, stop } = useKeyRepeat()

const text = ref('')
const filledText = ref('')
const phase = ref<'idle' | 'sending'>('idle')
const sendNote = ref('')
const cmdInputEl = ref<HTMLTextAreaElement | null>(null)
const secretInputEl = ref<HTMLInputElement | null>(null)
const conn = useConnectionStore()
let alive = true
let sendGen = 0
const showArrows = ref(false)
const arrowBtnEl = ref<HTMLElement | null>(null)
const rootEl = ref<HTMLElement | null>(null)
const arrowPos = ref({ left: -1, right: -1, bottom: 0 })
const isDesktop = ref(typeof window !== 'undefined' && window.matchMedia('(hover: hover) and (pointer: fine)').matches)

function toggleArrows() {
  showArrows.value = !showArrows.value
  if (showArrows.value && arrowBtnEl.value) {
    const r = arrowBtnEl.value.getBoundingClientRect()
    // Anchor above the whole input block (not the button's top edge) so the
    // pad clears the command row being typed into, with a small visual gap.
    const top = rootEl.value?.getBoundingClientRect().top ?? r.top
    const bottom = window.innerHeight - top + 12
    if (isDesktop.value) {
      arrowPos.value = { left: r.left, right: -1, bottom }
    } else {
      // Mobile: right-align
      arrowPos.value = { left: -1, right: 12, bottom }
    }
  }
}

const secretLine = computed(() => {
  if (!conn.hasFeature('secret-input')) return ''
  const line = lastNonEmptyLine(term.content)
  return isSecretPrompt(line) ? line : ''
})
const secretMode = computed(() => secretLine.value !== '')
const capturedTail = ref('')
const checked = computed(() => promptChecked(props.pane))
const paneNote = computed(() => (props.pane ? approvalNotes.value[props.pane.pane_id] || '' : ''))

// Restore draft when pane changes. A password field never shows the draft.
watch(
  () => props.pane?.pane_id,
  (id) => {
    capturedTail.value = ''
    filledText.value = ''
    sendNote.value = ''
    phase.value = 'idle'
    sendGen++
    if (!id) {
      text.value = ''
      return
    }
    text.value = secretMode.value ? '' : term.getInputDraft(id)
    if (secretMode.value) capturedTail.value = secretLine.value
  },
  { immediate: true },
)
// Persist draft on change. Secret text stays out of drafts and history.
watch(text, (t) => {
  if (secretMode.value) return
  if (props.pane?.pane_id) term.setInputDraft(props.pane.pane_id, t)
})

// Remember the prompt line when it is recognized. A later prompt clears what
// was typed for the previous one and keeps the new line for expect_tail.
watch(secretLine, (line, prev) => {
  if (line === prev) return
  if (prev) text.value = ''
  capturedTail.value = line
  if (line) filledText.value = ''
}, { immediate: true })
watch(secretMode, (on, was) => {
  if (on) {
    text.value = ''
    filledText.value = ''
    return
  }
  if (was && props.pane?.pane_id) text.value = term.getInputDraft(props.pane.pane_id)
})

function blankSecret() {
  if (!secretMode.value) return
  text.value = ''
}
function onPageHide() {
  if (document.visibilityState === 'hidden') blankSecret()
}
onMounted(() => document.addEventListener('visibilitychange', onPageHide))
onUnmounted(() => {
  alive = false
  document.removeEventListener('visibilitychange', onPageHide)
})
watch(() => conn.status, (s) => {
  if (s === 'disconnected') blankSecret()
})

const isBlocked = computed(() => (props.pane?.status || '').toLowerCase().includes('block'))
const agentName = computed(() => String(props.pane?.display_agent || props.pane?.agent || ''))
const isCursor = computed(() => isCursorAgent(agentName.value))

// Approval can happen while the pane is already blocked, so clear the armed
// state both at the button and when the pane changes status.
watch(isBlocked, () => {
  filledText.value = ''
})

// --- quick popover (skills / agent cmds) ---
const qp = useQuickPopover(() => agentName.value, 'agent')
const qpBtnSkillsEl = ref<HTMLElement | null>(null)
const qpBtnCmdsEl = ref<HTMLElement | null>(null)
function openSkills() {
  qp.btnEl.value = qpBtnSkillsEl.value
  qp.toggle('skills')
}
function openCmds() {
  qp.btnEl.value = qpBtnCmdsEl.value
  qp.toggle('agentCmds')
}
function hoverSkills() {
  qp.btnEl.value = qpBtnSkillsEl.value
  qp.hoverOpen('skills')
}
function hoverCmds() {
  qp.btnEl.value = qpBtnCmdsEl.value
  qp.hoverOpen('agentCmds')
}
function qpFill(text: string) {
  haptic()
  onFill(text)
  qp.close()
}
function qpEdit() {
  emit('edit')
  qp.close()
}

// --- Ctrl modifier (auto-reset after send or 5s idle) ---
const ctrlActive = ref(false)
let ctrlTimer: ReturnType<typeof setTimeout> | null = null
const CTRL_SKIP = new Set(['Enter', 'Tab', 'Escape', 'Backspace', 'Up', 'Down', 'Left', 'Right'])

function toggleCtrl() {
  ctrlActive.value = !ctrlActive.value
  if (ctrlTimer) clearTimeout(ctrlTimer)
  if (ctrlActive.value) ctrlTimer = setTimeout(() => (ctrlActive.value = false), 5000)
}
function consumeCtrl(key: string): string {
  if (ctrlActive.value && !CTRL_SKIP.has(key) && key.length === 1) {
    resetCtrl()
    return 'Ctrl+' + key.toLowerCase()
  }
  resetCtrl()
  return key
}
function resetCtrl() {
  ctrlActive.value = false
  if (ctrlTimer) { clearTimeout(ctrlTimer); ctrlTimer = null }
}

// --- approval options: relay → client-parse fallback → generic ---
interface ApproveOption { payload: string; label: string; full: string; index: number; tone: 'yes' | 'no' | 'neutral'; sticky: boolean }

const approveOptions = computed<ApproveOption[]>(() => {
  const p = props.pane
  if (!p) return []
  let options = p.options || []
  let labels = p.option_labels || []

  if (!options.length && term.content) {
    const parsed = detectMenu(term.content)
    options = parsed.options
    labels = parsed.labels
  }
  if (!options.length) {
    return [
      { payload: 'y', label: 'y · approve', full: 'approve', index: 0, tone: 'yes', sticky: false },
      { payload: 'n', label: 'n · deny', full: 'deny', index: 1, tone: 'no', sticky: false },
    ]
  }
  return options.slice(0, 4).map((payload, i) => {
    const full = labels[i] || cursorLabel(payload)
    return {
      payload,
      label: menuLabel(full) || payload,
      full,
      index: i,
      tone: toneFor(payload, full),
      sticky: isStickyChoice(full),
    }
  })
})

function cursorLabel(payload: string): string {
  if (isCursor.value) {
    const map: Record<string, string> = { y: 'allow once', a: 'allow always', n: 'reject' }
    return map[payload] || payload
  }
  return payload
}

function toneFor(payload: string, label?: string): 'yes' | 'no' | 'neutral' {
  const s = `${payload} ${label || ''}`.toLowerCase()
  if (/\byes\b|approve|allow|accept|continue|^y\b/.test(s)) return 'yes'
  if (/\bno\b|deny|reject|abort|skip|^n\b/.test(s)) return 'no'
  return 'neutral'
}

function approve(opt: ApproveOption) {
  haptic(18)
  filledText.value = ''
  if (isCursor.value) {
    approveCursor(opt.index)
    return
  }
  term.respond(opt.payload, opt.index)
}

// Cursor menus move by arrow keys. One relay call checks prompt_id, then
// sends the whole sequence and stops if a key fails. Old relays have neither
// prompt-guard nor send-ack: keep the per-key path, and the card is not
// shown as checked.
function approveCursor(index: number) {
  const keys = cursorKeySequence(index)
  const guard = conn.hasFeature('prompt-guard')
  const ack = conn.hasFeature('send-ack')
  if (!guard && !ack) {
    term.sendKeySequence(keys)
    return
  }
  const paneId = props.pane?.pane_id || ''
  const requestId = ack ? uid() : undefined
  const ok = term.sendKeySequence(keys, {
    promptId: guard ? props.pane?.prompt_id : undefined,
    requestId,
  })
  if (!requestId) return
  if (!ok) {
    approvalNotes.value = { ...approvalNotes.value, [paneId]: 'Unconfirmed' }
    return
  }
  void waitAck(requestId, paneId, 'respond')
}

// --- keys & input ---
const { visibleItems: keyRowItems } = useKeyRowConfig('agent')
const showConfig = ref(false)

function openConfig() {
  qp.close()
  showArrows.value = false
  showConfig.value = true
}

// Two-phase send: first click fills text into term (no Enter),
// second click sends Enter to execute.
const isArmed = computed(() => filledText.value !== '' && !secretMode.value)

// Remember a prompt once it is actually submitted (Enter), not when it is
// merely filled into the agent's input.
function recordPrompt(sent: string) {
  const p = props.pane
  history.record(sent, {
    kind: 'ag',
    ...whereOf(p),
    agent: p ? agentTypeName(p) : undefined,
    label: p ? paneTitle(p) : undefined,
  })
}

function sendKey(key: string) {
  haptic(8)
  const k = consumeCtrl(key)
  // The Enter key button also submits whatever was filled in.
  // Other keys stay fire-and-forget so the row does not wait on a receipt.
  if (k === 'Enter' && filledText.value) {
    if (conn.hasFeature('send-ack')) {
      confirmArmed()
      return
    }
    recordPrompt(filledText.value)
  }
  term.sendKey(k)
  filledText.value = '' // any key press disarms
}

function pressSpecial(k: { key: string; repeat?: boolean }) {
  if (k.repeat) start(() => sendKey(k.key))
  else sendKey(k.key)
}

function onArrowKey(key: string) {
  term.sendKey(consumeCtrl(key))
  filledText.value = ''
}

function failNote(result: AckResult) {
  sendNote.value = result.ok ? '' : result.reason === 'unconfirmed' ? 'Unconfirmed' : result.message
}

// Follow one composer send. The callback runs only if this pane is still current.
function trackInput(requestId: string, onDone: (result: AckResult) => void) {
  const paneId = props.pane?.pane_id
  const gen = ++sendGen
  phase.value = 'sending'
  sendNote.value = 'Sending'
  void waitAck(requestId, paneId || '', 'input').then((result) => {
    if (!alive || gen !== sendGen || props.pane?.pane_id !== paneId) return
    releaseSendFocus()
    onDone(result)
  })
}

// readonly keeps the field focused while a receipt is in flight. If focus
// still landed on body, put it back when the receipt arrives.
function releaseSendFocus() {
  phase.value = 'idle'
  if (document.activeElement === document.body) focusInput()
}

function markUnconfirmed() {
  releaseSendFocus()
  sendNote.value = 'Unconfirmed'
}

function submitSecret(body: string) {
  const ack = conn.hasFeature('send-ack')
  const requestId = ack ? uid() : undefined
  const extra = requestId || capturedTail.value ? { requestId, expectTail: capturedTail.value || undefined } : undefined
  const ok = extra ? term.sendText(body, true, extra) : term.sendText(body, true)
  text.value = ''
  filledText.value = ''
  if (!ack || !requestId) {
    sendNote.value = ''
    return
  }
  if (!ok) {
    markUnconfirmed()
    return
  }
  trackInput(requestId, (result) => {
    if (result.ok) sendNote.value = ''
    else failNote(result)
  })
}

function cancelSecret() {
  sendGen++
  phase.value = 'idle'
  sendNote.value = ''
  text.value = ''
  filledText.value = ''
  term.sendKey('Ctrl+c')
}

function confirmArmed() {
  const remembered = filledText.value
  if (!conn.hasFeature('send-ack')) {
    recordPrompt(remembered)
    term.sendKey('Enter')
    text.value = ''
    filledText.value = ''
    return
  }
  const id = uid()
  const ok = term.sendKey('Enter', id)
  if (!ok) {
    markUnconfirmed()
    return
  }
  trackInput(id, (result) => {
    if (!result.ok) {
      failNote(result)
      return
    }
    sendNote.value = ''
    recordPrompt(remembered)
    text.value = ''
    filledText.value = ''
  })
}

function deliverFill(body: string) {
  if (!conn.hasFeature('send-ack')) {
    term.sendText(body, false)
    filledText.value = body
    text.value = ''
    return
  }
  const id = uid()
  const ok = term.sendText(body, false, { requestId: id })
  if (!ok) {
    markUnconfirmed()
    return
  }
  trackInput(id, (result) => {
    if (!result.ok) {
      failNote(result)
      return
    }
    sendNote.value = ''
    filledText.value = body
    text.value = ''
  })
}

function submit(): boolean {
  if (phase.value === 'sending') return false
  if (secretMode.value) {
    if (!text.value) return false
    haptic()
    submitSecret(text.value)
    return true
  }
  const rawText = text.value.trim()
  // Use !tunnel prefix instead of /tunnel to avoid hijacking shell input.
  // The ! prefix is a common command-mode convention and won't conflict with
  // programs that accept /tunnel as literal input.
  const tunnelMatch = rawText.match(/^!tunnel\s+(\d+)$/i)
  if (tunnelMatch) {
    const port = parseInt(tunnelMatch[1], 10)
    if (port > 0 && port <= 65535) {
      haptic()
      tunnelsStore.createTunnel(port)
      tunnelsStore.showPanel = true
      text.value = ''
      filledText.value = ''
      return true
    }
  }

  if (isArmed.value) {
    haptic()
    confirmArmed()
    return true
  }
  // First click: fill text into term without submitting
  const t = text.value
  if (!t) return false
  haptic()
  deliverFill(t)
  return true
}

function submitOrEnter() {
  if (phase.value === 'sending') return
  if (submit()) return
  sendKey('Enter')
}

function onSecretEnter(e: KeyboardEvent) {
  if (e.isComposing || e.ctrlKey || e.metaKey || e.altKey) return
  e.preventDefault()
  if (e.repeat) return
  submitOrEnter()
}

// Enter submits (or sends Enter when the button has no action); long text
// wraps; Shift+Enter adds a line where the relay can paste multi-line text.
const canMultiline = () => conn.hasFeature('send-text-paste')
const wrap = useWrappingInput(cmdInputEl, text, submitOrEnter, canMultiline)

function onCmdKeydown(e: KeyboardEvent) {
  wrap.onKeydown(e)
  suggest.onKeydown(e)
}

function onInput() {
  wrap.onInput()
  // New text typed — disarm so next send re-fills
  filledText.value = ''
  if (phase.value !== 'sending') sendNote.value = ''
}

function onSecretInput() {
  if (phase.value !== 'sending') sendNote.value = ''
}

// Ctrl+Enter: quick send — fill text + Enter in one shot (skips two-phase)
function focusInput() {
  if (secretMode.value) secretInputEl.value?.focus()
  else cmdInputEl.value?.focus()
}

function insertText(ch: string) {
  const el = cmdInputEl.value
  const value = text.value
  const start = el?.selectionStart ?? value.length
  const end = el?.selectionEnd ?? start
  text.value = value.slice(0, start) + ch + value.slice(end)
  nextTick(() => {
    el?.focus()
    const at = start + ch.length
    el?.setSelectionRange(at, at)
  })
}

defineExpose({ focusInput, insertText })

function quickSend(e?: KeyboardEvent) {
  if (e?.repeat || phase.value === 'sending') return
  haptic()
  const t = text.value
  if (!t) return
  if (secretMode.value) {
    submitSecret(t)
    return
  }
  if (!conn.hasFeature('send-ack')) {
    term.sendText(t, true)
    recordPrompt(t)
    text.value = ''
    filledText.value = ''
    return
  }
  const id = uid()
  const ok = term.sendText(t, true, { requestId: id })
  if (!ok) {
    markUnconfirmed()
    return
  }
  trackInput(id, (result) => {
    if (!result.ok) {
      failNote(result)
      return
    }
    sendNote.value = ''
    recordPrompt(t)
    text.value = ''
    filledText.value = ''
  })
}

function onFill(t: string) {
  // Skill/command chips prepend: "cmd <existing>" keeps the typed context.
  insertIntoInput(t, 'prepend')
  filledText.value = '' // chip fill doesn't send to term, so disarm
}

// Merge fill text into the input: 'append' inserts at the cursor (end when
// the input isn't focused) with space padding; 'prepend' puts it at the front
// with a trailing space; 'replace' swaps the whole input (history picks).
// Focus lands after the inserted text. Only a history pick is an explicit
// typing action; other fills leave the soft keyboard as it was.
function insertIntoInput(snippet: string, kind: 'append' | 'prepend' | 'replace') {
  const el = cmdInputEl.value
  const r =
    kind === 'replace'
      ? { text: snippet, cursor: snippet.length }
      : kind === 'prepend'
        ? prependSnippet(text.value, snippet)
        : insertSnippet(text.value, el ? el.selectionStart : null, snippet)
  text.value = r.text
  nextTick(() => {
    if (!el) return
    if (kind === 'replace') el.focus()
    else if (!autoFocus(el)) return
    el.setSelectionRange(r.cursor, r.cursor)
  })
}

// react to fill requests from the todo panel / file browser (append into the
// current input instead of replacing it)
watch(
  () => term.fillSignal,
  (sig) => {
    if (secretMode.value) return
    if (sig) insertIntoInput(sig.text, sig.kind)
  },
)

// --- prompt history: inline suggestions + Ctrl/Cmd+R (installed window only) ---
const inputFocused = ref(false)
function acceptSuggestion(t: string) {
  filledText.value = '' // a different text than what was filled: disarm
  insertIntoInput(t, 'replace')
}
const suggest = useHistorySuggest({
  text,
  kind: 'ag',
  where: () => whereOf(props.pane),
  enabled: () => inputFocused.value && !secretMode.value,
  accept: acceptSuggestion,
  openHistory: () => emit('history'),
})
</script>

<template>
  <div ref="rootEl" class="term-input">
    <div v-if="isBlocked" class="approve-bar" role="group" aria-label="Approve agent">
      <span class="approve-label">waiting</span>
      <span v-if="checked" class="qa-checked">Verified</span>
      <p v-if="paneNote" class="qa-note" role="status">{{ paneNote }}</p>
      <button
        v-for="opt in approveOptions"
        :key="opt.payload + opt.index"
        type="button"
        class="appr-btn"
        :class="[opt.tone, { sticky: opt.sticky }]"
        :title="opt.full"
        @click="approve(opt)"
      >{{ opt.label }}</button>
    </div>

    <div class="key-row">
      <template v-for="item in keyRowItems" :key="item.id">
        <div v-if="item.id === 'skills'" class="qp-wrap" @mouseleave="qp.hoverClose()">
          <button
            :ref="(el) => { if (el) qpBtnSkillsEl = el as HTMLElement }"
            type="button"
            class="key qp-btn skills"
            :class="{ on: qp.open.value === 'skills' }"
            :disabled="!qp.skillItems.value.length"
            aria-label="Skills"
            title="Skills"
            @click.stop="openSkills"
            @pointerdown.prevent
            @mouseenter="hoverSkills"
          ><svg class="skill-icon" viewBox="0 0 24 24" width="14" height="14" fill="currentColor" aria-hidden="true"><path d="M13 2L3 14h7l-1 8 10-12h-7l1-8z"/></svg></button>
        </div>
        <div v-else-if="item.id === 'agentCmds'" class="qp-wrap" @mouseleave="qp.hoverClose()">
          <button
            :ref="(el) => { if (el) qpBtnCmdsEl = el as HTMLElement }"
            type="button"
            class="key qp-btn cmds"
            :class="{ on: qp.open.value === 'agentCmds' }"
            :disabled="!qp.agentCmdItems.value.length"
            aria-label="Agent commands"
            title="Agent commands"
            @click.stop="openCmds"
            @pointerdown.prevent
            @mouseenter="hoverCmds"
          >▶</button>
        </div>
        <button
          v-else-if="item.id === 'arrows'"
          :ref="(el) => { if (el) arrowBtnEl = el as HTMLElement }"
          type="button"
          class="key arrows"
          :class="{ active: showArrows }"
          aria-label="Arrow pad"
          title="Arrow keys pad"
          @click="toggleArrows"
          @pointerdown.prevent
        >⌖</button>
        <button
          v-else-if="item.id === 'ctrl'"
          type="button"
          class="key ctrl"
          :class="{ active: ctrlActive }"
          aria-label="Ctrl modifier"
          :aria-pressed="ctrlActive"
          title="Ctrl modifier (next key sent as Ctrl+key)"
          @click="toggleCtrl"
        >ctrl</button>
        <button
          v-else-if="item.key"
          type="button"
          class="key"
          :class="{ danger: item.danger }"
          :aria-label="item.key"
          :title="item.key"
          @pointerdown="pressSpecial(item as { key: string; repeat?: boolean })"
          @pointerup="stop"
          @pointerleave="stop"
        >{{ item.label }}</button>
      </template>
      <button
        type="button"
        class="key config-btn"
        aria-label="Customize keys"
        title="Customize shortcut keys"
        @click="openConfig"
        @pointerdown.prevent
      >⚙</button>
    </div>

    <Teleport to="body">
      <KeyRowConfigModal
        v-if="showConfig"
        type="agent"
        @close="showConfig = false"
      />
    </Teleport>

    <Teleport to="body">
      <div v-if="qp.open.value === 'skills'" class="qp-pop" :style="{ left: qp.pos.value.left + 'px', bottom: qp.pos.value.bottom + 'px' }" @click.stop @mouseenter="qp.cancelClose()" @mouseleave="qp.hoverClose()">
        <button
          v-for="(s, i) in qp.skillItems.value"
          :key="'sk' + i"
          type="button"
          class="qp-item"
          :title="s.text"
          @click="qpFill(s.text)"
        >{{ s.label }}</button>
        <button type="button" class="qp-edit" @click="qpEdit">✎ edit skills</button>
      </div>
      <div v-if="qp.open.value === 'agentCmds'" class="qp-pop" :style="{ left: qp.pos.value.left + 'px', bottom: qp.pos.value.bottom + 'px' }" @click.stop @mouseenter="qp.cancelClose()" @mouseleave="qp.hoverClose()">
        <button
          v-for="(c, i) in qp.agentCmdItems.value"
          :key="'ac' + i"
          type="button"
          class="qp-item"
          :title="c"
          @click="qpFill(c)"
        >{{ c.length > 30 ? c.slice(0, 30) + '…' : c }}</button>
        <button type="button" class="qp-edit" @click="qpEdit">✎ edit commands</button>
      </div>
    </Teleport>

    <!-- Floats above the input (absolute): showing it never shifts the layout. -->
    <HistorySuggest
      v-if="!secretMode"
      class="suggest-float"
      :items="suggest.suggestions.value"
      :typed="text"
      :active="suggest.active.value"
      @pick="acceptSuggestion"
    />

    <p v-if="sendNote" class="send-note" role="status" :title="sendNote">{{ sendNote }}</p>
    <form class="input-row" @submit.prevent="submit">
      <span class="prompt" aria-hidden="true">❯</span>
      <input
        v-if="secretMode"
        ref="secretInputEl"
        v-model="text"
        class="cmd"
        type="password"
        autocomplete="off"
        autocapitalize="off"
        autocorrect="off"
        spellcheck="false"
        enterkeyhint="send"
        aria-label="Password"
        placeholder="password"
        :readonly="phase === 'sending'"
        @input="onSecretInput"
        @focus="inputFocused = true"
        @blur="inputFocused = false"
        @keydown.ctrl.enter.prevent="quickSend"
        @keydown.meta.enter.prevent="quickSend"
        @keydown.enter="onSecretEnter"
      />
      <textarea
        v-else
        ref="cmdInputEl"
        v-model="text"
        class="cmd"
        rows="1"
        :placeholder="isArmed ? 'press send to execute…' : 'send to pane…'"
        autocomplete="off"
        autocapitalize="off"
        autocorrect="off"
        spellcheck="false"
        :enterkeyhint="wrap.enterKeyHint.value"
        aria-label="Command to send to pane"
        :readonly="phase === 'sending'"
        @beforeinput="wrap.onBeforeInput"
        @input="onInput"
        @focus="inputFocused = true"
        @blur="inputFocused = false"
        @keydown.ctrl.enter.prevent="quickSend"
        @keydown.meta.enter.prevent="quickSend"
        @keydown="onCmdKeydown"
      ></textarea>
      <button v-if="secretMode" type="button" class="send-btn" aria-label="Cancel" @click="cancelSecret">Cancel</button>
      <button type="submit" class="send-btn" :class="{ armed: isArmed }" :disabled="phase === 'sending' || (!text.length && !isArmed)" :aria-label="secretMode ? 'Send password' : (isArmed ? 'Send command to pane' : 'Fill command into terminal')">
        {{ secretMode || isArmed ? 'send' : 'fill' }}
      </button>
    </form>

    <Teleport to="body">
      <div v-if="showArrows" class="arrow-pop" :style="{
        left: arrowPos.left >= 0 ? arrowPos.left + 'px' : 'auto',
        right: arrowPos.right >= 0 ? arrowPos.right + 'px' : 'auto',
        bottom: arrowPos.bottom + 'px',
      }" @click.stop>
        <ArrowPad @key="onArrowKey" />
      </div>
    </Teleport>
  </div>
</template>

<style scoped>
.term-input {
  position: relative;
  flex-shrink: 0;
  border-top: var(--ui-bw, 1px) solid var(--border);
  background: var(--term-input-bg);
  padding: 8px 12px calc(10px + env(safe-area-inset-bottom, 0px));
}

/* Above the input row, over the terminal output — never in the layout flow. */
.suggest-float {
  position: absolute;
  left: 8px;
  right: 8px;
  bottom: calc(100% + 6px);
  z-index: 15;
}

.approve-bar {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: 8px;
  margin-bottom: 9px;
  padding: 7px 10px;
  border-radius: var(--radius);
  border: var(--ui-bw, 1px) solid var(--red-border, rgba(248, 113, 113, 0.35));
  background: linear-gradient(90deg, var(--red-soft), transparent 80%);
  animation: view-in 0.2s ease both;
}
.approve-label {
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  text-transform: uppercase;
  letter-spacing: 0.14em;
  color: var(--red);
  animation: pulse 1.2s ease-in-out infinite;
}
.qa-checked {
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  letter-spacing: 0.08em;
  color: var(--green);
}
.qa-note {
  margin: 0;
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  color: var(--amber);
}
/* Floats over the terminal edge. A line in the flow would shrink the term. */
.send-note {
  position: absolute;
  right: 12px;
  bottom: calc(100% + 6px);
  z-index: 16;
  max-width: min(72%, 28rem);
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
.appr-btn {
  font-family: var(--font-mono);
  font-size: var(--text-sm);
  font-weight: 700;
  padding: 7px 14px;
  border-radius: var(--radius);
  border: var(--ui-bw, 1px) solid;
  transition: transform 0.1s, filter 0.15s;
}
.appr-btn:active { transform: scale(0.94); }
.appr-btn.yes { color: var(--on-green, #06281a); background: var(--green); border-color: var(--green); }
.appr-btn.yes:hover { filter: brightness(1.12); }
.appr-btn.no { color: var(--red); background: transparent; border-color: var(--red-border, rgba(248, 113, 113, 0.5)); }
.appr-btn.no:hover { background: var(--red-soft); }
.appr-btn.neutral { color: var(--text-dim); background: var(--surface-2); border-color: var(--border-strong); }
.appr-btn.neutral:hover { background: var(--surface-3); color: var(--text); }
.appr-btn.sticky { box-shadow: 0 0 0 2px var(--amber-border, rgba(251, 191, 36, 0.35)); border-style: dashed; }

.key-row { display: flex; gap: 6px; margin-bottom: 6px; padding-bottom: 2px; overflow-x: auto; scrollbar-width: none; }
.key-row::-webkit-scrollbar { display: none; }
.key { flex-shrink: 0; }
.key {
  font-family: var(--font-mono);
  font-size: var(--text-xs);
  font-weight: 600;
  color: var(--text-dim);
  background: var(--surface-2);
  border: var(--ui-bw, 1px) solid var(--border);
  border-bottom-width: 2px;
  border-radius: var(--radius);
  padding: 5px 12px;
  user-select: none;
  transition: transform 0.08s, background 0.15s, color 0.15s;
}
.key:hover { background: var(--surface-3); color: var(--text); }
.key:active { transform: translateY(1px); border-bottom-width: var(--ui-bw, 1px); }
.key.danger { color: var(--red); }
.key.danger:hover { background: var(--red-soft); }
.key.ctrl.active, .key.arrows.active {
  color: var(--blue);
  background: var(--blue-soft);
  border-color: var(--blue-border, rgba(96, 165, 250, 0.5));
}
.key.config-btn {
  color: var(--muted);
  padding: 5px 8px;
}
.key.config-btn:hover {
  color: var(--text);
}

.input-row {
  display: flex;
  align-items: flex-end;
  gap: 9px;
  background: var(--term-bg);
  border: var(--ui-bw, 1px) solid var(--border);
  border-radius: var(--radius);
  padding: 6px 10px;
  transition: border-color 0.2s, box-shadow 0.2s;
}
.input-row:focus-within {
  border-color: var(--blue-border, rgba(96, 165, 250, 0.5));
  box-shadow: 0 0 0 3px rgba(96, 165, 250, 0.12);
}
.prompt {
  color: var(--green);
  font-family: var(--font-mono);
  font-weight: 700;
  align-self: flex-start;
  line-height: 28px;
}
.cmd {
  flex: 1; min-width: 0;
  background: transparent; border: none; outline: none;
  color: var(--term-fg);
  font-family: var(--font-mono);
  font-size: var(--text-sm);
  caret-color: var(--green);
  /* a textarea that wraps long text and grows up to six lines */
  display: block;
  margin: 0;
  padding: 4px 0;
  min-height: 28px;
  resize: none;
  line-height: 1.45;
  max-height: calc(1.45em * 6 + 8px);
  overflow-y: auto;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
}
.cmd::placeholder { color: var(--faint); }
.send-btn {
  font-family: var(--font-mono);
  font-size: var(--text-xs);
  font-weight: 700;
  text-transform: uppercase;
  letter-spacing: 0.08em;
  color: var(--blue);
  background: var(--blue-soft);
  border: var(--ui-bw, 1px) solid var(--blue-border, rgba(96, 165, 250, 0.4));
  border-radius: var(--radius);
  padding: 6px 14px;
  transition: opacity 0.15s, filter 0.15s, transform 0.1s;
}
.send-btn:hover:not(:disabled) { filter: brightness(1.2); }
.send-btn:active:not(:disabled) { transform: scale(0.94); }
.send-btn:disabled { opacity: var(--disabled-opacity, 0.35); border-style: var(--disabled-bs, solid); cursor: default; }
.send-btn.armed { color: var(--on-green, #06281a); background: var(--green); border-color: var(--green); }

/* Quick popover buttons inline in key-row */
.qp-wrap { position: relative; flex-shrink: 0; }
.qp-btn { height: 28px; display: inline-grid; place-items: center; line-height: 1; }
.qp-btn:active { transform: none; border-bottom-width: 2px; }
.qp-btn.skills.on { color: var(--amber); border-color: var(--amber-border, rgba(251,191,36,.5)); background: var(--amber-soft); }
.qp-btn.cmds.on { color: var(--blue); border-color: var(--blue-border, rgba(96,165,250,.5)); background: var(--blue-soft); }
.skill-icon { display: block; }
</style>

<style>
/* Teleported popover — global, position: fixed to escape overflow */
.qp-pop {
  position: fixed;
  z-index: 9999;
  min-width: 160px;
  max-width: 280px;
  max-height: 240px;
  overflow-y: auto;
  background: var(--surface);
  border: 1px solid var(--border-strong);
  border-radius: var(--radius-lg);
  box-shadow: var(--shadow-2);
  padding: 5px;
  animation: view-in 0.15s ease both;
}
.qp-pop .qp-item {
  display: block; width: 100%; text-align: left;
  font-family: var(--font-mono); font-size: var(--text-xs);
  color: var(--text-dim); background: transparent; border: none;
  border-radius: var(--radius); padding: 7px 10px; cursor: pointer;
  white-space: nowrap; overflow: hidden; text-overflow: ellipsis;
  transition: background 0.12s, color 0.12s;
}
.qp-pop .qp-item:hover { background: var(--surface-2); color: var(--text); }
.qp-pop .qp-edit {
  display: block; width: 100%; text-align: left;
  font-family: var(--font-mono); font-size: var(--text-2xs);
  color: var(--muted); background: transparent; border: none;
  border-top: 1px dashed var(--border);
  border-radius: 0 0 var(--radius) var(--radius);
  padding: 7px 10px; cursor: pointer; margin-top: 2px;
}
.qp-pop .qp-edit:hover { color: var(--text); background: var(--surface-2); }

/* Teleported arrow pad — global */
.arrow-pop {
  position: fixed;
  z-index: 9999;
  animation: view-in 0.16s ease both;
}
</style>
