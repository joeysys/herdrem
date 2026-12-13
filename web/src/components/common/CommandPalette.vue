<script setup lang="ts">
import { computed, nextTick, onMounted, ref, watch } from 'vue'
import { bucket, displayAgent, paneTitle, workspaceLabel, spaceKey, spaceRefOfPane, paneSpaceKey } from '../../stores/connection'
import { coreCwdBase, coreSessionAgentName, coreSessionBucket, coreSessionTitle } from '../../stores/coreSessions'
import { coreSpaceKeyForInfo, coreSpaceKeyForSession } from '../../utils/sessionCard'
import type { CoreSession, CoreSpaceInfo, Pane, SpaceRef } from '../../api/types'

const props = defineProps<{
  panes: Pane[]
  coreSessions?: CoreSession[]
  coreSpaces?: CoreSpaceInfo[]
  canCreate?: boolean
  canCreateCore?: boolean
  canCreateCoreSpace?: boolean
  canWorktree?: boolean
}>()

const emit = defineEmits<{
  close: []
  openPane: [paneId: string]
  openCore: [sessionId: string]
  openSpace: [space: SpaceRef]
  openCoreSpace: [spaceKey: string]
  /** Built-in commands: 'new-workspace', 'new-shell', 'new-core-space', 'new-core-session' */
  command: [id: string]
  /** Open the workspace's ⋯ management menu (worktree actions live there) */
  workspaceMenu: [space: SpaceRef]
}>()

interface PalItem {
  key: string
  kind: 'pane' | 'workspace' | 'command'
  label: string
  detail: string
  run: () => void
}

interface PalGroup {
  key: string
  title: string
  items: { item: PalItem; idx: number }[]
}

const query = ref('')
const statusFilter = ref('all')
const active = ref(0)
const inputEl = ref<HTMLInputElement | null>(null)
const listEl = ref<HTMLElement | null>(null)

const STATUS_CHIPS = ['all', 'blocked', 'working', 'done', 'idle']

function paneMatches(p: Pane, q: string): boolean {
  if (!q) return true
  const hay = [
    paneTitle(p),
    p.pane_id,
    displayAgent(p),
    p.project,
    p.host,
    p.workspace_label,
    p.cwd,
    p.terminal_title_stripped,
  ].map((s) => (s || '').toLowerCase())
  return hay.some((s) => s.includes(q))
}

interface WsInfo {
  key: string
  ref: SpaceRef
  id: string
  label: string
  host: string
}

const workspaces = computed<WsInfo[]>(() => {
  const seen = new Map<string, WsInfo>()
  for (const p of props.panes) {
    const ref = spaceRefOfPane(p)
    const key = spaceKey(ref)
    if (seen.has(key)) continue
    seen.set(key, { key, ref, id: ref.workspace_id, label: workspaceLabel(p) || ref.workspace_id, host: ref.host })
  }
  return [...seen.values()]
})

