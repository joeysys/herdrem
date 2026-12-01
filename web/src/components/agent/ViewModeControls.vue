<script setup lang="ts">
defineProps<{
  mode: 'list' | 'spaces'
}>()
const emit = defineEmits<{
  change: [mode: 'list' | 'spaces']
  manageTodos: []
}>()
</script>

<template>
  <div class="vm-toggle" role="group" aria-label="View and Todo controls">
    <button
      class="todo-manager-trigger"
      type="button"
      aria-label="Manage todos"
      title="Todo manager"
      @click.stop="emit('manageTodos')"
    >
      <span class="vm-glyph" aria-hidden="true">☑</span>
    </button>
    <button
      :class="{ on: mode === 'list' }"
      type="button"
      aria-label="List view"
      title="List view"
      @click="emit('change', 'list')"
    >
      <span class="vm-glyph" aria-hidden="true">☰</span>
    </button>
    <button
      :class="{ on: mode === 'spaces' }"
      type="button"
      aria-label="Spaces view"
      title="Spaces view"
      @click="emit('change', 'spaces')"
    >
      <span class="vm-glyph" aria-hidden="true">⊞</span>
    </button>
  </div>
</template>

<style scoped>
.vm-toggle {
  display: flex;
  gap: 4px;
}
.vm-toggle button {
  width: 30px;
  height: 30px;
  display: grid;
  place-items: center;
  color: var(--muted);
  background: var(--surface);
  border: var(--ui-bw, 1px) solid var(--border);
  border-radius: var(--radius);
  font-size: var(--text-sm);
}
.vm-toggle button.on {
  color: var(--blue);
  border-color: var(--blue-border, rgba(96, 165, 250, 0.5));
  background: var(--blue-soft);
}
/* Layout and default visual state come from .vm-toggle button. */
.todo-manager-trigger:hover {
  color: var(--green);
  border-color: var(--green-border, rgba(52, 211, 153, 0.5));
}

/* Mobile: strict positional invariance across list/spaces — every control is
   exactly the same 30px square, so switching views changes only the icons,
   never the geometry. */
@media (max-width: 899px) {
  .vm-toggle button {
    width: 30px;
    min-width: 30px;
    padding: 0;
    position: relative;
    gap: 0;
  }
}
</style>
