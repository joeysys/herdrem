<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import {
  coreAgentStateMeta,
  coreCwdBase,
  coreSessionTitle,
  formatCorePlainText,
  useCoreSessionsStore,
} from '../../stores/coreSessions'
import { useConnectionStore } from '../../stores/connection'
import { isSecretPrompt, lastNonEmptyLine } from '../../utils/secret'
import CoreLiveTerminal from '../term/CoreLiveTerminal.vue'
import type { CoreApprovalOption, CoreSession } from '../../api/types'

type CoreViewMode = 'text' | 'observe' | 'interactive'

const props = defineProps<{
  sessionId: string
}>()

const emit = defineEmits<{
  back: []
  openFiles: [session: CoreSession]
  openGit: [session: CoreSession]
}>()

const coreStore = useCoreSessionsStore()
const conn = useConnectionStore()

const scrollEl = ref<HTMLElement | null>(null)
const liveTermRef = ref<InstanceType<typeof CoreLiveTerminal> | null>(null)
const draft = ref('')
const secretValue = ref('')
const capturedSecretTail = ref('')
const viewMode = ref<CoreViewMode>('text')
const liveScreenText = ref('')
const liveBracketedPaste = ref(false)
let pollTimer: ReturnType<typeof setInterval> | null = null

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
const inputUnavailable = computed(() => !session.value || isFinished.value)
const isBlocked = computed(() => !isFinished.value && session.value?.agent_state === 'blocked')
const sending = computed(() => coreStore.isSending(props.sessionId))
const note = computed(() => coreStore.sendNote(props.sessionId))
const verifiedApproval = computed(() =>
  conn.hasFeature('core-approval') && isBlocked.value ? coreStore.getApproval(props.sessionId) : null,
)
const approving = computed(() => coreStore.isApproving(props.sessionId))
const approvalNote = computed(() => coreStore.approvalNote(props.sessionId))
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
const canSendSecretInline = computed(() => isLiveInteractiveOpen.value && passwordPromptDetected.value)

const readModeLabel = computed(() => {
  if (!contentEntry.value) return ''
  const how = contentEntry.value.how || 'history'
  const comp = contentEntry.value.complete ? 'Complete' : 'Partial output'
  return `${how} · ${comp}`
})

const QUICK_KEYS = [
  { label: 'Enter', key: 'enter' },
  { label: 'Esc', key: 'esc' },
  { label: 'Tab', key: 'tab' },
  { label: '↑', key: 'up' },
  { label: '↓', key: 'down' },
  { label: '←', key: 'left' },
  { label: '→', key: 'right' },
  { label: 'Ctrl+C', key: 'ctrl+c', danger: true },
] as const

watch(
  () => props.sessionId,
  (id) => {
    draft.value = coreStore.getDraft(id)
    secretValue.value = ''
    capturedSecretTail.value = ''
    liveScreenText.value = ''
    liveBracketedPaste.value = false
    viewMode.value = 'text'
    coreStore.openSession(id)
  },
  { immediate: true },
)

watch(secretPromptLine, (line, prev) => {
  if (line === prev) return
  if (prev) secretValue.value = ''
  capturedSecretTail.value = line
}, { immediate: true })

watch(viewMode, (mode) => {
  if (mode !== 'interactive') {
    secretValue.value = ''
    liveBracketedPaste.value = false
  }
})

watch(() => conn.status, (s) => {
  if (s === 'disconnected') secretValue.value = ''
})

watch(isLiveInteractiveOpen, (open) => {
  if (!open) secretValue.value = ''
})

function onVisibilityChange() {
  if (typeof document !== 'undefined' && document.visibilityState === 'hidden') {
    secretValue.value = ''
  }
}

// Keep draft purely local in the store (never sent remotely while editing).
watch(draft, (val) => {
  if (props.sessionId) coreStore.setDraft(props.sessionId, val)
})

// Keep local draft synced if cleared after ack or relay switch.
watch(
  () => coreStore.getDraft(props.sessionId),
  (stored) => {
    if (stored !== draft.value) draft.value = stored
  },
)

// Auto-refresh screen when turn or status changes.
watch(
  () => [session.value?.turn, session.value?.agent_state, session.value?.terminal_state, canAttach.value],
  () => {
    if (!canAttach.value && viewMode.value !== 'text') viewMode.value = 'text'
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
  if (typeof document !== 'undefined') {
    document.addEventListener('visibilitychange', onVisibilityChange)
  }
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
  if (typeof document !== 'undefined') {
    document.removeEventListener('visibilitychange', onVisibilityChange)
  }
  secretValue.value = ''
  if (pollTimer) {
    clearInterval(pollTimer)
    pollTimer = null
  }
})

