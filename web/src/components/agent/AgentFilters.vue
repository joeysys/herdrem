<script setup lang="ts">
import { computed, ref } from 'vue'
import { useAgentsStore } from '../../stores/connection'

const props = defineProps<{
  coreCounts?: { blocked: number; working: number; done: number }
  extraAgentTypes?: string[]
}>()

const agents = useAgentsStore()
const touchedUnavailable = ref(false)

const allAgentTypes = computed(() => {
  const set = new Set<string>(agents.agentTypes)
  for (const name of props.extraAgentTypes || []) {
    if (name) set.add(name)
  }
  return [...set].sort((x, y) => x.localeCompare(y))
})

const KINDS = [
  { v: 'all', label: 'all' },
  { v: 'agent', label: 'agents' },
  { v: 'shell', label: 'shells' },
] as const

const STATUSES = [
  { v: 'blocked', label: 'blocked', cls: 'blocked' },
  { v: 'working', label: 'working', cls: 'working' },
  { v: 'done', label: 'done', cls: 'done' },
  { v: 'uncommitted', label: 'changed', cls: 'uncommitted' },
] as const

const uncommittedSelected = computed(() => agents.statusFilter.has('uncommitted'))
const uncommittedDisabled = computed(
  () => !uncommittedSelected.value && !agents.uncommittedSummary.canEnable,
)

const uncommittedAriaLabel = computed(() => {
  const s = agents.uncommittedSummary
  if (s.mode === 'exact') {
    return `Workspaces with uncommitted changes: ${s.count}`
  }
  if (s.mode === 'partial') {
    return `Workspaces with uncommitted changes: at least ${s.count}, some hosts or workspaces unavailable`
  }
  return 'Workspaces with uncommitted changes: status unavailable'
})

const uncommittedReason = computed(() => {
  const s = agents.uncommittedSummary
  if (s.mode === 'unavailable') {
    return uncommittedSelected.value
      ? 'Git status temporarily unavailable. Activate changed again to clear the filter.'
      : 'Git status is currently unavailable for this relay or waiting for a snapshot.'
  }
  if (s.mode === 'partial') {
    return `At least ${s.count} workspace(s) have uncommitted changes; some host or workspace status is unavailable.`
  }
  return ''
})

function statValue(v: (typeof STATUSES)[number]['v']): string | number {
  if (v === 'uncommitted') return agents.uncommittedSummary.display
  return (agents.counts[v] || 0) + (props.coreCounts?.[v] || 0)
}

function statAriaLabel(s: (typeof STATUSES)[number]): string {
  if (s.v === 'uncommitted') return uncommittedAriaLabel.value
  return `Filter by ${s.label}: ${(agents.counts[s.v] || 0) + (props.coreCounts?.[s.v] || 0)}`
}

function onStatClick(v: (typeof STATUSES)[number]['v']) {
  if (v === 'uncommitted' && uncommittedDisabled.value) {
    touchedUnavailable.value = true
    return
  }
  touchedUnavailable.value = false
  agents.toggleStatusFilter(v)
}
</script>

<template>
  <div class="filters">
    <!-- Status stats row (above search) — multi-select -->
    <div class="stats" role="group" aria-label="Status filter">
      <button
        v-for="s in STATUSES"
        :key="s.v"
        type="button"
        class="stat"
        :class="[s.cls, { on: agents.statusFilter.has(s.v), unavailable: s.v === 'uncommitted' && uncommittedDisabled }]"
        :title="s.v === 'uncommitted' ? uncommittedAriaLabel : `Filter by ${s.label}`"
        :aria-label="statAriaLabel(s)"
        :aria-pressed="agents.statusFilter.has(s.v)"
        :aria-disabled="s.v === 'uncommitted' && uncommittedDisabled ? 'true' : undefined"
        :aria-describedby="s.v === 'uncommitted' && uncommittedReason ? 'uncommitted-filter-desc' : undefined"
        @click="onStatClick(s.v)"
      >
        <span class="n">{{ statValue(s.v) }}</span>
        <span class="l">{{ s.label }}</span>
      </button>
    </div>

    <p
      v-if="uncommittedReason"
      id="uncommitted-filter-desc"
      :class="touchedUnavailable ? 'uncommitted-hint' : 'sr-only'"
      role="status"
    >
      {{ uncommittedReason }}
    </p>

    <!-- Search input -->
    <div class="search-row">
      <div class="search-box">
        <span class="search-glyph" aria-hidden="true">⌕</span>
        <input
          v-model="agents.search"
          class="search-input"
          type="search"
          placeholder="filter by project, agent, host…"
          aria-label="Filter agents"
        />
        <button v-if="agents.search" class="clear" aria-label="Clear search" title="Clear" @click="agents.search = ''">×</button>
      </div>
    </div>

    <!-- Kind chips + type select (below search) — unified across all backends -->
    <div class="chip-rows">
      <div class="chip-row" role="group" aria-label="Kind filter">
        <button
          v-for="k in KINDS" :key="k.v"
          type="button"
          class="chip" :class="{ on: agents.kindFilter === k.v }"
          @click="agents.kindFilter = k.v"
        >{{ k.label }}</button>

        <select
          v-model="agents.typeFilter"
          class="type-select"
          aria-label="Agent type filter"
        >
          <option value="all">all types</option>
          <option v-for="t in allAgentTypes" :key="t" :value="t">{{ t }}</option>
        </select>
      </div>
    </div>
  </div>
