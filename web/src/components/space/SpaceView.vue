<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue'
import { bucket, paneKind, canMarkRead, paneTitle, spaceTitle, spaceKey, spaceRefOfPane, paneSpaceKey } from '../../stores/connection'
import { ws } from '../../api/ws'
import { dispatchRespond, promptChecked } from '../../utils/guard'
import { approvalNotes } from '../../stores/sendAck'
import { useHaptic } from '../../composables/useHaptic'
import { safeStorage } from '../../utils/storage'
import { insertIndex } from '../../utils/session'
import type { CoreSession, CoreSourceStatus, CoreSpaceInfo, Pane, SpaceRef } from '../../api/types'
import {
  canMarkCoreSessionRead,
  coreCwdBase,
  coreSessionBucket,
  coreSessionKind,
  coreSessionTitle,
  useCoreSessionsStore,
} from '../../stores/coreSessions'
import SessionCard from '../agent/SessionCard.vue'
import {
  coreSessionActivityMs,
  coreSessionToCard,
  coreSpaceKeyForInfo,
  coreSpaceKeyForSession,
  tuiPaneToCard,
} from '../../utils/sessionCard'
import SessionMenu from './SessionMenu.vue'
import CoreSpaceDialog from './CoreSpaceDialog.vue'

const props = defineProps<{
  agents: Pane[]
  now: number
  modelValue?: SpaceRef | null
  activePaneId?: string
  canCreatePane?: boolean
  canManage?: boolean
  canWorktree?: boolean
  /** When set, open that workspace's ⋯ menu once mounted/updated (palette). */
  menuSpace?: SpaceRef | null
  uncommittedNotice?: string
  uncommittedEmptyMessage?: string
  /** Optional Core sessions, Spaces, and source capabilities for unified Spaces view. */
  coreSessions?: CoreSession[]
  coreSpaces?: CoreSpaceInfo[]
  coreSources?: CoreSourceStatus[]
  activeCoreSessionId?: string
  coreSpace?: string | null
  includeEmptyCoreSpaces?: boolean
  canManageCoreSpaces?: boolean
  canCoreApprove?: boolean
  canCoreMarkRead?: boolean
  justDoneIds?: Set<string>
}>()
const emit = defineEmits<{
  openTerminal: [paneId: string]
  openCore: [sessionId: string]
  openCoreCtx: [session: CoreSession, event: Event]
  'update:modelValue': [value: SpaceRef | null]
  'update:coreSpace': [value: string | null]
  back: []
  newTab: [workspaceId: string, host?: string]
  newCoreSession: [opts: { instanceId: string; machineId: string; spaceId?: string; cwd?: string }]
  'menu-opened': []
}>()

interface Space {
  key: string
  ref: SpaceRef
  id: string
  label: string
  host: string
  panes: Pane[]
  status: string
  agentCount: number
  shellCount: number
  order?: number
  linked: boolean
}

const activeSpaceRef = computed({
  get: () => props.modelValue ?? null,
  set: (v) => emit('update:modelValue', v),
})
const activeSpaceKey = computed(() => (activeSpaceRef.value ? spaceKey(activeSpaceRef.value) : null))

const spaces = computed<Space[]>(() => {
  const map = new Map<string, { ref: SpaceRef; panes: Pane[] }>()
  for (const a of props.agents) {
    const ref = spaceRefOfPane(a)
    const key = spaceKey(ref)
    if (!map.has(key)) map.set(key, { ref, panes: [] })
    map.get(key)!.panes.push(a)
  }
  const rows = [...map.entries()].map(([key, { ref, panes }]) => {
    const label = spaceTitle(panes)
    const host = ref.host
    const id = ref.workspace_id
    const agentCount = panes.filter((p) => paneKind(p) === 'agent').length
    const shellCount = panes.filter((p) => paneKind(p) === 'shell').length
    return {
      key, ref, id, label, host, panes,
      status: aggregateStatus(panes),
      agentCount, shellCount,
      order: spaceOrder(panes),
      linked: panes.some((p) => p.workspace_linked === true),
    }
  })
  if (!manualOrder.value) {
    return rows.sort((a, b) => spaceRecency(b.panes) - spaceRecency(a.panes))
  }
  return rows.sort((a, b) => {
    if (a.order === undefined && b.order === undefined) return spaceRecency(b.panes) - spaceRecency(a.panes)
    if (a.order === undefined) return 1
    if (b.order === undefined) return -1
    if (a.order !== b.order) return a.order - b.order
    return spaceRecency(b.panes) - spaceRecency(a.panes)
  })
})

/** Lowest reported workspace number among the panes. Undefined when this
 *  relay did not send one, so 0 stays a real position. */
function spaceOrder(panes: Pane[]): number | undefined {
  let best: number | undefined
  for (const p of panes) {
    if (typeof p.workspace_order !== 'number') continue
    if (best === undefined || p.workspace_order < best) best = p.workspace_order
  }
  return best
}

/** Grid order follows each space's most recently active pane, independent of
 *  the input order — `filtered` pins blocked panes, which must not promote a
 *  whole workspace in the grid. */
function spaceRecency(panes: Pane[]): number {
  let m = 0
  for (const p of panes) m = Math.max(m, p.last_active || 0)
  return m
}

function aggregateStatus(panes: Pane[]): string {
  const bs = panes.map((p) => bucket(p.status))
  if (bs.includes('blocked')) return 'blocked'
  if (bs.includes('done')) return 'done'
  if (bs.includes('working')) return 'working'
  return 'idle'
}

const activeSpace = computed(() => spaces.value.find((s) => s.key === activeSpaceKey.value) || null)

// --- Unified Core Spaces (herdr-app read-only + herdrem-spaces managed + dir fallback) ---
interface CoreSpaceCard {
  key: string
  instanceId: string
  machineId: string
  spaceId: string
  label: string
  origin: string
  source: 'app' | 'herdrem' | 'dir'
  cwd: string
  order?: number
  sessions: CoreSession[]
  status: string
  agentCount: number
  shellCount: number
  recency: number
  canEdit: boolean
}

const activeCoreSpaceKey = computed({
  get: () => props.coreSpace ?? null,
  set: (v) => emit('update:coreSpace', v),
})

