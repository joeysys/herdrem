<script setup lang="ts">
import { computed } from 'vue'
import { relTime } from '../../stores/connection'
import type { SessionCardItem } from '../../utils/sessionCard'
import AgentIcon from './AgentIcon.vue'

const props = withDefaults(
  defineProps<{
    item: SessionCardItem
    active?: boolean
    justDone?: boolean
    now?: number
    ariaLabel?: string
    /** Enable Space key activation in addition to Enter */
    spaceActivates?: boolean
  }>(),
  {
    active: false,
    justDone: false,
    spaceActivates: true,
  },
)

const emit = defineEmits<{
  open: []
}>()

const relTimeStr = computed(() =>
  props.item.lastActive ? relTime(props.item.lastActive, props.now) : '',
)

const computedAriaLabel = computed(
  () => props.ariaLabel || `Open ${props.item.backendLabel} session ${props.item.title}`,
)

const statusToneClass = computed(() =>
  props.item.kind === 'shell' && props.item.tone !== 'finished' ? 'shell-prog' : props.item.tone,
)

function onSpaceKey(e: KeyboardEvent) {
  if (!props.spaceActivates) return
  e.preventDefault()
  emit('open')
}
</script>

<template>
  <article
    class="agent-card session-card"
    :class="[
      item.tone,
      {
        'core-card': item.backend === 'core',
        'just-done': justDone,
        active,
      },
    ]"
    role="button"
    tabindex="0"
    :data-pane-id="item.backend === 'tui' ? item.id : undefined"
    :data-session-id="item.backend !== 'tui' ? item.id : undefined"
    :data-core-session-id="item.backend === 'core' ? item.id : undefined"
    :data-backend="item.backend"
    :aria-current="active ? 'true' : undefined"
    :aria-label="computedAriaLabel"
    @click="emit('open')"
    @keydown.enter.self="emit('open')"
    @keydown.space.self="onSpaceKey"
  >
    <AgentIcon class="card-icon" :kind="item.kind" :agent="item.agentName" :size="24" />
    <div class="body">
      <!-- Line 1: Primary title + always-visible Pane ID -->
      <div class="card-row-title">
        <div class="name" :title="item.title">{{ item.title }}</div>
        <span class="pane-id" :title="item.paneId">{{ item.paneId }}</span>
      </div>

      <!-- Line 2: Backend badge + Agent/Shell kind + Status/program -->
      <div class="meta card-row-identity">
        <span class="backend-tag" :class="item.backend">{{ item.backendLabel }}</span>
        <span class="kind-tag" :class="item.kind">{{ item.kindLabel }}</span>
        <span v-if="item.statusLabel" class="card-status" :class="statusToneClass">{{ item.statusLabel }}</span>
      </div>

      <!-- Line 3: Workspace / Project (no ellipsis) + Branch (ellipsizable) + Host -->
      <div class="meta card-row-context">
        <span v-if="item.location" class="ws-label" :title="item.location">{{ item.location }}</span>
        <span v-if="item.branch" class="branch" :title="item.branch">⎇ {{ item.branch }}</span>
        <span v-if="item.host" class="host" :title="item.host">{{ item.host }}</span>
        <span v-if="!item.location && !item.branch && !item.host" class="ws-label muted-loc">local</span>
      </div>

      <slot name="extra" />
    </div>

    <div v-if="$slots.right || relTimeStr" class="card-right">
      <span v-if="relTimeStr" class="last-active">{{ relTimeStr }}</span>
      <slot name="right" />
    </div>
  </article>
</template>

<style scoped>
.session-card {
  align-items: center;
  padding: 11px 14px 11px 16px;
}
.card-row-title {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  min-width: 0;
}
.card-row-title .name {
  flex: 1;
  min-width: 0;
}
.card-row-title .pane-id {
  flex-shrink: 0;
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  font-weight: 600;
  color: var(--text-dim);
  background: var(--surface-2);
  border: 1px solid var(--border);
  border-radius: 4px;
  padding: 0 5px;
  line-height: 1.55;
  white-space: nowrap;
}

.card-row-identity {
  gap: 6px;
  margin-top: 4px;
}
.card-row-context {
  gap: 7px;
  margin-top: 3px;
}

.backend-tag {
  flex-shrink: 0;
  font-family: var(--font-mono);
  font-size: 9px;
  font-weight: 700;
  letter-spacing: 0.05em;
  padding: 0 4px;
  line-height: 1.55;
  border-radius: 3px;
  background: var(--surface-2);
  color: var(--muted);
  border: 1px solid var(--border);
}
.backend-tag.core {
  background: var(--blue-soft, rgba(96, 165, 250, 0.16));
  color: var(--blue);
  border-color: var(--blue-border, rgba(96, 165, 250, 0.35));
}

.kind-tag {
  flex-shrink: 0;
  font-weight: 600;
}
.kind-tag.shell {
  color: var(--muted);
}
.kind-tag.agent {
  color: var(--syn-keyword, #c586c0);
}

.card-status {
  flex-shrink: 0;
  color: var(--muted);
}
.card-status.shell-prog {
  color: var(--muted);
  min-width: 0;
  flex-shrink: 1;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.card-status:not(.shell-prog) {
  font-weight: 600;
  line-height: 1.4;
  padding: 0 6px;
  border-radius: 999px;
  border: 1px solid var(--border);
  background: var(--surface-2);
  color: var(--muted);
}
.card-status.working {
  color: var(--orange);
  background: var(--orange-soft);
  border-color: var(--orange-border, rgba(251, 146, 60, 0.35));
}
.card-status.blocked,
.card-status.error {
  color: var(--red);
  background: var(--red-soft);
  border-color: var(--red-border, rgba(248, 113, 113, 0.35));
}
.card-status.done {
  color: var(--green);
  background: var(--green-soft);
  border-color: var(--green-border, rgba(52, 211, 153, 0.35));
}
.card-status.recovered {
  color: var(--blue);
  background: var(--blue-soft);
  border-color: var(--blue-border, rgba(96, 165, 250, 0.35));
}

.ws-label {
  flex-shrink: 0;
  color: var(--text-dim);
  font-weight: 600;
  white-space: nowrap;
}
.ws-label.muted-loc {
  color: var(--faint);
  font-weight: 400;
}
.branch {
  flex: 0 1 auto;
  min-width: 0;
  color: var(--blue);
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.host {
  flex-shrink: 0;
  color: var(--amber);
  white-space: nowrap;
}

.card-right {
  display: flex;
  flex-direction: column;
  align-items: flex-end;
  gap: 4px;
  flex-shrink: 0;
}
.last-active {
  color: var(--faint);
  font-size: var(--text-2xs);
  font-family: var(--font-mono);
}
</style>
