<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { useCoreSessionsStore } from '../../stores/coreSessions'
import type { CoreSession, CoreSpaceInfo } from '../../api/types'

export type CoreSpaceDialogMode = 'create' | 'manage' | 'move'

const props = defineProps<{
  mode: CoreSpaceDialogMode
  /** For mode === 'manage' */
  space?: {
    instanceId: string
    machineId: string
    spaceId: string
    label: string
    cwd?: string
    sessionCount: number
    index: number
    count: number
    canReorder: boolean
  } | null
  /** For mode === 'move' */
  session?: CoreSession | null
}>()

const emit = defineEmits<{
  close: []
  newSession: [opts: { instanceId: string; machineId: string; spaceId: string; cwd?: string }]
}>()

const coreStore = useCoreSessionsStore()

type SubView = 'menu' | 'rename' | 'delete'
const subView = ref<SubView>('menu')
const busy = ref(false)
const formError = ref('')

// Create fields
const manageableSources = computed(() =>
  coreStore.sources.filter((s) => s.health === 'ready' && s.can_manage_spaces),
)
const instanceId = ref(manageableSources.value[0]?.instance_id || coreStore.sources[0]?.instance_id || 'local')
const availableMachines = computed(() => {
  const seen = new Set<string>(['local'])
  const src = coreStore.sources.find((s) => s.instance_id === instanceId.value)
  for (const mv of src?.machines || []) {
    if (mv.name && mv.state !== 'disconnected') seen.add(mv.name)
  }
  for (const sp of coreStore.spaces) {
    if (sp.instance_id === instanceId.value && sp.machine_id) seen.add(sp.machine_id)
  }
  return [...seen].sort((a, b) => (a === 'local' ? -1 : b === 'local' ? 1 : a.localeCompare(b)))
})
const machineId = ref('local')
const createLabel = ref('')
const createCwd = ref('')
const launchTerminal = ref(true)

// Rename field
const renameDraft = ref(props.space?.label || '')

// Move-session target
const targetSpaces = computed<CoreSpaceInfo[]>(() => {
  const s = props.session
  if (!s) return []
  return coreStore.spaces.filter(
    (sp) =>
      sp.instance_id === s.instance_id &&
      (sp.machine_id || 'local') === (s.machine_id || 'local'),
  )
})
const moveTargetId = ref(props.session?.space_id || '')

watch(
  () => props.space,
  (sp) => {
    renameDraft.value = sp?.label || ''
    subView.value = 'menu'
    formError.value = ''
  },
)
watch(
  () => props.session,
  (s) => {
    moveTargetId.value = s?.space_id || ''
    formError.value = ''
  },
)

const dialogTitle = computed(() => {
  if (props.mode === 'create') return 'New Core space'
  if (props.mode === 'move') return 'Move session to space'
  if (subView.value === 'rename') return 'Rename space'
  if (subView.value === 'delete') return 'Delete space'
  return props.space?.label || 'Space actions'
})

async function submitCreate() {
  const label = createLabel.value.trim()
  if (!label || busy.value) return
  busy.value = true
  formError.value = ''
  const inst = instanceId.value || 'local'
  const mach = machineId.value || 'local'
  const cwd = createCwd.value.trim() || undefined
  const beforeIds = new Set(
    coreStore.spaces
      .filter((sp) => sp.instance_id === inst && (sp.machine_id || 'local') === mach)
      .map((sp) => sp.id),
  )
  const res = await coreStore.createSpace({
    instance_id: instanceId.value || undefined,
    machine_id: mach,
    label,
    cwd,
  })
  busy.value = false
  if (!res.ok) {
    formError.value = res.error || 'Could not create space.'
    return
  }
  if (launchTerminal.value) {
    const createdSpaceId =
      res.spaceId ||
      coreStore.spaces.find(
        (sp) =>
          sp.instance_id === inst &&
          (sp.machine_id || 'local') === mach &&
          sp.source === 'herdrem' &&
          !beforeIds.has(sp.id) &&
          sp.label === label,
      )?.id
    coreStore.runSession({
      instance_id: instanceId.value || undefined,
      on: mach !== 'local' ? mach : undefined,
      cwd,
      space_id: createdSpaceId || undefined,
    })
  }
  emit('close')
}