function sourceAllowsSpaceManage(instanceId: string): boolean {
  if (!props.canManageCoreSpaces) return false
  const src = (props.coreSources || []).find((s) => s.instance_id === instanceId)
  return Boolean(src?.can_manage_spaces)
}

function aggregateCoreStatus(list: CoreSession[]): string {
  const bs = list.map((s) => coreSessionBucket(s))
  if (bs.includes('blocked')) return 'blocked'
  if (bs.includes('done')) return 'done'
  if (bs.includes('working')) return 'working'
  if (bs.length > 0 && bs.every((b) => b === 'exited')) return 'exited'
  return 'idle'
}

const coreSpaceCards = computed<CoreSpaceCard[]>(() => {
  const map = new Map<string, CoreSpaceCard>()
  const coreSess = props.coreSessions || []
  const declaredSpaces = props.coreSpaces || []

  // Seed declared Spaces (both herdr-app and herdrem-spaces) so metadata
  // (source, cwd, order) and empty Spaces are preserved.
  for (const sp of declaredSpaces) {
    const instanceId = sp.instance_id || 'local'
    const machineId = sp.machine_id || 'local'
    const key = coreSpaceKeyForInfo(sp)
    const src: 'app' | 'herdrem' = sp.source === 'herdrem' ? 'herdrem' : 'app'
    map.set(key, {
      key,
      instanceId,
      machineId,
      spaceId: sp.id,
      label: sp.label || sp.id,
      origin: '',
      source: src,
      cwd: sp.cwd || '',
      order: sp.order,
      sessions: [],
      status: 'idle',
      agentCount: 0,
      shellCount: 0,
      recency: 0,
      canEdit: src === 'herdrem' && sourceAllowsSpaceManage(instanceId),
    })
  }

  for (const s of coreSess) {
    const instanceId = s.instance_id || 'local'
    const machineId = s.machine_id || 'local'
    const key = coreSpaceKeyForSession(s)
    const isSpace = Boolean(s.space_id || s.space_label)
    let card = map.get(key)
    if (!card) {
      const src: 'app' | 'herdrem' | 'dir' = !isSpace
        ? 'dir'
        : s.space_source === 'herdrem'
          ? 'herdrem'
          : 'app'
      card = {
        key,
        instanceId,
        machineId,
        spaceId: s.space_id || '',
        label: isSpace ? (s.space_label || s.space_id || 'Core Space') : (coreCwdBase(s) || 'Core'),
        origin: '',
        source: src,
        cwd: s.cwd || '',
        sessions: [],
        status: 'idle',
        agentCount: 0,
        shellCount: 0,
        recency: 0,
        canEdit: src === 'herdrem' && sourceAllowsSpaceManage(instanceId),
      }
      map.set(key, card)
    } else if (isSpace && s.space_label && card.label === card.spaceId) {
      card.label = s.space_label
    }
    card.sessions.push(s)
  }

  const list = [...map.values()].filter((c) => {
    if (c.sessions.length > 0) return true
    if (activeCoreSpaceKey.value && c.key === activeCoreSpaceKey.value) return true
    return Boolean(props.includeEmptyCoreSpaces)
  })

  for (const c of list) {
    c.status = aggregateCoreStatus(c.sessions)
    c.agentCount = c.sessions.filter((s) => coreSessionKind(s) === 'agent').length
    c.shellCount = c.sessions.filter((s) => coreSessionKind(s) === 'shell').length
    let latest = 0
    for (const s of c.sessions) {
      latest = Math.max(latest, coreSessionActivityMs(s))
    }
    c.recency = latest
  }

  // Compute instance/machine origin labels when multi-instance or remote machines exist.
  const distinctInstances = new Set(list.map((c) => c.instanceId))
  const distinctMachines = new Set(list.map((c) => c.machineId))
  const showInstance =
    (props.coreSources?.length || 0) > 1 ||
    distinctInstances.size > 1 ||
    [...distinctInstances].some((id) => id !== 'local')
  const showMachine =
    distinctMachines.size > 1 ||
    [...distinctMachines].some((m) => m !== 'local')

  const sameOriginLabelCounts = new Map<string, number>()
  for (const c of list) {
    const k = JSON.stringify([c.instanceId, c.machineId, c.source === 'dir', c.label])
    sameOriginLabelCounts.set(k, (sameOriginLabelCounts.get(k) || 0) + 1)
  }

  for (const c of list) {
    const originParts: string[] = []
    if (showInstance) originParts.push(c.instanceId)
    if (showMachine) originParts.push(c.machineId)
    c.origin = originParts.join(' / ')
    const k = JSON.stringify([c.instanceId, c.machineId, c.source === 'dir', c.label])
    if ((sameOriginLabelCounts.get(k) || 0) > 1) {
      if (c.source === 'dir' && c.cwd) {
        c.label = c.cwd
      } else if (c.spaceId && c.spaceId !== c.label) {
        c.label = `${c.label} (${c.spaceId})`
      }
    }
  }

  if (!manualOrder.value) {
    return list.sort((a, b) => {
      if (a.recency !== b.recency) return b.recency - a.recency
      if (a.order !== undefined && b.order !== undefined && a.order !== b.order) return a.order - b.order
      return a.label.localeCompare(b.label)
    })
  }
  return list.sort((a, b) => {
    if (a.order === undefined && b.order === undefined) return b.recency - a.recency
    if (a.order === undefined) return 1
    if (b.order === undefined) return -1
    if (a.order !== b.order) return a.order - b.order
    return b.recency - a.recency
  })
})

const activeCoreSpace = computed(
  () => coreSpaceCards.value.find((c) => c.key === activeCoreSpaceKey.value) || null,
)

type SpaceGridEntry =
  | { key: string; backend: 'tui'; space: Space; tuiIndex: number; recencyMs: number }
  | { key: string; backend: 'core'; card: CoreSpaceCard; recencyMs: number }

