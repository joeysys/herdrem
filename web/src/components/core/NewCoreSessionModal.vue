<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useCoreSessionsStore } from '../../stores/coreSessions'

const props = defineProps<{
  initialInstanceId?: string
  initialMachineId?: string
  initialSpaceId?: string
  initialCwd?: string
}>()
const emit = defineEmits<{ close: [] }>()
const coreStore = useCoreSessionsStore()

const instanceId = ref(props.initialInstanceId || '')
const formError = ref('')
// Keep the chosen instance while it stays ready; when the source list changes
// prefer a ready one, then the current pick, then the first entry.
watch(
  () => coreStore.sources,
  (sources) => {
    if (sources.some((s) => s.instance_id === instanceId.value && s.health === 'ready')) return
    instanceId.value =
      (
        sources.find((s) => s.instance_id === props.initialInstanceId && s.health === 'ready') ??
        sources.find((s) => s.health === 'ready') ??
        sources.find((s) => s.instance_id === instanceId.value) ??
        sources[0]
      )?.instance_id ?? ''
  },
  { immediate: true },
)
const machineId = ref(props.initialMachineId || 'local')
const mode = ref<'shell' | 'agent' | 'line'>('shell')
const agent = ref('claude')
const commandLine = ref('')
const cwd = ref(props.initialCwd || '')
const name = ref('')
const spaceId = ref(props.initialSpaceId || '')
const tabId = ref('')

const availableMachines = computed(() => {
  const seen = new Set<string>(['local'])
  for (const src of coreStore.sources) {
    if (!instanceId.value || src.instance_id === instanceId.value) {
      for (const mv of src.machines || []) {
        if (mv.name && mv.state !== 'disconnected') seen.add(mv.name)
      }
    }
  }
  for (const sp of coreStore.spaces) {
    if (!instanceId.value || sp.instance_id === instanceId.value) {
      if (sp.machine_id) seen.add(sp.machine_id)
    }
  }
  for (const s of coreStore.sessions) {
    if (!instanceId.value || s.instance_id === instanceId.value) {
      if (s.machine_id) seen.add(s.machine_id)
    }
  }
  return [...seen].sort((a, b) => (a === 'local' ? -1 : b === 'local' ? 1 : a.localeCompare(b)))
})

const availableSpaces = computed(() =>
  coreStore.spaces.filter(
    (sp) =>
      (!instanceId.value || sp.instance_id === instanceId.value) &&
      (sp.machine_id || 'local') === (machineId.value || 'local'),
  ),
)
const availableTabs = computed(() => {
  const sp = availableSpaces.value.find((s) => s.id === spaceId.value)
  return sp?.tabs || []
})

watch(instanceId, () => {
  if (!availableMachines.value.includes(machineId.value)) {
    machineId.value = availableMachines.value[0] || 'local'
  }
  spaceId.value = ''
  tabId.value = ''
})

watch(machineId, () => {
  spaceId.value = ''
  tabId.value = ''
})

watch(spaceId, (nextId) => {
  tabId.value = ''
  if (!nextId) return
  const sp = availableSpaces.value.find((s) => s.id === nextId)
  if (sp?.cwd && !cwd.value.trim()) {
    cwd.value = sp.cwd
  }
})

const modalEl = ref<HTMLElement | null>(null)
let prevFocus: HTMLElement | null = null

onMounted(() => {
  const ae = document.activeElement
  if (ae instanceof HTMLElement) prevFocus = ae
  modalEl.value?.focus()
})

onBeforeUnmount(() => {
  if (prevFocus?.isConnected) prevFocus.focus()
})

function onModalKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape') {
    e.preventDefault()
    e.stopPropagation()
    emit('close')
    return
  }
  if (e.key !== 'Tab') return
  const root = modalEl.value
  if (!root) return
  const items = [...root.querySelectorAll<HTMLElement>(
    'button:not([disabled]),input:not([disabled]),select:not([disabled]),textarea:not([disabled]),a[href]',
  )].filter((el) => !el.closest('[hidden]'))
  if (!items.length) return
  const idx = items.indexOf(document.activeElement as HTMLElement)
  e.preventDefault()
  const next = e.shiftKey
    ? idx <= 0
      ? items[items.length - 1]
      : items[idx - 1]
    : idx < 0 || idx === items.length - 1
      ? items[0]
      : items[idx + 1]
  next.focus()
}

function submit() {
  formError.value = ''
  if (!coreStore.sources.length) {
    formError.value = 'Waiting for available Core instances.'
    return
  }
  if (mode.value === 'line' && !commandLine.value.trim()) {
    formError.value = 'Enter a command.'
    return
  }
  const selectedSpace = spaceId.value
    ? availableSpaces.value.find((sp) => sp.id === spaceId.value)
    : undefined
  const targetMachine = selectedSpace?.machine_id || machineId.value || 'local'
  const payload: Parameters<typeof coreStore.runSession>[0] = {
    instance_id: instanceId.value || undefined,
    on: targetMachine !== 'local' ? targetMachine : undefined,
    cwd: cwd.value.trim() || undefined,
    name: name.value.trim() || undefined,
    space_id: spaceId.value || undefined,
    tab_id: tabId.value || undefined,
  }
  if (mode.value === 'agent') {
    payload.agent = agent.value
  } else if (mode.value === 'line') {
    payload.line = commandLine.value.trim()
  }
  if (coreStore.runSession(payload)) {
    emit('close')
  } else {
    formError.value = 'Not connected. Session was not launched.'
  }
}
</script>

