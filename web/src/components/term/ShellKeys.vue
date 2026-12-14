<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { useCmdHistoryStore } from '../../stores/cmdHistory'
import { useConnectionStore } from '../../stores/connection'
import { useHaptic } from '../../composables/useHaptic'
import { useHistorySuggest } from '../../composables/useHistorySuggest'
import { useKeyRepeat } from '../../composables/useKeyRepeat'
import { useQuickPopover } from '../../composables/useQuickPopover'
import { caretOnEdgeLine, useWrappingInput } from '../../composables/useWrappingInput'
import { createTuiTerminalTransport } from '../../composables/tuiTerminalTransport'
import { insertSnippet, prependSnippet } from '../../utils/inputFill'
import { isSecretPrompt, lastNonEmptyLine } from '../../utils/secret'
import { autoFocus } from '../../utils/softKeyboard'
import { safeStorage } from '../../utils/storage'
import type { Pane } from '../../api/types'
import type {
  TerminalApprovalOption,
  TerminalSendOutcome,
  TerminalSendResult,
  TerminalSessionTransport,
} from '../../types/terminalTransport'
import { useKeyRowConfig } from '../../composables/useKeyRowConfig'
import ArrowPad from './ArrowPad.vue'
import HistorySuggest from './HistorySuggest.vue'
import KeyRowConfigModal from './KeyRowConfigModal.vue'

const props = defineProps<{
  pane?: Pane | null
  transport?: TerminalSessionTransport | null
  modelValue?: string
  secret?: boolean
  busy?: boolean
}>()
const emit = defineEmits<{
  'update:modelValue': [value: string]
  fill: [text: string]
  edit: []
  history: []
  submit: []
  cancel: []
  // The optional input box reports key/focus events so TermView can drive
  // command suggestions for it exactly as for the inline prompt.
  inputKeydown: [e: KeyboardEvent]
  inputFocus: [focused: boolean]
}>()

const fallbackTransport = createTuiTerminalTransport(() => props.pane ?? null)
const activeTransport = computed<TerminalSessionTransport>(() => props.transport ?? fallbackTransport)
const meta = computed(() => activeTransport.value.meta.value)
const caps = computed(() => activeTransport.value.capabilities.value)

// Self-managed mode: backend owns the shell input directly without a parent
// inline <pre> prompt sharing a v-model (e.g. Core & future VT backends).
const selfManaged = computed(() => Boolean(props.transport) && props.modelValue === undefined)

const conn = useConnectionStore()
const history = useCmdHistoryStore()
const { haptic } = useHaptic()
const { start, stop } = useKeyRepeat()

const showArrows = ref(false)
const arrowBtnEl = ref<HTMLElement | null>(null)
const rootEl = ref<HTMLElement | null>(null)
const arrowPos = ref({ left: -1, right: -1, bottom: 0 })
const isDesktop = ref(typeof window !== 'undefined' && window.matchMedia('(hover: hover) and (pointer: fine)').matches)
const agentName = computed(() => meta.value.agentName)
const isReadonly = computed(() => meta.value.readonly)

function isPromise<T>(value: T | Promise<T>): value is Promise<T> {
  return typeof value === 'object' && value !== null && 'then' in value && typeof (value as Promise<T>).then === 'function'
}

// --- quick popover (shell cmds only in shell mode) ---
const qp = useQuickPopover(() => agentName.value, 'shell')
const qpBtnCmdsEl = ref<HTMLElement | null>(null)
function openCmds() {
  qp.btnEl.value = qpBtnCmdsEl.value
  qp.toggle('shellCmds')
}
function hoverCmds() {
  qp.btnEl.value = qpBtnCmdsEl.value
  qp.hoverOpen('shellCmds')
}
function qpFill(snippet: string) {
  haptic()
  if (selfManaged.value) {
    if (!effectiveSecret.value && !isReadonly.value) {
      if (!showInput.value) showInput.value = true
      insertIntoBox(snippet, 'prepend')
    }
  } else {
    emit('fill', snippet)
  }
  qp.close()
}
function qpEdit() {
  emit('edit')
  qp.close()
}
function toggleArrows() {
  if (isReadonly.value) return
  showArrows.value = !showArrows.value
  if (showArrows.value && arrowBtnEl.value) {
    const r = arrowBtnEl.value.getBoundingClientRect()
    // Anchor above the whole key bar. On shell panes the inline input line
    // sits at the bottom of the scroll area just above this bar — ~two line
    // heights of gap keeps the pad from covering the line being typed.
    const top = rootEl.value?.getBoundingClientRect().top ?? r.top
    const bottom = window.innerHeight - top + (caps.value.inlineShellInput ? 44 : 12)
    if (isDesktop.value) {
      arrowPos.value = { left: r.left, right: -1, bottom }
    } else {
      arrowPos.value = { left: -1, right: 12, bottom }
    }
  }
}