const unifiedSpaceGrid = computed<SpaceGridEntry[]>(() => {
  const tuiEntries: SpaceGridEntry[] = spaces.value.map((space, tuiIndex) => ({
    key: `tui:${space.key}`,
    backend: 'tui',
    space,
    tuiIndex,
    recencyMs: spaceRecency(space.panes) * 1000,
  }))
  const coreEntries: SpaceGridEntry[] = coreSpaceCards.value.map((card) => ({
    key: `core:${card.key}`,
    backend: 'core',
    card,
    recencyMs: card.recency,
  }))
  if (manualOrder.value) {
    return [...tuiEntries, ...coreEntries]
  }
  return [...tuiEntries, ...coreEntries].sort((a, b) => b.recencyMs - a.recencyMs)
})

interface CoreBranchGroup {
  key: string
  branch: string
  cwd: string
  cwdLabel?: string
  sessions: CoreSession[]
}

const groupedCoreSessions = computed<CoreBranchGroup[]>(() => {
  const list = activeCoreSpace.value?.sessions
  if (!list) return []
  if (!groupByBranch.value) return [{ key: '', branch: '', cwd: '', sessions: list }]
  const map = new Map<string, CoreBranchGroup>()
  for (const s of list) {
    const branch = s.branch || '(no branch)'
    const cwd = s.cwd || ''
    const key = cwd + '\u0000' + branch
    if (!map.has(key)) map.set(key, { key, branch, cwd, sessions: [] })
    map.get(key)!.sessions.push(s)
  }
  const groups = [...map.values()]
  const cwds = [...new Set(groups.map((g) => g.cwd).filter(Boolean))]
  if (cwds.length > 1) {
    for (const g of groups) {
      if (g.cwd) g.cwdLabel = minCwdSuffix(g.cwd, cwds.filter((c) => c !== g.cwd))
    }
  }
  return groups
})

const coreDialog = ref<
  | { mode: 'create' }
  | {
      mode: 'manage'
      space: {
        instanceId: string
        machineId: string
        spaceId: string
        label: string
        cwd?: string
        sessionCount: number
        index: number
        count: number
        canReorder: boolean
      }
    }
  | null
>(null)

function enterCoreSpace(key: string) {
  activeSpaceRef.value = null
  activeCoreSpaceKey.value = key
}

function openCreateCoreSpace() {
  coreDialog.value = { mode: 'create' }
}

function openCoreSpaceMenu(card: CoreSpaceCard) {
  if (!card.canEdit) return
  const declared = (props.coreSpaces || [])
    .filter(
      (sp) =>
        sp.source === 'herdrem' &&
        (sp.instance_id || 'local') === card.instanceId &&
        (sp.machine_id || 'local') === card.machineId,
    )
    .slice()
    .sort((a, b) => (a.order ?? Number.MAX_SAFE_INTEGER) - (b.order ?? Number.MAX_SAFE_INTEGER))
  const siblingIds = declared.length > 0
    ? declared.map((sp) => sp.id)
    : coreSpaceCards.value
        .filter((c) => c.source === 'herdrem' && c.instanceId === card.instanceId && c.machineId === card.machineId)
        .map((c) => c.spaceId)
  const index = Math.max(0, siblingIds.indexOf(card.spaceId))
  coreDialog.value = {
    mode: 'manage',
    space: {
      instanceId: card.instanceId,
      machineId: card.machineId,
      spaceId: card.spaceId,
      label: card.label,
      cwd: card.cwd || undefined,
      sessionCount: card.sessions.length,
      index,
      count: siblingIds.length,
      canReorder: manualOrder.value,
    },
  }
}

function launchSessionInActiveCoreSpace() {
  const sp = activeCoreSpace.value
  if (!sp) return
  emit('newCoreSession', {
    instanceId: sp.instanceId,
    machineId: sp.machineId,
    spaceId: sp.spaceId || undefined,
    cwd: sp.cwd || undefined,
  })
}

// Group panes by branch within a space
const groupByBranch = ref(safeStorage.getItem('herdrem_group_by_branch') === 'true')
watch(groupByBranch, (v) => {
  safeStorage.setItem('herdrem_group_by_branch', String(v))
})

// Recent activity is the grid default. Herdr's workspace number is the manual
// order, used only when that sort is selected.
const manualOrder = ref(safeStorage.getItem('herdrem_space_sort') === 'manual')
watch(manualOrder, (v) => {
  safeStorage.setItem('herdrem_space_sort', v ? 'manual' : 'recent')
})

interface BranchGroup {
  key: string
  branch: string
  cwd: string
  cwdLabel?: string
  panes: Pane[]
}

const groupedPanes = computed<BranchGroup[]>(() => {
  const panes = activeSpace.value?.panes
  if (!panes) return []
  if (!groupByBranch.value) return [{ key: '', branch: '', cwd: '', panes }]
  // Branch alone is not a group identity: the backend resolves it per-cwd
  // (`git -C <cwd> branch --show-current`), so two panes at different paths
  // that both report "main" are different repos' main. Group by cwd+branch.
  const map = new Map<string, BranchGroup>()
  for (const p of panes) {
    const branch = p.branch || '(no branch)'
    const cwd = p.cwd || ''
    const key = cwd + '\u0000' + branch
    if (!map.has(key)) map.set(key, { key, branch, cwd, panes: [] })
    map.get(key)!.panes.push(p)
  }
  const groups = [...map.values()]
  // A branch name identifies a repo only within one project: in a space with
  // multiple cwds, "main" alone can't say which project it belongs to — even
  // when it is the only "main" group right now. So whenever the space spans
  // more than one cwd, label every group header with the shortest cwd suffix
  // that sets it apart from the space's other paths.
  const cwds = [...new Set(groups.map((g) => g.cwd).filter(Boolean))]
  if (cwds.length > 1) {
    for (const g of groups) {
      if (g.cwd) g.cwdLabel = minCwdSuffix(g.cwd, cwds.filter((c) => c !== g.cwd))
    }
  }
  return groups
})

/** Shortest `/`-joined trailing segments of `cwd` not equal to the same-length
 *  suffix of any path in `others`, prefixed with '…/' when truncated.
 *  Falls back to the full cwd when no shorter suffix distinguishes it. */