function setViewMode(mode: CoreViewMode) {
  if (mode !== 'text' && !canAttach.value) return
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

function approveOption(opt: CoreApprovalOption) {
  if (!verifiedApproval.value || approving.value) return
  coreStore.approveSession(props.sessionId, verifiedApproval.value.prompt_id, opt.index)
}

function prefillDraft() {
  if (!isLiveInteractiveOpen.value || !draft.value) return
  coreStore.sendAttachPrefill(props.sessionId, draft.value, { paste: liveBracketedPaste.value, submit: false })
}

function submitSecret() {
  if (!canSendSecretInline.value || !secretValue.value) return
  const tail = capturedSecretTail.value || secretPromptLine.value
  if (!tail) return
  const pw = secretValue.value
  secretValue.value = ''
  coreStore.sendAttachSecret(props.sessionId, pw, tail)
}

function cancelSecret() {
  secretValue.value = ''
  pressKey('ctrl+c')
}

function refresh() {
  if (!session.value) return
  coreStore.requestRead(props.sessionId, 500)
}

function submitDraft(force = false) {
  if (inputUnavailable.value || sending.value) return
  if (!draft.value) {
    // Empty input + Enter sends bare Enter key via terminal.keys (or live attach).
    pressKey('enter')
    return
  }
  coreStore.sendDraft(props.sessionId, draft.value, force)
}

function onTextareaKeydown(e: KeyboardEvent) {
  if (e.isComposing || e.shiftKey || e.altKey || e.ctrlKey || e.metaKey) return
  if (e.key === 'Enter') {
    e.preventDefault()
    if (e.repeat) return
    submitDraft(false)
  }
}

function pressKey(key: string) {
  if (inputUnavailable.value) return
  if (isLiveInteractiveOpen.value && liveTermRef.value?.sendKeyName(key)) {
    return
  }
  coreStore.sendKeys(props.sessionId, [key])
}
</script>

<template>
  <section class="core-view" aria-label="Core session">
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
          <span v-if="readModeLabel" class="read-mode-tag">{{ readModeLabel }}</span>
        </div>
      </div>
      <div class="core-head-actions">
        <div
          v-if="canAttach"
          class="core-mode-switch"
          role="group"
          aria-label="Core terminal view mode"
        >
          <button
            type="button"
            class="mode-btn"
            :class="{ active: viewMode === 'text' }"
            :aria-pressed="viewMode === 'text'"
            @click="setViewMode('text')"
          >
            Text
          </button>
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
        </div>
        <button
          v-if="canOpenFiles && session"
          type="button"
          class="icon-btn"
          aria-label="Browse files"
          title="Files"
          @click="emit('openFiles', session)"
        >
          📁
        </button>
        <button
          v-if="canOpenGit && session"
          type="button"
          class="icon-btn"
          aria-label="Git diff"
          title="Git"
          @click="emit('openGit', session)"
        >
          ⎇
        </button>
        <button type="button" class="icon-btn" aria-label="Refresh output" title="Refresh" :disabled="!session" @click="refresh">↻</button>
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
      <div v-if="verifiedApproval" class="core-approve-bar" role="group" aria-label="Verified Core quick approval">
        <span class="qa-verified-badge" title="Server re-verifies visible screen fingerprint before sending">Verified</span>
        <button
          v-for="opt in verifiedApproval.options"
          :key="`${verifiedApproval.prompt_id}:${opt.index}`"
          type="button"
          class="core-appr-btn"
          :class="[opt.tone, { sticky: opt.sticky }]"
          :title="opt.full"
          :disabled="approving"
          @click="approveOption(opt)"
        >
          {{ opt.label }}
        </button>
      </div>
      <p v-if="approvalNote" class="core-approve-note" role="status">{{ approvalNote }}</p>
    </div>

    <div v-if="isFinished" class="core-banner info" role="status">
      Terminal process exited
      <span v-if="session?.exit_code !== undefined && session?.exit_code !== null">(exit code {{ session.exit_code }})</span>
      <span v-else-if="session?.reason">({{ session.reason }})</span>
      — You can still read previous output.
    </div>

    <div v-else-if="isRemoved" class="core-banner info" role="status">This Core session was removed. Cached output is still available.</div>

    <div v-else-if="session?.agent_state === 'recovered_shell'" class="core-banner info" role="status">
      The original program exited. Core restored the terminal to a shell you can keep using.
    </div>

    <div v-if="viewMode === 'text' && contentEntry && (!contentEntry.complete || contentEntry.how === 'stitched')" class="core-banner warn" role="status">
      Showing partial or stitched output (mode: {{ contentEntry.how }}<template v-if="contentEntry.why">, reason: {{ contentEntry.why }}</template>).
    </div>

    <div v-if="passwordPromptDetected && !canSendSecretInline && !isRemoved" class="core-banner secret" role="alert">
      <template v-if="viewMode === 'interactive'">
        <strong>Live Attach is not connected.</strong> Reconnect to continue securely.
      </template>
      <template v-else>
        <strong>Password or sensitive input prompt detected:</strong>
        Remote password entry is not supported for Core sessions in plain-text mode. In a terminal, run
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

    <CoreLiveTerminal
      v-if="viewMode !== 'text'"
      ref="liveTermRef"
      :session-id="sessionId"
      :mode="viewMode"
      :initial-cols="session?.cols || 80"
      :initial-rows="session?.rows || 24"
      @screen-change="onLiveScreenChange"
    />

    <div v-else ref="scrollEl" class="core-reader-wrap">
      <div v-if="coreStore.loading && !formattedText && !isRemoved" class="core-empty">Reading Core terminal output...</div>
      <pre v-else class="core-reader">{{ formattedText || '(No output yet)' }}</pre>
    </div>

    <div class="core-input-area">
      <div class="core-key-row" role="group" aria-label="Core terminal keys">
        <button
          v-for="k in QUICK_KEYS"
          :key="k.key"
          type="button"
          class="core-key-btn"
          :class="{ danger: 'danger' in k && k.danger }"
          :disabled="inputUnavailable"
          @click="pressKey(k.key)"
        >
          {{ k.label }}
        </button>
      </div>

      <p v-if="note" class="core-send-note" role="status">{{ note }}</p>

      <form v-if="canSendSecretInline" class="core-secret-form" @submit.prevent="submitSecret">
        <span class="secret-prompt-pill" :title="capturedSecretTail">Password (verified prompt)</span>
        <input
          v-model="secretValue"
          type="password"
          class="core-secret-input"
          autocomplete="off"
          autocapitalize="off"
          autocorrect="off"
          spellcheck="false"
          aria-label="Core secret password input"
          placeholder="Enter password (never stored)"
        />
        <button type="submit" class="core-send-btn" :disabled="!secretValue">Send</button>
        <button type="button" class="core-force-btn" @click="cancelSecret">Cancel</button>
      </form>

      <form v-else class="core-draft-form" @submit.prevent="submitDraft(false)">
        <textarea
          v-model="draft"
          class="core-draft-input"
          rows="2"
          :disabled="inputUnavailable || sending"
          placeholder="Draft stays local until you press Enter or click Send. Press Enter on an empty draft to send the Enter key."
          aria-label="Core session draft input"
          @keydown="onTextareaKeydown"
        />
        <div class="core-submit-col">
          <button
            type="submit"
            class="core-send-btn"
            :disabled="inputUnavailable || sending || !draft"
          >
            {{ sending ? 'Sending...' : 'Send' }}
          </button>
          <button
            v-if="isLiveInteractiveOpen && draft"
            type="button"
            class="core-prefill-btn"
            :disabled="inputUnavailable || sending"
            :title="/[\r\n]/.test(draft)
              ? 'Multi-line pre-fill is not supported; keep editing in the local draft and use Send to submit it'
              : 'Pre-fill single-line draft into the live terminal without submitting Enter'"
            @click="prefillDraft"
          >
            Pre-fill
          </button>
          <button
            v-if="isBlocked && draft"
            type="button"
            class="core-force-btn"
            :disabled="inputUnavailable || sending"
            title="Force send to the blocked terminal"
            @click="submitDraft(true)"
          >
            Force send
          </button>
        </div>
      </form>
    </div>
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
.core-head {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 10px 14px;
  border-bottom: 1px solid var(--border);
  background: var(--surface);
  flex-shrink: 0;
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
.core-head-actions {
  display: flex;
  align-items: center;
  gap: 6px;
}
.icon-btn {
  width: 32px;
  height: 32px;
  border-radius: var(--radius);
  border: 1px solid var(--border);
  background: var(--surface-2);
  color: var(--text);
  font-size: 15px;
  display: inline-grid;
  place-items: center;
  cursor: pointer;
}
.icon-btn:hover { border-color: var(--border-strong); }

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

.core-reader-wrap {
  flex: 1;
  min-height: 0;
  overflow: auto;
  padding: 14px 16px;
}
.core-reader {
  margin: 0;
  font-family: var(--font-mono);
  font-size: var(--text-sm);
  line-height: 1.55;
  white-space: pre-wrap;
  overflow-wrap: anywhere;
  word-break: break-word;
  color: var(--text);
}
.core-empty {
  color: var(--muted);
  font-size: var(--text-sm);
  padding: 20px 0;
}

.core-input-area {
  border-top: 1px solid var(--border);
  background: var(--surface);
  padding: 10px 12px;
  flex-shrink: 0;
}
.core-key-row {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-bottom: 8px;
}
.core-key-btn {
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  padding: 4px 9px;
  border-radius: var(--radius);
  border: 1px solid var(--border);
  background: var(--surface-2);
  color: var(--text-dim);
  cursor: pointer;
}
.core-key-btn:hover:not(:disabled) { color: var(--text); border-color: var(--border-strong); }
.core-key-btn.danger { color: var(--red); }
.core-key-btn:disabled { opacity: 0.45; cursor: not-allowed; }

.core-send-note {
  margin: 0 0 6px;
  font-size: var(--text-xs);
  color: var(--orange);
}
.core-draft-form {
  display: flex;
  gap: 8px;
  align-items: flex-end;
}
.core-draft-input {
  flex: 1;
  min-width: 0;
  resize: vertical;
  max-height: 160px;
  padding: 8px 10px;
  border-radius: var(--radius);
  border: 1px solid var(--border);
  background: var(--bg);
  color: var(--text);
  font-family: var(--font-mono);
  font-size: var(--text-sm);
}
.core-submit-col {
  display: flex;
  flex-direction: column;
  gap: 5px;
}
.core-send-btn, .core-force-btn {
  padding: 8px 14px;
  border-radius: var(--radius);
  border: 1px solid var(--blue);
  background: var(--blue);
  color: #fff;
  font-size: var(--text-xs);
  font-weight: 600;
  cursor: pointer;
  white-space: nowrap;
}
.core-force-btn {
  background: transparent;
  color: var(--orange);
  border-color: var(--orange);
  padding: 4px 10px;
}
.core-send-btn:disabled, .core-force-btn:disabled, .core-prefill-btn:disabled {
  opacity: 0.45;
  cursor: not-allowed;
}
.core-mode-switch {
  display: inline-flex;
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
.core-approve-bar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 6px;
  margin-top: 7px;
}
.qa-verified-badge {
  font-family: var(--font-mono);
  font-size: 10px;
  padding: 2px 6px;
  border-radius: 999px;
  border: 1px solid var(--green);
  color: var(--green);
}
.core-appr-btn {
  padding: 4px 10px;
  border-radius: var(--radius);
  border: 1px solid var(--border-strong);
  background: var(--surface);
  color: var(--text);
  font-size: var(--text-xs);
  font-weight: 600;
  cursor: pointer;
}
.core-appr-btn.yes { border-color: var(--green); color: var(--green); }
.core-appr-btn.no { border-color: var(--red); color: var(--red); }
.core-appr-btn.sticky { border-style: dashed; }
.core-appr-btn:disabled { opacity: 0.5; cursor: not-allowed; }
.core-approve-note {
  margin: 5px 0 0;
  font-size: var(--text-2xs);
  color: var(--orange);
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
.core-secret-form {
  display: flex;
  align-items: center;
  gap: 8px;
  flex-wrap: wrap;
}
.secret-prompt-pill {
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  color: var(--red);
}
.core-secret-input {
  flex: 1;
  min-width: 160px;
  padding: 7px 10px;
  border-radius: var(--radius);
  border: 1px solid var(--red);
  background: var(--bg);
  color: var(--text);
  font-family: var(--font-mono);
  font-size: var(--text-sm);
}
.core-prefill-btn {
  padding: 4px 10px;
  border-radius: var(--radius);
  border: 1px solid var(--blue);
  background: transparent;
  color: var(--blue);
  font-size: var(--text-xs);
  font-weight: 600;
  cursor: pointer;
  white-space: nowrap;
}
</style>