<template>
  <div class="core-modal-backdrop" role="presentation" @click.self="emit('close')">
    <div
      ref="modalEl"
      class="core-modal"
      role="dialog"
      aria-modal="true"
      aria-label="New Core session"
      tabindex="-1"
      @keydown="onModalKeydown"
    >
      <header class="cm-head">
        <h3>New Core session</h3>
        <button type="button" class="cm-close" aria-label="Close" @click="emit('close')">✕</button>
      </header>
      <form class="cm-body" @submit.prevent="submit">
        <label v-if="coreStore.sources.length > 1" class="cm-field">
          <span>Core instance</span>
          <select v-model="instanceId" data-testid="core-instance-select">
            <option v-for="s in coreStore.sources" :key="s.instance_id" :value="s.instance_id">
              {{ s.instance_id }} ({{ s.health }})
            </option>
          </select>
        </label>

        <label v-if="availableMachines.length > 1" class="cm-field">
          <span>Target machine</span>
          <select v-model="machineId" data-testid="core-machine-select">
            <option v-for="m in availableMachines" :key="m" :value="m">
              {{ m === 'local' ? 'Local machine' : m }}
            </option>
          </select>
        </label>

        <label class="cm-field">
          <span>Startup mode</span>
          <select v-model="mode">
            <option value="shell">Shell (default)</option>
            <option value="agent">Agent</option>
            <option value="line">Custom command</option>
          </select>
        </label>

        <label v-if="mode === 'agent'" class="cm-field">
          <span>Agent</span>
          <select v-model="agent">
            <option value="claude">claude</option>
            <option value="codex">codex</option>
            <option value="gemini">gemini</option>
            <option value="pi">pi</option>
            <option value="opencode">opencode</option>
          </select>
        </label>

        <label v-if="mode === 'line'" class="cm-field">
          <span>Command</span>
          <input v-model="commandLine" type="text" placeholder="e.g. npm test or claude" required />
        </label>

        <label class="cm-field">
          <span>Working directory (optional; must be under a root allowed by the relay)</span>
          <input v-model="cwd" type="text" placeholder="/path/to/project" />
        </label>

        <label class="cm-field">
          <span>Session name (optional)</span>
          <input v-model="name" type="text" placeholder="e.g. dev-agent" />
        </label>

        <template v-if="availableSpaces.length > 0">
          <label class="cm-field">
            <span>Space (optional)</span>
            <select v-model="spaceId" data-testid="core-space-select">
              <option value="">No Space (standalone Core session)</option>
              <option
                v-for="sp in availableSpaces"
                :key="`${sp.instance_id}:${sp.machine_id}:${sp.id}`"
                :value="sp.id"
              >
                {{ sp.label }}{{ sp.source === 'app' ? ' (App)' : sp.source === 'herdrem' ? ' (Core)' : '' }}
              </option>
            </select>
          </label>
          <label v-if="spaceId && availableTabs.length > 0" class="cm-field">
            <span>Desktop app Tab (optional; leave blank to create a new tab)</span>
            <select v-model="tabId" data-testid="core-tab-select">
              <option value="">Create a tab in the selected Space</option>
              <option v-for="tb in availableTabs" :key="tb.id" :value="tb.id">{{ tb.label || tb.id }}</option>
            </select>
          </label>
        </template>
        <p v-else class="cm-hint">
          No Spaces yet. New sessions will be grouped by project directory.
        </p>

        <p v-if="formError" class="cm-error" role="alert">{{ formError }}</p>

        <div class="cm-actions">
          <button type="button" class="cm-cancel" @click="emit('close')">Cancel</button>
          <button type="submit" class="cm-submit">Launch</button>
        </div>
      </form>
    </div>
  </div>
</template>

<style scoped>
.core-modal-backdrop {
  position: fixed;
  inset: 0;
  z-index: 90;
  background: rgba(0, 0, 0, 0.55);
  display: grid;
  place-items: center;
  padding: 16px;
}
.core-modal {
  width: min(440px, 100%);
  background: var(--surface);
  border: 1px solid var(--border-strong);
  border-radius: var(--radius-lg);
  box-shadow: var(--shadow-2);
  overflow: hidden;
}
.cm-head {
  display: flex;
  align-items: center;
  justify-content: space-between;
  padding: 12px 16px;
  border-bottom: 1px solid var(--border);
}
.cm-head h3 { margin: 0; font-size: var(--text-md); }
.cm-close {
  background: transparent;
  border: none;
  color: var(--muted);
  font-size: 16px;
  cursor: pointer;
}
.cm-body {
  padding: 14px 16px;
  display: flex;
  flex-direction: column;
  gap: 11px;
}
.cm-field {
  display: flex;
  flex-direction: column;
  gap: 4px;
  font-size: var(--text-xs);
  color: var(--text-dim);
}
.cm-field input, .cm-field select {
  padding: 7px 10px;
  border-radius: var(--radius);
  border: 1px solid var(--border);
  background: var(--bg);
  color: var(--text);
  font-family: var(--font-mono);
  font-size: var(--text-xs);
}
.cm-hint {
  margin: 0;
  font-size: var(--text-2xs);
  color: var(--muted);
}
.cm-error {
  margin: 0;
  font-size: var(--text-xs);
  color: var(--red);
}
.core-modal:focus {
  outline: none;
}
.cm-actions {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
  margin-top: 6px;
}
.cm-cancel {
  padding: 7px 12px;
  border-radius: var(--radius);
  border: 1px solid var(--border);
  background: var(--surface-2);
  color: var(--text);
  cursor: pointer;
}
.cm-submit {
  padding: 7px 14px;
  border-radius: var(--radius);
  border: 1px solid var(--blue);
  background: var(--blue);
  color: #fff;
  font-weight: 600;
  cursor: pointer;
}
</style>