/** Sections: Commands first, then one per (host, workspace_id) workspace. */
const groups = computed<PalGroup[]>(() => {
  const q = query.value.trim().toLowerCase()
  const out: PalGroup[] = []
  let idx = 0
  const push = (key: string, title: string, items: PalItem[]) => {
    if (!items.length) return
    out.push({
      key,
      title,
      items: items.map((item) => ({ item, idx: idx++ })),
    })
  }

  const hasTuiCreate = Boolean(props.canCreate)
  const hasCoreCreate = Boolean(props.canCreateCore || props.canCreateCoreSpace)
  const dualCreate = hasTuiCreate && hasCoreCreate
  if (hasTuiCreate || hasCoreCreate) {
    const cmds: PalItem[] = []
    const addCmd = (id: string, label: string, detail: string) => {
      if (q && !label.toLowerCase().includes(q) && !detail.toLowerCase().includes(q)) return
      cmds.push({
        key: `cmd:${id}`,
        kind: 'command',
        label,
        detail,
        run: () => emit('command', id),
      })
    }
    if (hasTuiCreate) {
      addCmd('new-workspace', dualCreate ? 'New space (TUI)' : 'New space', dualCreate ? 'TUI' : 'pane_create')
      addCmd('new-shell', dualCreate ? 'New session (TUI)' : 'New session', dualCreate ? 'TUI' : 'pane_create')
    }
    if (props.canCreateCoreSpace) {
      addCmd('new-core-space', dualCreate ? 'New space (Core)' : 'New space', 'Core')
    }
    if (props.canCreateCore) {
      addCmd('new-core-session', dualCreate ? 'New session (Core)' : 'New session', 'Core')
    }
    push('cmd', 'Commands', cmds)
  }

  const labelCounts = new Map<string, number>()
  for (const ws of workspaces.value) {
    labelCounts.set(ws.label, (labelCounts.get(ws.label) || 0) + 1)
  }

  for (const ws of workspaces.value) {
    const wsMatch =
      !q ||
      ws.label.toLowerCase().includes(q) ||
      ws.id.toLowerCase().includes(q) ||
      ws.host.toLowerCase().includes(q)
    const items: PalItem[] = []
    if (wsMatch) {
      items.push({
        key: `ws:${ws.key}`,
        kind: 'workspace',
        label: ws.label,
        detail: `workspace · ${ws.host}`,
        run: () => emit('openSpace', ws.ref),
      })
      if (props.canWorktree) {
        items.push({
          key: `wt:${ws.key}`,
          kind: 'command',
          label: 'New worktree…',
          detail: `in ${ws.label} · ${ws.host}`,
          run: () => emit('workspaceMenu', ws.ref),
        })
      }
    }
    for (const p of props.panes) {
      if (paneSpaceKey(p) !== ws.key) continue
      if (statusFilter.value !== 'all' && bucket(p.status) !== statusFilter.value) continue
      if (!paneMatches(p, q)) continue
      items.push({
        key: `pane:${ws.key}:${p.pane_id}`,
        kind: 'pane',
        label: paneTitle(p),
        detail: `${displayAgent(p)}${p.status ? ` · ${bucket(p.status)}` : ''}`,
        run: () => emit('openPane', p.pane_id),
      })
    }
    const groupTitle = (labelCounts.get(ws.label) || 0) > 1 ? `${ws.label} (${ws.host})` : ws.label
    push(`ws:${ws.key}`, groupTitle, items)
  }

  interface CoreSpaceGroup {
    key: string
    id: string
    label: string
    machineId: string
    source: 'app' | 'herdrem' | 'dir'
    sessions: CoreSession[]
  }
  const coreGroupMap = new Map<string, CoreSpaceGroup>()
  for (const sp of props.coreSpaces ?? []) {
    const key = coreSpaceKeyForInfo(sp)
    coreGroupMap.set(key, {
      key,
      id: sp.id,
      label: sp.label || sp.id,
      machineId: sp.machine_id || 'local',
      source: sp.source === 'herdrem' ? 'herdrem' : 'app',
      sessions: [],
    })
  }
  for (const s of props.coreSessions ?? []) {
    const key = coreSpaceKeyForSession(s)
    let grp = coreGroupMap.get(key)
    if (!grp) {
      const isSpace = Boolean(s.space_id || s.space_label)
      grp = {
        key,
        id: s.space_id || '',
        label: isSpace ? (s.space_label || s.space_id || 'Core Space') : (coreCwdBase(s) || 'Core'),
        machineId: s.machine_id || 'local',
        source: !isSpace ? 'dir' : s.space_source === 'herdrem' ? 'herdrem' : 'app',
        sessions: [],
      }
      coreGroupMap.set(key, grp)
    }
    grp.sessions.push(s)
  }

  const coreGroups = [...coreGroupMap.values()]
  const coreLabelCounts = new Map<string, number>()
  for (const g of coreGroups) {
    coreLabelCounts.set(g.label, (coreLabelCounts.get(g.label) || 0) + 1)
  }

  for (const grp of coreGroups) {
    const spaceMatch =
      !q ||
      grp.label.toLowerCase().includes(q) ||
      grp.id.toLowerCase().includes(q) ||
      grp.machineId.toLowerCase().includes(q)
    const items: PalItem[] = []
    if (spaceMatch && statusFilter.value === 'all') {
      const kindDesc = grp.source === 'app' ? 'app space' : grp.source === 'herdrem' ? 'core space' : 'directory'
      items.push({
        key: `cws:${grp.key}`,
        kind: 'workspace',
        label: grp.label,
        detail: `${kindDesc} · ${grp.machineId}`,
        run: () => emit('openCoreSpace', grp.key),
      })
    }
    for (const s of grp.sessions) {
      if (statusFilter.value !== 'all' && coreSessionBucket(s) !== statusFilter.value) continue
      const hay = [
        coreSessionTitle(s),
        coreSessionAgentName(s),
        s.native_address,
        s.machine_id,
        s.cwd,
        s.branch,
        s.space_label,
        s.tab_label,
      ].map((x) => (x || '').toLowerCase())
      if (q && !hay.some((x) => x.includes(q))) continue
      const agentTag = coreSessionAgentName(s) || 'shell'
      items.push({
        key: `core:${s.session_id}`,
        kind: 'pane',
        label: coreSessionTitle(s),
        detail: `${agentTag} · ${coreSessionBucket(s)}`,
        run: () => emit('openCore', s.session_id),
      })
    }
    const groupTitle = (coreLabelCounts.get(grp.label) || 0) > 1 ? `${grp.label} (${grp.machineId})` : grp.label
    push(`cws:${grp.key}`, groupTitle, items)
  }
  return out
})