function minCwdSuffix(cwd: string, others: string[]): string {
  const segs = cwd.split('/').filter(Boolean)
  const otherSegs = others.map((o) => o.split('/').filter(Boolean))
  for (let n = 1; n <= segs.length; n++) {
    const suffix = segs.slice(-n).join('/')
    // Full-length match still distinguishes: a shorter path's whole name is
    // not the same suffix. Only a truncated suffix gets the '…/' prefix.
    if (otherSegs.every((o) => o.slice(-n).join('/') !== suffix)) return n < segs.length ? '…/' + suffix : cwd
  }
  return cwd
}

function enter(ref: SpaceRef) { activeSpaceRef.value = ref }

const insideEl = ref<HTMLElement | null>(null)

// Bring the open terminal's card into view when landing inside its space.
// Covers both transitions while mounted and mounting directly into a space
// (the desktop list→spaces auto-locate mounts with activeSpace preset).
async function scrollActiveIntoView() {
  if (!props.activePaneId && !props.activeCoreSessionId) return
  await nextTick()
  insideEl.value?.querySelector('.agent-card.active')?.scrollIntoView({ block: 'nearest', inline: 'nearest' })
}
watch([activeSpace, activeCoreSpace], scrollActiveIntoView)
onMounted(scrollActiveIntoView)

function goBack() {
  // Let the parent decide: on desktop split a term may still be open, and the
  // history stack may hold stale entries — App.vue normalizes both.
  emit('back')
}

const { haptic } = useHaptic()
const coreStore = useCoreSessionsStore()

function coreApprovalFor(sessionId: string) {
  if (!props.canCoreApprove) return null
  const ap = coreStore.getApproval(sessionId)
  return ap && ap.options?.length ? ap : null
}

function coreQuickApprove(sessionId: string, optionIndex: number) {
  haptic(18)
  const ap = coreApprovalFor(sessionId)
  if (!ap) return
  coreStore.approveSession(sessionId, ap.prompt_id, optionIndex)
}