async function submitRename() {
  const sp = props.space
  const label = renameDraft.value.trim()
  if (!sp || !label || busy.value) return
  busy.value = true
  formError.value = ''
  const res = await coreStore.renameSpace({
    instance_id: sp.instanceId,
    machine_id: sp.machineId,
    space_id: sp.spaceId,
    label,
  })
  busy.value = false
  if (res.ok) emit('close')
  else formError.value = res.error || 'Could not rename space.'
}

async function submitReorder(dir: -1 | 1) {
  const sp = props.space
  if (!sp || busy.value) return
  const nextIndex = Math.max(0, Math.min(sp.count - 1, sp.index + dir))
  if (nextIndex === sp.index) return
  busy.value = true
  formError.value = ''
  const res = await coreStore.reorderSpace({
    instance_id: sp.instanceId,
    machine_id: sp.machineId,
    space_id: sp.spaceId,
    insert_index: nextIndex,
  })
  busy.value = false
  if (res.ok) emit('close')
  else formError.value = res.error || 'Could not reorder space.'
}

async function submitDelete() {
  const sp = props.space
  if (!sp || busy.value) return
  busy.value = true
  formError.value = ''
  const res = await coreStore.deleteSpace({
    instance_id: sp.instanceId,
    machine_id: sp.machineId,
    space_id: sp.spaceId,
  })
  busy.value = false
  if (res.ok) emit('close')
  else formError.value = res.error || 'Could not delete space.'
}

async function submitMove() {
  const s = props.session
  if (!s || busy.value) return
  busy.value = true
  formError.value = ''
  const res = await coreStore.moveSessionToSpace(s.session_id, moveTargetId.value)
  busy.value = false
  if (res.ok) emit('close')
  else formError.value = res.error || 'Could not move session.'
}

function launchInSpace() {
  const sp = props.space
  if (!sp) return
  emit('newSession', {
    instanceId: sp.instanceId,
    machineId: sp.machineId,
    spaceId: sp.spaceId,
    cwd: sp.cwd,
  })
  emit('close')
}
</script>

<template>
  <div class="session-scrim" role="presentation" @click.self="emit('close')" @keydown.escape="emit('close')">
    <div class="session-sheet" role="dialog" aria-modal="true" :aria-label="dialogTitle">
      <h3 class="session-title">{{ dialogTitle }}</h3>
      <p v-if="formError" class="session-error" role="alert">{{ formError }}</p>

      <!-- Create new Core Space -->
      <form v-if="mode === 'create'" @submit.prevent="submitCreate">
        <label v-if="manageableSources.length > 1" class="session-label">
          Core instance
          <select v-model="instanceId">
            <option v-for="s in manageableSources" :key="s.instance_id" :value="s.instance_id">
              {{ s.instance_id }}
            </option>
          </select>
        </label>
        <label v-if="availableMachines.length > 1" class="session-label">
          Target machine
          <select v-model="machineId">
            <option v-for="m in availableMachines" :key="m" :value="m">{{ m }}</option>
          </select>
        </label>
        <label class="session-label">
          Space name
          <input v-model="createLabel" name="label" required maxlength="120" placeholder="e.g. herdrem-v2" autofocus />
        </label>
        <label class="session-label">
          Default working directory (optional)
          <input v-model="createCwd" name="cwd" placeholder="/path/to/project" />
        </label>
        <label class="session-check">
          <input v-model="launchTerminal" type="checkbox" name="launch_terminal" />
          <span>Also start a default terminal</span>
        </label>
        <div class="session-actions">
          <button type="button" :disabled="busy" @click="emit('close')">Cancel</button>
          <button type="submit" data-action="confirm-create-space" :disabled="busy || !createLabel.trim()">
            {{ busy ? 'Creating…' : 'Create' }}
          </button>
        </div>
      </form>

      <!-- Move Core session to another Space -->
      <form v-else-if="mode === 'move' && session" @submit.prevent="submitMove">
        <label class="session-label">
          Destination Space
          <select v-model="moveTargetId" data-testid="move-space-select">
            <option value="">Standalone (clear herdrem.space)</option>
            <option v-for="sp in targetSpaces" :key="sp.id" :value="sp.id">
              {{ sp.label }}{{ sp.source === 'app' ? ' (App)' : '' }}
            </option>
          </select>
        </label>
        <div class="session-actions">
          <button type="button" :disabled="busy" @click="emit('close')">Cancel</button>
          <button type="submit" data-action="confirm-move-session" :disabled="busy">
            {{ busy ? 'Moving…' : 'Move' }}
          </button>
        </div>
      </form>

      <!-- Manage existing herdrem Core Space -->
      <template v-else-if="mode === 'manage' && space">
        <template v-if="subView === 'menu'">
          <button type="button" data-action="new-session" @click="launchInSpace">New session in space</button>
          <button type="button" data-action="rename-space" @click="subView = 'rename'">Rename space</button>
          <button
            v-if="space.canReorder && space.index > 0"
            type="button"
            data-action="move-up"
            :disabled="busy"
            @click="submitReorder(-1)"
          >Move up</button>
          <button
            v-if="space.canReorder && space.index < space.count - 1"
            type="button"
            data-action="move-down"
            :disabled="busy"
            @click="submitReorder(1)"
          >Move down</button>
          <button
            type="button"
            data-action="delete-space"
            :disabled="space.sessionCount > 0"
            :title="space.sessionCount > 0 ? 'Move or finish sessions before deleting this space' : 'Delete empty space'"
            @click="subView = 'delete'"
          >Delete space{{ space.sessionCount > 0 ? ' (not empty)' : '' }}</button>
          <button type="button" @click="emit('close')">Cancel</button>
        </template>

        <form v-else-if="subView === 'rename'" @submit.prevent="submitRename">
          <label class="session-label">
            Name
            <input v-model="renameDraft" name="label" required maxlength="120" autofocus />
          </label>
          <div class="session-actions">
            <button type="button" :disabled="busy" @click="subView = 'menu'">Back</button>
            <button type="submit" data-action="confirm-rename-space" :disabled="busy || !renameDraft.trim()">
              {{ busy ? 'Saving…' : 'Save' }}
            </button>
          </div>
        </form>

        <div v-else-if="subView === 'delete'">
          <p>Delete empty space <strong>{{ space.label }}</strong>?</p>
          <div class="session-actions">
            <button type="button" :disabled="busy" @click="subView = 'menu'">Back</button>
            <button type="button" data-action="confirm-delete-space" :disabled="busy" @click="submitDelete">
              {{ busy ? 'Deleting…' : 'Delete' }}
            </button>
          </div>
        </div>
      </template>
    </div>
  </div>