const flat = computed<PalItem[]>(() =>
  groups.value.flatMap((g) => g.items.map((i) => i.item)),
)

watch([query, statusFilter], () => {
  active.value = 0
})

function move(delta: number) {
  const n = flat.value.length
  if (!n) return
  active.value = (active.value + delta + n) % n
  nextTick(() => {
    listEl.value?.querySelector(`[data-idx="${active.value}"]`)?.scrollIntoView({ block: 'nearest' })
  })
}

function pick(item: PalItem) {
  item.run()
  emit('close')
}

// Section-level keys only: work wherever focus sits inside the palette.
// Nav/Enter keys stay on the input so the filter chips (and any future
// buttons) keep their native Enter/Space activation.
function onPaletteKey(e: KeyboardEvent) {
  if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === 'k') {
    e.preventDefault()
    emit('close')
    return
  }
  if (e.key === 'Escape') {
    e.preventDefault()
    emit('close')
  }
}

function onInputKey(e: KeyboardEvent) {
  switch (e.key) {
    case 'ArrowDown':
      e.preventDefault()
      move(1)
      return
    case 'ArrowUp':
      e.preventDefault()
      move(-1)
      return
    case 'Home':
      e.preventDefault()
      active.value = 0
      return
    case 'End':
      e.preventDefault()
      active.value = Math.max(0, flat.value.length - 1)
      return
    case 'Enter':
      e.preventDefault()
      if (flat.value[active.value]) pick(flat.value[active.value])
      return
  }
}

onMounted(() => {
  inputEl.value?.focus()
})
</script>