// --- Ctrl modifier ---
const ctrlActive = ref(false)
let ctrlTimer: ReturnType<typeof setTimeout> | null = null
const CTRL_SKIP = new Set(['Enter', 'Tab', 'Escape', 'Backspace', 'Up', 'Down', 'Left', 'Right'])

function toggleCtrl() {
  if (isReadonly.value) return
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

// --- approval options provided by the active transport ---
const approvalState = computed(() => activeTransport.value.approval.value)
const showApprovalBar = computed(() => Boolean(approvalState.value && approvalState.value.options.length > 0))

function approve(opt: TerminalApprovalOption) {
  if (isReadonly.value || approvalState.value?.busy) return
  haptic(18)
  void activeTransport.value.approve(opt)
}

// --- optional input box ---
// On backends with an inline prompt inside the output (TUI), the box is
// optional and persisted per device; on non-inline backends (Core / VT streams),
// the box defaults open so shell commands can be entered immediately.
const SHOW_INPUT_KEY = 'herdrem_shell_input'
const showInput = ref(
  !caps.value.inlineShellInput ? true : safeStorage.getItem(SHOW_INPUT_KEY) === 'true',
)
watch(showInput, (v) => {
  if (caps.value.inlineShellInput) {
    safeStorage.setItem(SHOW_INPUT_KEY, String(v))
  }
})

// --- self-managed draft, secret mode, send ack & history (non-inline backends) ---
const localText = ref('')
const phase = ref<'idle' | 'sending'>('idle')
const sendNote = ref('')
const capturedTail = ref('')
const boxFocused = ref(false)
let alive = true
let sendGen = 0

const ownSecretLine = computed(() => {
  if (!selfManaged.value || !caps.value.secretInput) return ''
  const line = lastNonEmptyLine(meta.value.screenText)
  return isSecretPrompt(line) ? line : ''
})
const effectiveSecret = computed(() => (selfManaged.value ? ownSecretLine.value !== '' : Boolean(props.secret)))
const effectiveBusy = computed(() =>
  selfManaged.value
    ? (phase.value === 'sending' || Boolean(activeTransport.value.busy?.value))
    : Boolean(props.busy),
)
const effectiveNote = computed(() =>
  selfManaged.value ? (activeTransport.value.statusNote?.value || sendNote.value) : '',
)

watch(
  () => meta.value.id,
  (id) => {
    if (!selfManaged.value) return
    capturedTail.value = ''
    sendNote.value = ''
    phase.value = 'idle'
    sendGen++
    if (!id) {
      localText.value = ''
      return
    }
    localText.value = effectiveSecret.value ? '' : activeTransport.value.getDraft()
    if (effectiveSecret.value) capturedTail.value = ownSecretLine.value
  },
  { immediate: true },
)

watch(localText, (t) => {
  if (!selfManaged.value || effectiveSecret.value) return
  if (meta.value.id) activeTransport.value.setDraft(t)
})

watch(
  () => activeTransport.value.getDraft(),
  (stored) => {
    if (!selfManaged.value || effectiveSecret.value) return
    if (stored !== localText.value) localText.value = stored
  },
)

watch(ownSecretLine, (line, prev) => {
  if (!selfManaged.value || line === prev) return
  if (prev) localText.value = ''
  capturedTail.value = line
}, { immediate: true })

watch(effectiveSecret, (on, was) => {
  if (!selfManaged.value) return
  if (on) {
    localText.value = ''
    showInput.value = true
    return
  }
  if (was && meta.value.id) localText.value = activeTransport.value.getDraft()
})

function blankSecret() {
  if (selfManaged.value && effectiveSecret.value) localText.value = ''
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

// Shared command buffer — either v-model bound to TermView's shellText or
// self-managed against activeTransport's per-session draft.
const text = computed({
  get: () => (selfManaged.value ? localText.value : (props.modelValue ?? '')),
  set: (v) => {
    if (selfManaged.value) localText.value = v
    else emit('update:modelValue', v)
  },
})

const boxInputEl = ref<HTMLTextAreaElement | null>(null)
const secretBoxEl = ref<HTMLInputElement | null>(null)

function insertIntoBox(snippet: string, kind: 'append' | 'prepend' | 'replace') {
  const el = boxInputEl.value
  const r =
    kind === 'replace'
      ? { text: snippet, cursor: snippet.length }
      : kind === 'prepend'
        ? prependSnippet(localText.value, snippet)
        : insertSnippet(localText.value, el ? el.selectionStart : null, snippet)
  localText.value = r.text
  nextTick(() => {
    if (!el) return
    if (kind === 'replace') el.focus()
    else if (!autoFocus(el)) return
    el.setSelectionRange(r.cursor, r.cursor)
  })
}

watch(
  () => activeTransport.value.fillSignal.value,
  (sig) => {
    if (!selfManaged.value || effectiveSecret.value || isReadonly.value || !sig) return
    if (!showInput.value) showInput.value = true
    insertIntoBox(sig.text, sig.kind)
  },
)

// Shell prompt suggestions & ArrowUp/Down history recall (self-managed mode)
const shellSuggest = useHistorySuggest({
  text: localText,
  kind: 'sh',
  where: () => meta.value.where,
  enabled: () => selfManaged.value && boxFocused.value && !effectiveSecret.value && !isReadonly.value,
  accept: (cmd) => insertIntoBox(cmd, 'replace'),
  openHistory: () => emit('history'),
})

let recalling = false
let histCursor = -1
let histDraft = ''
watch(localText, () => {
  if (!recalling) histCursor = -1
}, { flush: 'sync' })

function recallShellHistory(dir: 1 | -1): boolean {
  const list = history.entries.filter((e) => (e.k ?? 'sh') === 'sh').map((e) => e.c)
  if (!list.length) return false
  if (histCursor < 0) histDraft = localText.value
  const next = histCursor + dir
  if (next < -1 || next >= list.length) return false
  histCursor = next
  recalling = true
  localText.value = next < 0 ? histDraft : list[next]
  recalling = false
  nextTick(() => {
    const el = boxInputEl.value
    const at = localText.value.length
    el?.setSelectionRange(at, at)
  })
  return true
}

function toggleInput() {
  haptic(8)
  showInput.value = !showInput.value
  if (showInput.value) {
    nextTick(() => {
      if (effectiveSecret.value) {
        secretBoxEl.value?.focus()
        return
      }
      wrap.fit() // text kept from last time may need more than one line
      boxInputEl.value?.focus()
    })
  }
}

function runSend(outcome: TerminalSendOutcome, onDone: (result: TerminalSendResult) => void) {
  if (!isPromise(outcome)) {
    onDone(outcome)
    return
  }
  const targetId = meta.value.id
  const gen = ++sendGen
  phase.value = 'sending'
  sendNote.value = 'Sending'
  void outcome.then((result) => {
    if (!alive || gen !== sendGen || meta.value.id !== targetId) return
    phase.value = 'idle'
    if (document.activeElement === document.body) {
      if (effectiveSecret.value) secretBoxEl.value?.focus()
      else boxInputEl.value?.focus()
    }
    onDone(result)
  })
}

function submitSelfManaged(force = false): boolean {
  if (isReadonly.value || effectiveBusy.value) return false
  const t = localText.value
  if (!t) return false
  haptic()
  if (effectiveSecret.value) {
    const tail = capturedTail.value || ownSecretLine.value
    const outcome = activeTransport.value.sendSecret(t, tail)
    localText.value = ''
    runSend(outcome, (result) => {
      sendNote.value = result.ok ? '' : (result.message || 'Send failed')
    })
    return true
  }
  const where = meta.value.where
  const outcome = activeTransport.value.sendText(t, { submit: true, force })
  runSend(outcome, (result) => {
    if (!result.ok) {
      sendNote.value = result.message || (result.reason === 'unconfirmed' ? 'Unconfirmed' : 'Send failed')
      return
    }
    sendNote.value = ''
    history.record(t, { kind: 'sh', ...where })
    if (localText.value === t) localText.value = ''
  })
  return true
}

function submitInput(): boolean {
  if (isReadonly.value || effectiveBusy.value) return false
  if (selfManaged.value) return submitSelfManaged(false)
  const t = text.value
  if (!t) return false
  haptic()
  // The parent owns both paths: expect_tail for a secret, and send-ack plus
  // history for an ordinary command. Clearing the draft waits on that result.
  emit('submit')
  return true
}

function cancelSecretAction() {
  if (!selfManaged.value) {
    emit('cancel')
    return
  }
  sendGen++
  phase.value = 'idle'
  sendNote.value = ''
  activeTransport.value.clearStatusNote?.()
  localText.value = ''
  void activeTransport.value.sendKey('Ctrl+c')
}

function onOptionalPrefill() {
  if (!selfManaged.value || isReadonly.value || effectiveBusy.value || effectiveSecret.value || !localText.value) return
  haptic()
  activeTransport.value.prefillText?.(localText.value)
}

function submitOrEnter() {
  if (isReadonly.value || effectiveBusy.value) return
  if (submitInput()) return
  sendKey('Enter')
}

function onSecretEnter(e: KeyboardEvent) {
  if (e.isComposing || e.ctrlKey || e.metaKey || e.altKey) return
  e.preventDefault()
  if (e.repeat) return
  submitOrEnter()
}

function focusInput() {
  if (!showInput.value) showInput.value = true
  nextTick(() => {
    const el = effectiveSecret.value ? secretBoxEl.value : boxInputEl.value
    el?.focus()
  })
}

function insertText(snippet: string) {
  if (!snippet || effectiveSecret.value || isReadonly.value) return
  if (!showInput.value) showInput.value = true
  if (selfManaged.value) {
    nextTick(() => {
      const el = boxInputEl.value
      const value = localText.value
      const start = el && document.activeElement === el ? (el.selectionStart ?? value.length) : value.length
      const end = el && document.activeElement === el ? (el.selectionEnd ?? start) : start
      localText.value = value.slice(0, start) + snippet + value.slice(end)
      nextTick(() => {
        const target = boxInputEl.value
        if (!target) return
        target.focus()
        const at = start + snippet.length
        target.setSelectionRange(at, at)
      })
    })
  }
}

function clearInput() {
  if (selfManaged.value) localText.value = ''
}

// The element the parent should treat as the shell's active text input:
// the box when shown, otherwise null (TermView falls back to the inline one).
defineExpose({
  inputEl: () => {
    if (!showInput.value) return null
    return effectiveSecret.value ? secretBoxEl.value : boxInputEl.value
  },
  isFocused: () => boxFocused.value,
  focusInput,
  insertText,
  clearInput,
  sendKey,
})

// Enter submits (or sends Enter when empty); long text wraps; Shift+Enter
// adds a line where the backend supports multi-line text.
const wrap = useWrappingInput(boxInputEl, text, submitOrEnter, () => caps.value.multilineSubmit)

function onBoxInput() {
  wrap.onInput()
  if (selfManaged.value && !effectiveBusy.value) {
    sendNote.value = ''
    activeTransport.value.clearStatusNote?.()
  }
}

function onBoxKeydown(e: KeyboardEvent) {
  wrap.onKeydown(e)
  if (selfManaged.value && !e.isComposing && !effectiveSecret.value) {
    if (!shellSuggest.suggestions.value.length && (e.key === 'ArrowUp' || e.key === 'ArrowDown') && !e.altKey && !e.ctrlKey && !e.metaKey) {
      const up = e.key === 'ArrowUp'
      if (caretOnEdgeLine(e.target, up ? 'up' : 'down') && recallShellHistory(up ? 1 : -1)) {
        e.preventDefault()
        return
      }
    }
    shellSuggest.onKeydown(e)
  }
  emit('inputKeydown', e)
}

function onBoxFocus(focused: boolean) {
  boxFocused.value = focused
  emit('inputFocus', focused)
}

// --- special keys ---
const { visibleItems: keyRowItems } = useKeyRowConfig('shell')
const showConfig = ref(false)

function openConfig() {
  qp.close()
  showArrows.value = false
  showConfig.value = true
}

function sendKey(key: string) {
  if (isReadonly.value) return
  haptic(8)
  void activeTransport.value.sendKey(consumeCtrl(key))
}

function pressSpecial(k: { key: string; repeat?: boolean }) {
  if (isReadonly.value) return
  if (k.repeat) start(() => sendKey(k.key))
  else sendKey(k.key)
}

function onArrowKey(key: string) {
  if (isReadonly.value) return
  void activeTransport.value.sendKey(consumeCtrl(key))
}

const showOptionalPrefill = computed(() =>
  Boolean(selfManaged.value && caps.value.optionalPrefill && activeTransport.value.prefillText && !effectiveSecret.value && !isReadonly.value && localText.value.length > 0),
)
const showForceSend = computed(() =>
  Boolean(selfManaged.value && caps.value.forceSend && meta.value.blocked && !effectiveSecret.value && !isReadonly.value && localText.value.length > 0),
)
</script>

<template>
  <div ref="rootEl" class="term-input">
    <div v-if="showApprovalBar && approvalState" class="approve-bar" role="group" aria-label="Approve">
      <span class="approve-label">waiting</span>
      <span v-if="approvalState.verified" class="qa-checked">Verified</span>
      <p v-if="approvalState.note" class="qa-note" role="status">{{ approvalState.note }}</p>
      <button
        v-for="opt in approvalState.options"
        :key="opt.key"
        type="button"
        class="appr-btn"
        :class="[opt.tone, { sticky: opt.sticky }]"
        :title="opt.full"
        :disabled="approvalState.busy || isReadonly"
        @click="approve(opt)"
      >{{ opt.label }}</button>
    </div>

    <div class="key-row">
      <template v-for="item in keyRowItems" :key="item.id">
        <button
          v-if="item.id === 'input'"
          type="button"
          class="key input-toggle"
          :class="{ active: showInput }"
          aria-label="Toggle input box"
          :aria-pressed="showInput"
          title="Input box"
          @click="toggleInput"
          @pointerdown.prevent
        >❯</button>
        <div v-else-if="item.id === 'shellCmds'" class="qp-wrap" @mouseleave="qp.hoverClose()">
          <button
            :ref="(el) => { if (el) qpBtnCmdsEl = el as HTMLElement }"
            type="button"
            class="key qp-btn cmds"
            :class="{ on: qp.open.value === 'shellCmds' }"
            :disabled="isReadonly || !qp.shellCmdItems.value.length"
            aria-label="Shell commands"
            title="Shell commands"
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
          :disabled="isReadonly"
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
          :disabled="isReadonly"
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
          :disabled="isReadonly"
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
        type="shell"
        @close="showConfig = false"
      />
    </Teleport>

    <HistorySuggest
      v-if="selfManaged && !effectiveSecret && !isReadonly"
      class="suggest-float"
      :items="shellSuggest.suggestions.value"
      :typed="localText"
      :active="shellSuggest.active.value"
      @pick="(cmd) => insertIntoBox(cmd, 'replace')"
    />

    <p v-if="effectiveNote" class="send-note" role="status" :title="effectiveNote">{{ effectiveNote }}</p>

    <form v-if="showInput" class="input-row" @submit.prevent="submitInput">
      <span class="prompt" aria-hidden="true">❯</span>
      <input
        v-if="effectiveSecret"
        ref="secretBoxEl"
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
        :disabled="isReadonly"
        :readonly="effectiveBusy"
        @keydown.enter="onSecretEnter"
        @focus="onBoxFocus(true)"
        @blur="onBoxFocus(false)"
      />
      <textarea
        v-else
        ref="boxInputEl"
        v-model="text"
        class="cmd"
        rows="1"
        :placeholder="isReadonly ? 'session finished' : 'send to shell…'"
        autocomplete="off"
        autocapitalize="off"
        autocorrect="off"
        spellcheck="false"
        :enterkeyhint="wrap.enterKeyHint.value"
        aria-label="Command to send to shell"
        :disabled="isReadonly"
        :readonly="effectiveBusy"
        @beforeinput="wrap.onBeforeInput"
        @input="onBoxInput"
        @keydown.ctrl.enter.prevent="submitOrEnter"
        @keydown.meta.enter.prevent="submitOrEnter"
        @keydown="onBoxKeydown"
        @focus="onBoxFocus(true)"
        @blur="onBoxFocus(false)"
      ></textarea>
      <button v-if="effectiveSecret" type="button" class="send-btn" aria-label="Cancel" @click="cancelSecretAction">Cancel</button>
      <button
        v-if="showOptionalPrefill"
        type="button"
        class="aux-btn prefill-btn"
        :disabled="effectiveBusy"
        :title="activeTransport.prefillHint?.(localText)"
        @click="onOptionalPrefill"
      >pre-fill</button>
      <button
        v-if="showForceSend"
        type="button"
        class="aux-btn force-btn"
        :disabled="effectiveBusy"
        title="Force send to the blocked terminal"
        @click="submitSelfManaged(true)"
      >force</button>
      <button
        type="submit"
        class="send-btn"
        :disabled="isReadonly || effectiveBusy || !text.length"
        :aria-label="effectiveSecret ? 'Send password' : 'Send command to shell'"
      >send</button>
    </form>
    <button v-else-if="effectiveSecret" type="button" class="send-btn secret-cancel" aria-label="Cancel" @click="cancelSecretAction">Cancel</button>

    <Teleport to="body">
      <div v-if="qp.open.value === 'shellCmds'" class="qp-pop" :style="{ left: qp.pos.value.left + 'px', bottom: qp.pos.value.bottom + 'px' }" @click.stop @mouseenter="qp.cancelClose()" @mouseleave="qp.hoverClose()">
        <button
          v-for="(c, i) in qp.shellCmdItems.value"
          :key="'sc' + i"
          type="button"
          class="qp-item"
          :title="c"
          @click="qpFill(c)"
        >{{ c.length > 30 ? c.slice(0, 30) + '…' : c }}</button>
        <button type="button" class="qp-edit" @click="qpEdit">✎ edit commands</button>
      </div>
    </Teleport>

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
  background: var(--surface);
  padding: 8px 12px calc(10px + env(safe-area-inset-bottom, 0px));
}
:global(html.vv-active) .term-input {
  padding-bottom: 8px;
}

.suggest-float {
  position: absolute;
  left: 8px;
  right: 8px;
  bottom: calc(100% + 6px);
  z-index: 15;
}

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
.appr-btn:disabled { opacity: 0.5; cursor: not-allowed; }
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
.key:hover:not(:disabled) { background: var(--surface-3); color: var(--text); }
.key:active:not(:disabled) { transform: translateY(1px); border-bottom-width: var(--ui-bw, 1px); }
.key:disabled { opacity: 0.45; cursor: not-allowed; }
.key.danger { color: var(--red); }
.key.danger:hover:not(:disabled) { background: var(--red-soft); }
.key.ctrl.active, .key.arrows.active, .key.input-toggle.active {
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
@media (pointer: coarse) {
  .cmd { font-size: 16px; }
}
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

.aux-btn {
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  font-weight: 600;
  text-transform: uppercase;
  letter-spacing: 0.06em;
  background: transparent;
  border-radius: var(--radius);
  padding: 6px 9px;
  white-space: nowrap;
  cursor: pointer;
}
.aux-btn.prefill-btn {
  color: var(--blue);
  border: var(--ui-bw, 1px) solid var(--blue-border, rgba(96, 165, 250, 0.4));
}
.aux-btn.force-btn {
  color: var(--orange);
  border: var(--ui-bw, 1px) solid var(--orange);
}
.aux-btn:disabled { opacity: 0.45; cursor: not-allowed; }

/* Quick popover buttons inline in key-row */
.qp-wrap { position: relative; flex-shrink: 0; }
.qp-btn { height: 28px; display: inline-grid; place-items: center; line-height: 1; }
.qp-btn:active { transform: none; border-bottom-width: 2px; }
.qp-btn.cmds.on { color: var(--blue); border-color: var(--blue-border, rgba(96,165,250,.5)); background: var(--blue-soft); }
</style>

<style>
/* Teleported popover — global, position: fixed to escape overflow
   (shared with TermInput.vue, defined once here for shell mode) */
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