</template>

<style scoped>
.session-scrim {
  position: fixed; inset: 0; z-index: 80;
  background: rgba(0, 0, 0, 0.35);
  display: flex; align-items: flex-end; justify-content: center;
}
.session-sheet {
  width: min(420px, 100%);
  background: var(--surface);
  color: var(--text);
  border: 1px solid var(--border);
  border-radius: var(--radius-lg) var(--radius-lg) 0 0;
  padding: 12px;
  display: flex; flex-direction: column; gap: 8px;
}
.session-sheet form {
  display: flex; flex-direction: column; gap: 8px;
}
.session-sheet button, .session-sheet input, .session-sheet select {
  font: inherit; color: inherit;
}
.session-sheet button {
  text-align: left;
  background: var(--surface-2);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  padding: 8px 10px;
  cursor: pointer;
}
.session-sheet button:disabled { opacity: var(--disabled-opacity, 0.45); cursor: not-allowed; }
.session-title { margin: 0; font-size: var(--text-md); }
.session-label { display: flex; flex-direction: column; gap: 4px; font-size: var(--text-sm); }
.session-label input, .session-label select {
  background: var(--surface-2);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  padding: 6px 8px;
}
.session-check {
  display: flex;
  align-items: center;
  gap: 8px;
  font-size: var(--text-sm);
  color: var(--text-dim);
  cursor: pointer;
  user-select: none;
}
.session-check input[type='checkbox'] {
  width: 15px;
  height: 15px;
  margin: 0;
  accent-color: var(--blue);
  cursor: pointer;
}
.session-actions { display: flex; justify-content: flex-end; gap: 8px; }
.session-actions button { text-align: center; }
.session-sheet p { margin: 0; color: var(--muted); font-size: var(--text-sm); }
.session-error {
  margin: 0; white-space: pre-wrap;
  font-family: var(--font-mono); font-size: var(--text-xs);
  color: var(--red); background: var(--red-soft);
  border-radius: var(--radius); padding: 8px;
}
</style>