<template>
  <div class="pal-scrim" @click.self="emit('close')">
    <section class="pal" role="dialog" aria-modal="true" aria-label="Command palette" @keydown="onPaletteKey">
      <input
        ref="inputEl"
        v-model="query"
        class="pal-input"
        type="text"
        placeholder="Jump to pane, workspace, or command…"
        aria-label="Command palette search"
        role="combobox"
        aria-autocomplete="list"
        aria-expanded="true"
        aria-controls="pal-results"
        :aria-activedescendant="flat[active] ? `pal-opt-${active}` : undefined"
        @keydown="onInputKey"
      />
      <div class="pal-chips" role="group" aria-label="Filter panes by status">
        <button
          v-for="c in STATUS_CHIPS"
          :key="c"
          type="button"
          class="pal-chip"
          :class="{ on: statusFilter === c }"
          @click="statusFilter = c"
        >
          {{ c }}
        </button>
      </div>
      <div id="pal-results" ref="listEl" class="pal-list" role="listbox" aria-label="Results">
        <div v-for="grp in groups" :key="grp.key" class="pal-section" role="group" :aria-label="grp.title">
          <div class="pal-group" role="presentation">{{ grp.title }}</div>
          <div
            v-for="entry in grp.items"
            :id="`pal-opt-${entry.idx}`"
            :key="entry.item.key"
            :data-idx="entry.idx"
            class="pal-item"
            :class="[entry.item.kind, { active: entry.idx === active }]"
            role="option"
            :aria-selected="entry.idx === active"
            @click="pick(entry.item)"
            @mouseenter="active = entry.idx"
          >
            <span class="pal-label">{{ entry.item.label }}</span>
            <span class="pal-detail">{{ entry.item.detail }}</span>
          </div>
        </div>
        <p v-if="!flat.length" class="pal-empty">No matches.</p>
      </div>
    </section>
  </div>
</template>

<style scoped>
.pal-scrim {
  position: fixed;
  inset: 0;
  z-index: 80;
  background: rgba(0, 0, 0, 0.45);
  display: flex;
  align-items: flex-start;
  justify-content: center;
  padding: 8vh 16px 16px;
}
.pal {
  width: min(520px, 100%);
  max-height: min(72vh, 640px);
  display: flex;
  flex-direction: column;
  background: var(--surface);
  color: var(--text);
  border: 1px solid var(--border-strong);
  border-radius: var(--radius-lg);
  box-shadow: var(--shadow-2);
}
.pal-input {
  margin: 10px 12px 6px;
  padding: 8px 10px;
  font: inherit;
  font-size: var(--text-sm);
  color: var(--text);
  background: var(--bg);
  border: 1px solid var(--border);
  border-radius: var(--radius);
}
.pal-input:focus {
  outline: none;
  border-color: var(--blue);
}
.pal-chips {
  display: flex;
  gap: 6px;
  padding: 0 12px 8px;
  border-bottom: 1px solid var(--border);
}
.pal-chip {
  font-size: var(--text-2xs);
  padding: 2px 8px;
  border-radius: 99px;
  border: 1px solid var(--border);
  background: transparent;
  color: var(--muted);
  cursor: pointer;
  text-transform: capitalize;
}
.pal-chip.on {
  color: var(--blue);
  border-color: var(--blue);
  background: var(--blue-soft);
}
.pal-list {
  overflow-y: auto;
  padding: 4px 6px 8px;
}
.pal-group {
  margin: 8px 6px 2px;
  font-size: var(--text-2xs);
  font-weight: 600;
  color: var(--faint);
  text-transform: uppercase;
  letter-spacing: 0.08em;
}
.pal-item {
  display: flex;
  align-items: baseline;
  gap: 10px;
  padding: 6px 8px;
  border-radius: var(--radius);
  cursor: pointer;
}
.pal-item.active {
  background: var(--blue-soft);
}
.pal-label {
  font-size: var(--text-sm);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.pal-item.command .pal-label {
  color: var(--blue);
}
.pal-item.workspace .pal-label {
  font-weight: 600;
}
.pal-detail {
  margin-left: auto;
  flex: 0 0 auto;
  font-size: var(--text-2xs);
  color: var(--faint);
}
.pal-empty {
  padding: 16px;
  text-align: center;
  color: var(--muted);
  font-size: var(--text-sm);
}
</style>