function quickApprove(paneId: string, answer: string) {
  haptic(18)
  const pane = props.agents.find((a) => a.pane_id === paneId)
  dispatchRespond(paneId, answer, {
    submit: pane ? paneKind(pane) === 'shell' : undefined,
    promptId: pane?.prompt_id,
  })
}
function qaTone(payload: string, label?: string): 'yes' | 'no' | 'neutral' {
  const s = `${payload} ${label || ''}`.toLowerCase()
  if (/\byes\b|approve|allow|accept|^y\b/.test(s)) return 'yes'
  if (/\bno\b|deny|reject|skip|^n\b/.test(s)) return 'no'
  return 'neutral'
}
function qaShort(label: string): string {
  return (label.split(/[,(]/)[0].trim() || label).slice(0, 14)
}

function markRead(paneId: string) {
  haptic(12)
  ws.send({ type: 'mark_pane_read', pane_id: paneId })
}

function markCoreRead(sessionId: string) {
  haptic(12)
  coreStore.markSessionRead(sessionId)
}

/** Create a shell pane in the current space. Herdr opens it as a tab; the list stays flat. */
function newTab() {
  haptic(12)
  if (!activeSpace.value) return
  emit('newTab', activeSpace.value.id, activeSpace.value.host)
}

const finePointer = ref(false)
const menu = ref<{ mode: 'workspace' | 'pane'; space: Space; pane: Pane | null; index: number; count: number } | null>(null)

function hostRows(host: string): Space[] {
  return spaces.value.filter((s) => s.host === host)
}

function openWorkspaceMenu(space: Space) {
  const rows = hostRows(space.host)
  menu.value = {
    mode: 'workspace',
    space,
    pane: null,
    index: Math.max(0, rows.findIndex((s) => s.key === space.key)),
    count: rows.length,
  }
}

function openActiveMenu() {
  if (activeSpace.value) openWorkspaceMenu(activeSpace.value)
}

function openPaneMenu(pane: Pane) {
  const space = activeSpace.value
  if (!space) return
  const rows = hostRows(space.host)
  menu.value = {
    mode: 'pane',
    space,
    pane,
    index: Math.max(0, rows.findIndex((s) => s.key === space.key)),
    count: rows.length,
  }
}

/** Reorder within one host. herdr's insert_index is that daemon's list, not
 *  the mixed grid, and it is the index before the workspace is removed. */
function sendMove(space: Space, dir: -1 | 1) {
  if (!props.canManage) return
  const rows = hostRows(space.host)
  const from = rows.findIndex((s) => s.key === space.key)
  const to = from + dir
  if (from < 0 || to < 0 || to >= rows.length) return
  ws.send({
    type: 'workspace_move',
    workspace_id: space.id,
    host: space.host,
    insert_index: insertIndex(from, to),
  })
}

function onMenuMove(dir: -1 | 1) {
  if (!menu.value || menu.value.mode !== 'workspace') return
  sendMove(menu.value.space, dir)
  menu.value = null
}

// Command palette asks for a workspace's ⋯ menu (e.g. New worktree) by composite {host, workspace_id}.
watch(
  () => props.menuSpace,
  (req) => {
    if (!req) return
    const wantKey = spaceKey(req)
    const s = spaces.value.find((x) => x.key === wantKey)
    if (s) openWorkspaceMenu(s)
    emit('menu-opened')
  },
  { immediate: true },
)

let dragFrom = -1
function onDragStart(index: number, e: DragEvent) {
  if (!manualOrder.value || !finePointer.value || !props.canManage) {
    e.preventDefault()
    return
  }
  dragFrom = index
  e.dataTransfer?.setData('text/plain', String(index))
  if (e.dataTransfer) e.dataTransfer.effectAllowed = 'move'
}

function onDrop(index: number) {
  const from = dragFrom
  dragFrom = -1
  const source = spaces.value[from]
  const target = spaces.value[index]
  if (!source || !target || source.host !== target.host || source.key === target.key) return
  const rows = hostRows(source.host)
  const fromHost = rows.findIndex((s) => s.key === source.key)
  const toHost = rows.findIndex((s) => s.key === target.key)
  if (fromHost < 0 || toHost < 0 || fromHost === toHost || !props.canManage) return
  ws.send({
    type: 'workspace_move',
    workspace_id: source.id,
    host: source.host,
    insert_index: insertIndex(fromHost, toHost),
  })
}

const PRESS_MS = 450
const PRESS_SLOP = 8
let pressTimer = 0
let pressFrom = -1
let pressX = 0
let pressY = 0
let pressing = false
let dragging = false
let suppressClick = false

function detachPress() {
  const armed = dragging
  pressing = false
  dragging = false
  pressFrom = -1
  window.clearTimeout(pressTimer)
  window.removeEventListener('pointermove', onWindowPointerMove)
  window.removeEventListener('pointerup', onWindowPointerUp)
  window.removeEventListener('pointercancel', cancelPress)
  // A long-press may not be followed by a click. Drop the suppress flag on
  // the next turn so the click that does follow pointerup is ignored, and a
  // later tap still opens the workspace.
  if (armed) window.setTimeout(() => { suppressClick = false }, 0)
}

function cancelPress() {
  detachPress()
}

function onPointerDown(index: number, e: PointerEvent) {
  if (!manualOrder.value || finePointer.value || !props.canManage) return
  if (e.pointerType === 'mouse' && e.button !== 0) return
  const target = e.target as HTMLElement | null
  if (target?.closest('.sc-menu, .pane-menu')) return
  pressFrom = index
  pressX = e.clientX
  pressY = e.clientY
  pressing = true
  dragging = false
  window.addEventListener('pointermove', onWindowPointerMove)
  window.addEventListener('pointerup', onWindowPointerUp)
  window.addEventListener('pointercancel', cancelPress)
  pressTimer = window.setTimeout(() => {
    if (!pressing) return
    dragging = true
    suppressClick = true
    haptic(12)
  }, PRESS_MS)
}

function onWindowPointerMove(e: PointerEvent) {
  if (!pressing || dragging) return
  if (Math.hypot(e.clientX - pressX, e.clientY - pressY) > PRESS_SLOP) cancelPress()
}

function onWindowPointerUp(e: PointerEvent) {
  const from = pressFrom
  const wasDragging = dragging
  detachPress()
  if (!wasDragging) return
  const el = document.elementFromPoint(e.clientX, e.clientY)
  const card = el?.closest('.space-card')
  if (!card) return
  const cards = Array.from(document.querySelectorAll('.space-grid .space-card:not(.core-space-card)'))
  const to = cards.indexOf(card)
  if (to < 0) return
  dragFrom = from
  onDrop(to)
}

function onCardClick(ref: SpaceRef) {
  if (suppressClick) {
    suppressClick = false
    return
  }
  enter(ref)
}

watch(
  () => props.agents,
  (list) => {
    if (!menu.value) return
    const stillVisible = list.some((p) => paneSpaceKey(p) === menu.value!.space.key)
    if (!stillVisible) menu.value = null
  },
)

onMounted(() => {
  finePointer.value = detectFinePointer()
})

onUnmounted(() => {
  detachPress()
})

function detectFinePointer(): boolean {
  if (typeof window.matchMedia !== 'function') return false
  try {
    return window.matchMedia('(pointer: fine)').matches
  } catch {
    return false
  }
}
</script>

<template>
  <!-- inside a space: show its panes (aligned with list view card style) -->
  <div v-if="activeSpace" ref="insideEl" class="space-inside view-enter">
    <div class="space-topbar">
      <button class="space-back" title="Back to all spaces" @click="goBack">‹ all spaces</button>
      <div v-if="props.canCreatePane" class="space-actions">
        <button class="split-btn" title="New session" @click="newTab">+ session</button>
      </div>
    </div>
    <div class="space-title">
      <span class="space-name">{{ activeSpace.label }}</span>
      <button
        v-if="canManage || canWorktree"
        type="button"
        class="sc-menu"
        aria-label="Workspace actions"
        @click.stop="openActiveMenu"
      >⋯</button>
      <span class="space-id mono">{{ activeSpace.id }}</span>
      <span class="space-host mono">{{ activeSpace.host }}</span>
      <button
        class="group-toggle"
        :class="{ on: groupByBranch }"
        :title="groupByBranch ? 'Ungroup by branch' : 'Group by branch'"
        @click="groupByBranch = !groupByBranch"
      >⎇ branch</button>
    </div>
    <div class="agent-list">
      <template v-for="g in groupedPanes" :key="g.key || '_all'">
        <div v-if="groupByBranch && g.branch" class="branch-header">
          <span class="branch-icon">⎇</span>
          <span class="branch-name">{{ g.branch }}</span>
          <span v-if="g.cwdLabel" class="branch-cwd" :title="g.cwd">{{ g.cwdLabel }}</span>
          <span class="branch-count">{{ g.panes.length }}</span>
        </div>
        <SessionCard
          v-for="p in g.panes"
          :key="p.pane_id"
          :item="tuiPaneToCard(p, { hideBranch: groupByBranch, hideWorkspace: true })"
          :active="Boolean(props.activePaneId && p.pane_id === props.activePaneId)"
          :just-done="Boolean(props.justDoneIds?.has(p.pane_id))"
          :now="props.now"
          :aria-label="`Open terminal for ${paneTitle(p)}`"
          @open="emit('openTerminal', p.pane_id)"
        >
          <template #extra>
            <pre v-if="bucket(p.status) === 'blocked' && p.prompt" class="qa-prompt">{{ p.prompt }}</pre>
            <span v-if="bucket(p.status) === 'blocked' && promptChecked(p)" class="qa-checked">Verified</span>
            <p v-if="bucket(p.status) === 'blocked' && approvalNotes[p.pane_id]" class="qa-note" role="status">{{ approvalNotes[p.pane_id] }}</p>
            <div v-if="bucket(p.status) === 'blocked'" class="quick-approve" @click.stop>
              <template v-if="p.options && p.options.length">
                <button
                  v-for="(opt, i) in p.options.slice(0, 3)"
                  :key="opt"
                  class="qa-btn"
                  :class="qaTone(opt, p.option_labels?.[i])"
                  @click="quickApprove(p.pane_id, opt)"
                >{{ qaShort(p.option_labels?.[i] || opt) }}</button>
              </template>
              <template v-else>
                <button class="qa-btn yes" @click="quickApprove(p.pane_id, 'y')">y</button>
                <button class="qa-btn no" @click="quickApprove(p.pane_id, 'n')">n</button>
              </template>
            </div>
          </template>
          <template #right>
            <button
              v-if="canMarkRead(p)"
              class="mark-read"
              aria-label="Mark as read"
              title="Mark as read"
              @click.stop="markRead(p.pane_id)"
            >✓</button>
            <button
              v-else-if="canManage"
              type="button"
              class="pane-menu"
              aria-label="Pane actions"
              @click.stop="openPaneMenu(p)"
            >⋯</button>
          </template>
        </SessionCard>
      </template>
    </div>
  </div>

  <!-- inside a Core space (App read-only, herdrem-managed, or directory group) -->
  <div v-else-if="activeCoreSpace" ref="insideEl" class="space-inside view-enter">
    <div class="space-topbar">
      <button class="space-back" title="Back to all spaces" @click="goBack">‹ all spaces</button>
      <div class="space-actions">
        <button type="button" class="split-btn" title="New Core session" @click="launchSessionInActiveCoreSpace">+ session</button>
      </div>
    </div>
    <div class="space-title">
      <span class="sc-badge mono" :class="activeCoreSpace.source">
        {{ activeCoreSpace.source === 'app' ? 'APP' : 'CORE' }}
      </span>
      <span class="space-name">{{ activeCoreSpace.label }}</span>
      <button
        v-if="activeCoreSpace.canEdit"
        type="button"
        class="sc-menu"
        aria-label="Core space actions"
        @click.stop="openCoreSpaceMenu(activeCoreSpace)"
      >⋯</button>
      <span v-if="activeCoreSpace.origin" class="space-host mono">{{ activeCoreSpace.origin }}</span>
      <span v-else-if="activeCoreSpace.cwd" class="space-id mono" :title="activeCoreSpace.cwd">{{ activeCoreSpace.cwd }}</span>
      <button
        class="group-toggle"
        :class="{ on: groupByBranch }"
        :title="groupByBranch ? 'Ungroup by branch' : 'Group by branch'"
        @click="groupByBranch = !groupByBranch"
      >⎇ branch</button>
    </div>
    <div v-if="activeCoreSpace.sessions.length === 0" class="space-empty" role="status">
      No sessions in this space yet.
    </div>
    <div v-else class="agent-list">
      <template v-for="g in groupedCoreSessions" :key="g.key || '_all'">
        <div v-if="groupByBranch && g.branch" class="branch-header">
          <span class="branch-icon">⎇</span>
          <span class="branch-name">{{ g.branch }}</span>
          <span v-if="g.cwdLabel" class="branch-cwd" :title="g.cwd">{{ g.cwdLabel }}</span>
          <span class="branch-count">{{ g.sessions.length }}</span>
        </div>
        <SessionCard
          v-for="s in g.sessions"
          :key="s.session_id"
          :item="coreSessionToCard(s, { hideSpace: true, hideBranch: groupByBranch })"
          :active="Boolean(props.activeCoreSessionId && s.session_id === props.activeCoreSessionId)"
          :just-done="Boolean(props.justDoneIds?.has(s.session_id))"
          :now="props.now"
          :aria-label="`Open Core session ${coreSessionTitle(s)}`"
          @open="emit('openCore', s.session_id)"
        >
          <template #extra>
            <p v-if="s.agent_state === 'blocked' && s.raw_status?.msg" class="qa-note">{{ s.raw_status.msg }}</p>
            <template v-if="s.terminal_state !== 'finished' && s.agent_state === 'blocked' && coreApprovalFor(s.session_id)">
              <span class="qa-checked">Verified</span>
              <p v-if="coreStore.approvalNote(s.session_id)" class="qa-note" role="status">{{ coreStore.approvalNote(s.session_id) }}</p>
              <div class="quick-approve" @click.stop>
                <button
                  v-for="opt in coreApprovalFor(s.session_id)!.options.slice(0, 3)"
                  :key="opt.index"
                  type="button"
                  class="qa-btn"
                  :class="opt.tone === 'yes' || opt.tone === 'no' ? opt.tone : 'neutral'"
                  :disabled="coreStore.isApproving(s.session_id)"
                  :title="opt.full || opt.label"
                  @click="coreQuickApprove(s.session_id, opt.index)"
                >{{ qaShort(opt.label) }}</button>
              </div>
            </template>
          </template>
          <template #right>
            <button
              v-if="canMarkCoreSessionRead(s, Boolean(props.canCoreMarkRead))"
              class="mark-read"
              aria-label="Mark as read"
              title="Mark as read"
              @click.stop="markCoreRead(s.session_id)"
            >✓</button>
            <button
              v-else
              type="button"
              class="pane-menu"
              aria-label="More actions"
              title="More actions"
              @click.stop="emit('openCoreCtx', s, $event)"
            >⋯</button>
          </template>
        </SessionCard>
      </template>
    </div>
  </div>

  <!-- spaces grid -->
  <div v-else class="space-board view-enter">
    <div class="space-sort" role="group" aria-label="Space order">
      <button
        v-if="canManageCoreSpaces"
        type="button"
        class="group-toggle new-space-btn"
        title="Create a new Core space"
        @click="openCreateCoreSpace"
      >+ Space</button>
      <button
        type="button"
        class="group-toggle"
        :class="{ on: !manualOrder }"
        :aria-pressed="!manualOrder"
        title="Most recently active first"
        @click="manualOrder = false"
      >Recent</button>
      <button
        type="button"
        class="group-toggle"
        :class="{ on: manualOrder }"
        :aria-pressed="manualOrder"
        title="Manual workspace order"
        @click="manualOrder = true"
      >Manual</button>
    </div>
    <div v-if="props.uncommittedNotice && unifiedSpaceGrid.length > 0" class="space-notice" role="status">
      {{ props.uncommittedNotice }}
    </div>
    <div class="space-grid">
    <template v-for="entry in unifiedSpaceGrid" :key="entry.key">
    <article
      v-if="entry.backend === 'tui'"
      class="space-card"
      :class="entry.space.status"
      :draggable="manualOrder && finePointer && !!canManage"
      @dragstart="onDragStart(entry.tuiIndex, $event)"
      @dragover.prevent
      @drop.prevent="onDrop(entry.tuiIndex)"
      @pointerdown="onPointerDown(entry.tuiIndex, $event)"
    >
      <button type="button" class="sc-open" draggable="false" @click="onCardClick(entry.space.ref)">
        <div class="sc-bar" aria-hidden="true"></div>
        <div class="sc-top">
          <span class="sc-label">{{ entry.space.label }}</span>
          <span class="sc-status mono" :class="entry.space.status">{{ entry.space.status }}</span>
        </div>
        <div class="sc-id-host mono">
          <span class="sc-id">{{ entry.space.id }}</span>
          <span class="sc-host">{{ entry.space.host }}</span>
        </div>
        <div class="sc-counts">
          <span class="sc-count-item"><span class="sc-n">{{ entry.space.panes.length }}</span> panes</span>
          <span class="sc-count-sep">·</span>
          <span class="sc-count-item"><span class="sc-n agents">{{ entry.space.agentCount }}</span> agents</span>
          <span class="sc-count-sep">·</span>
          <span class="sc-count-item"><span class="sc-n shells">{{ entry.space.shellCount }}</span> shells</span>
        </div>
      </button>
      <button
        v-if="canManage || canWorktree"
        type="button"
        class="sc-menu"
        draggable="false"
        aria-label="Workspace actions"
        @click.stop="openWorkspaceMenu(entry.space)"
        @pointerdown.stop
        @dragstart.stop.prevent
      >⋯</button>
    </article>
    <article
      v-else
      class="space-card core-space-card"
      :class="entry.card.status"
      :data-core-space-id="entry.card.spaceId || undefined"
      :data-space-source="entry.card.source"
    >
      <button type="button" class="sc-open" draggable="false" @click="enterCoreSpace(entry.card.key)">
        <div class="sc-bar" aria-hidden="true"></div>
        <div class="sc-top">
          <span class="sc-label-wrap">
            <span class="sc-badge mono" :class="entry.card.source">{{ entry.card.source === 'app' ? 'APP' : 'CORE' }}</span>
            <span class="sc-label">{{ entry.card.label }}</span>
          </span>
          <span class="sc-status mono" :class="entry.card.status">{{ entry.card.status }}</span>
        </div>
        <div class="sc-id-host mono">
          <span class="sc-id" :title="entry.card.cwd || entry.card.spaceId">{{ entry.card.source === 'dir' ? 'directory' : entry.card.spaceId }}</span>
          <span class="sc-host">{{ entry.card.origin || entry.card.machineId }}</span>
        </div>
        <div class="sc-counts">
          <span class="sc-count-item"><span class="sc-n">{{ entry.card.sessions.length }}</span> panes</span>
          <span class="sc-count-sep">·</span>
          <span class="sc-count-item"><span class="sc-n agents">{{ entry.card.agentCount }}</span> agents</span>
          <span class="sc-count-sep">·</span>
          <span class="sc-count-item"><span class="sc-n shells">{{ entry.card.shellCount }}</span> shells</span>
        </div>
      </button>
      <button
        v-if="entry.card.canEdit"
        type="button"
        class="sc-menu"
        draggable="false"
        aria-label="Core space actions"
        @click.stop="openCoreSpaceMenu(entry.card)"
      >⋯</button>
    </article>
    </template>
    <div v-if="unifiedSpaceGrid.length === 0" class="space-empty" role="status">
      {{ props.uncommittedEmptyMessage || 'No spaces yet.' }}
    </div>
    </div>
  </div>

  <CoreSpaceDialog
    v-if="coreDialog"
    :mode="coreDialog.mode"
    :space="coreDialog.mode === 'manage' ? coreDialog.space : null"
    @close="coreDialog = null"
    @new-session="emit('newCoreSession', $event)"
  />

  <SessionMenu
    v-if="menu"
    :space-id="menu.space.id"
    :label="menu.space.label"
    :host="menu.space.host"
    :linked="menu.space.linked"
    :pane="menu.pane"
    :mode="menu.mode"
    :index="menu.index"
    :count="menu.count"
    :can-manage="!!canManage"
    :can-reorder="manualOrder"
    :can-worktree="!!canWorktree"
    @close="menu = null"
    @move="onMenuMove"
  />
</template>

<style scoped>
.mono { font-family: var(--font-mono); }

.space-topbar {
  display: flex; align-items: center; justify-content: space-between;
  gap: 10px; margin-bottom: 12px;
}
.space-notice {
  margin-bottom: 10px;
  padding: 7px 10px;
  font-size: var(--text-xs);
  color: var(--muted);
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
}
.space-back {
  font-family: var(--font-mono); font-size: var(--text-xs); color: var(--blue);
  background: var(--blue-soft); border: var(--ui-bw, 1px) solid var(--blue-border, rgba(96,165,250,.4)); border-radius: var(--radius);
  padding: 5px 11px;
}
.space-back:hover { filter: brightness(1.15); }
.space-title { display: flex; align-items: baseline; gap: 10px; margin-bottom: 14px; flex-wrap: wrap; }
.space-name { font-size: var(--text-lg); font-weight: 700; color: var(--text); }
.space-id { font-size: var(--text-2xs); color: var(--faint); }
.space-host { font-size: var(--text-2xs); color: var(--faint); text-transform: uppercase; letter-spacing: 0.1em; }

/* Group-by-branch toggle */
.group-toggle {
  font-family: var(--font-mono); font-size: var(--text-2xs); font-weight: 600;
  color: var(--muted); background: var(--surface);
  border: var(--ui-bw, 1px) solid var(--border); border-radius: 999px;
  padding: 3px 10px; cursor: pointer; margin-left: auto;
  transition: color 0.15s, background 0.15s, border-color 0.15s;
}
.group-toggle:hover { color: var(--text); border-color: var(--border-strong); }
.group-toggle.on { color: var(--blue); border-color: var(--blue-border, rgba(96,165,250,.5)); background: var(--blue-soft); }

/* Split buttons in space title bar */
.space-actions { display: flex; gap: 4px; }
.split-btn {
  font-family: var(--font-mono); font-size: var(--text-2xs); font-weight: 600;
  color: var(--muted); background: var(--surface);
  border: var(--ui-bw, 1px) solid var(--border); border-radius: var(--radius);
  padding: 3px 10px; cursor: pointer;
  transition: color 0.15s, background 0.15s, border-color 0.15s;
}
.split-btn:hover { color: var(--blue); border-color: var(--blue-border, rgba(96,165,250,.5)); background: var(--blue-soft); }

/* Branch group header */
.branch-header {
  display: flex; align-items: center; gap: 6px;
  padding: 10px 4px 4px;
  font-family: var(--font-mono); font-size: var(--text-2xs);
  color: var(--blue);
}
.branch-header .branch-icon { opacity: 0.7; }
.branch-header .branch-name { font-weight: 700; }
.branch-header .branch-cwd {
  color: var(--faint); font-weight: 400;
  min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
}
.branch-header .branch-count {
  color: var(--faint); font-weight: 400;
  background: var(--surface); border: 1px solid var(--border);
  border-radius: 999px; padding: 1px 7px; font-size: 9px;
}

/* Pane list inside a space — cards rendered by SessionCard.vue */
.agent-list { display: flex; flex-direction: column; gap: 7px; }
.quick-approve { display: flex; gap: 5px; margin-top: 7px; flex-wrap: wrap; }
.quick-approve .qa-btn {
  font-family: var(--font-mono); font-size: 9px; font-weight: 600;
  padding: 4px 9px; border-radius: var(--radius);
  border: var(--ui-bw, 1px) solid var(--border-strong); background: var(--surface-2);
  color: var(--text-dim); cursor: pointer;
  transition: filter 0.12s, transform 0.12s;
}
.quick-approve .qa-btn:active { transform: scale(0.92); }
.quick-approve .qa-btn.yes { color: var(--green); border-color: var(--green-border, rgba(52,211,153,.5)); background: var(--green-soft); }
.quick-approve .qa-btn.no { color: var(--red); border-color: var(--red-border, rgba(248,113,113,.5)); background: var(--red-soft); }
.quick-approve .qa-btn.neutral { color: var(--text-dim); border-color: var(--border-strong); background: var(--surface-2); }
.quick-approve .qa-btn:hover { filter: brightness(1.25); }

/* Spaces grid cards */
.space-board { display: flex; flex-direction: column; gap: 10px; }
.space-sort { display: flex; justify-content: flex-end; gap: 6px; }
.space-sort .group-toggle { margin-left: 0; }
.space-grid { display: grid; grid-template-columns: repeat(auto-fill, minmax(180px, 1fr)); gap: 10px; }
.space-card {
  position: relative; overflow: hidden;
  display: block;
  background: var(--surface); border: 1px solid var(--border); border-radius: var(--radius-lg);
  color: var(--text);
  transition: transform 0.15s, border-color 0.15s, background 0.15s;
}
.space-card:hover { transform: translateY(-2px); border-color: var(--border-strong); background: var(--surface-2); }
.sc-open {
  position: relative; display: flex; flex-direction: column; gap: 6px;
  width: 100%; margin: 0; padding: 14px 36px 14px 14px;
  border: 0; background: transparent; color: inherit; font: inherit;
  text-align: left; cursor: pointer;
}
.sc-bar { position: absolute; left: 0; top: 0; bottom: 0; width: 3px; background: var(--faint); }
.space-card.blocked .sc-bar { background: var(--red); }
.space-card.working .sc-bar { background: var(--orange); }
.space-card.done .sc-bar { background: var(--green); }
.sc-top { display: flex; align-items: center; justify-content: space-between; gap: 8px; }
.sc-menu {
  font: inherit; border: 0; background: transparent; color: var(--muted);
  cursor: pointer; padding: 0 4px; line-height: 1; flex-shrink: 0;
}
.pane-menu {
  width: 30px; height: 30px;
  display: grid; place-items: center;
  flex-shrink: 0;
  color: var(--faint); background: transparent;
  border: 0; border-radius: var(--radius);
  font-size: var(--text-lg); line-height: 1; cursor: pointer;
}
.space-card > .sc-menu {
  position: absolute; top: 12px; right: 8px; z-index: 1;
}
.sc-menu:hover { color: var(--text); }
.pane-menu:hover { color: var(--text); background: var(--surface-3); }
.sc-open:focus-visible { outline: 2px solid var(--blue); outline-offset: -2px; }
.sc-label-wrap { display: inline-flex; align-items: center; gap: 6px; min-width: 0; }
.sc-badge {
  flex-shrink: 0;
  font-size: 9px;
  font-weight: 700;
  letter-spacing: 0.05em;
  padding: 0 4px;
  line-height: 1.55;
  border-radius: 3px;
  background: var(--blue-soft, rgba(96, 165, 250, 0.16));
  color: var(--blue);
  border: 1px solid var(--blue-border, rgba(96, 165, 250, 0.35));
}
.sc-badge.app {
  background: var(--surface-2);
  color: var(--syn-keyword, #c586c0);
  border-color: var(--border-strong);
}
.new-space-btn { margin-right: auto; }
.sc-label { font-weight: 700; font-size: var(--text-md); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.sc-status { font-size: var(--text-2xs); text-transform: uppercase; letter-spacing: 0.08em; color: var(--muted); flex-shrink: 0; }
.space-card.blocked .sc-status { color: var(--red); }
.space-card.working .sc-status { color: var(--orange); }
.space-card.done .sc-status { color: var(--green); }
.sc-id-host {
  display: flex; align-items: baseline; justify-content: space-between; gap: 8px;
  font-size: var(--text-2xs); color: var(--faint);
}
.sc-id-host .sc-id { white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.sc-id-host .sc-host { text-transform: uppercase; letter-spacing: 0.08em; flex-shrink: 0; }
.sc-counts { display: flex; align-items: center; gap: 5px; font-size: var(--text-2xs); color: var(--muted); }
.sc-count-item { display: inline-flex; align-items: baseline; gap: 3px; }
.sc-n { font-weight: 700; font-variant-numeric: tabular-nums; color: var(--text-dim); }
.sc-n.agents { color: var(--green); }
.sc-n.shells { color: var(--muted); }
.sc-count-sep { color: var(--faint); }
.space-empty { grid-column: 1 / -1; text-align: center; color: var(--faint); padding: 40px; }
</style>