</template>

<style scoped>
.filters { padding: 12px 18px 0; flex-shrink: 0; }

/* Stats row — colored status filter buttons */
.stats {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: 6px;
  margin-bottom: 9px;
}
.stat {
  min-width: 0;
  display: flex; flex-direction: column; align-items: center; justify-content: center;
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  padding: 8px 4px;
  cursor: pointer;
  transition: border-color 0.15s, background 0.15s, box-shadow 0.15s;
}
.stat:hover { border-color: var(--border-strong); }
.stat.unavailable { cursor: not-allowed; opacity: 0.72; }
.stat .n {
  font-size: var(--text-lg);
  font-weight: 700;
  font-variant-numeric: tabular-nums;
  line-height: 1;
}
.stat .l {
  max-width: 100%;
  font-size: var(--text-2xs);
  font-weight: 600;
  color: var(--muted);
  margin-top: 3px;
  text-transform: uppercase;
  letter-spacing: 0.04em;
  line-height: 1.15;
  text-align: center;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
@media (max-width: 400px) {
  .filters { padding: 10px 12px 0; }
  .stats { gap: 4px; }
  .stat { padding: 7px 2px; }
  .stat .l { letter-spacing: 0.01em; }
}
/* Status colors */
.stat.blocked .n { color: var(--red); }
.stat.working .n { color: var(--orange); }
.stat.done .n { color: var(--green); }
.stat.uncommitted .n { color: var(--blue); }
.stat.uncommitted.unavailable .n { color: var(--muted); }
/* Active state — the heavier outline is an inset shadow, not a wider border,
   so selecting a filter never changes the button's box (no layout shift). */
.stat.blocked.on { border-color: var(--red); background: var(--red-soft); box-shadow: inset 0 0 0 1px var(--red); }
.stat.working.on { border-color: var(--orange); background: var(--orange-soft); box-shadow: inset 0 0 0 1px var(--orange); }
.stat.done.on { border-color: var(--green); background: var(--green-soft); box-shadow: inset 0 0 0 1px var(--green); }
.stat.uncommitted.on { border-color: var(--blue); background: var(--blue-soft); box-shadow: inset 0 0 0 1px var(--blue); }

.uncommitted-hint {
  margin: -3px 0 8px;
  font-size: var(--text-2xs);
  color: var(--muted);
  line-height: 1.35;
}
.sr-only {
  position: absolute;
  width: 1px;
  height: 1px;
  padding: 0;
  margin: -1px;
  overflow: hidden;
  clip: rect(0, 0, 0, 0);
  white-space: nowrap;
  border: 0;
}

/* Search */
.search-row { margin-bottom: 9px; }
.search-box {
  display: flex;
  align-items: center;
  gap: 8px;
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  padding: 7px 11px;
  transition: border-color 0.2s, box-shadow 0.2s;
}
.search-box:focus-within {
  border-color: var(--blue-border, rgba(96, 165, 250, 0.5));
  box-shadow: 0 0 0 3px rgba(96, 165, 250, 0.1);
}
.search-glyph { color: var(--faint); font-size: var(--text-md); }
.search-input {
  flex: 1; min-width: 0;
  background: transparent; border: none; outline: none;
  color: var(--text);
  font-family: var(--font-display);
  font-size: var(--text-sm);
}
.search-input::-webkit-search-cancel-button { -webkit-appearance: none; appearance: none; }
.search-input::placeholder { color: var(--faint); }
.clear {
  color: var(--muted); background: var(--surface-2);
  border: 1px solid var(--border); border-radius: 50%;
  width: 20px; height: 20px; line-height: 1; font-size: 14px;
  display: grid; place-items: center;
}
.clear:hover { color: var(--text); }

/* Kind chips */
.chip-rows { display: flex; flex-direction: column; gap: 7px; padding-bottom: 10px; }
.chip-row { display: flex; align-items: center; gap: 6px; flex-wrap: wrap; }
.chip {
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  text-transform: uppercase;
  letter-spacing: 0.08em;
  color: var(--muted);
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: 999px;
  padding: 4px 11px;
  transition: color 0.15s, background 0.15s, border-color 0.15s;
}
.chip:hover { color: var(--text); border-color: var(--border-strong); }
.chip.on { color: var(--bg); background: var(--text-dim); border-color: var(--text-dim); font-weight: 700; }

.type-select {
  margin-left: auto;
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  color: var(--muted);
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  padding: 4px 8px;
  max-width: 140px;
}
.type-select:focus { outline: none; border-color: var(--blue-border, rgba(96,165,250,.5)); }
</style>
