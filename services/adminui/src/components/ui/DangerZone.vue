<script setup lang="ts">
/**
 * A separate, red-bordered place for the actions that cannot be taken back.
 *
 * Dangerous actions live here, away from the everyday buttons (GitHub's
 * repository settings are the model), each on its own row with what it does and
 * the button that does it. The button opens a confirmation; this component only
 * draws the zone. Red is for danger and for nothing else, which is why the border
 * is the only place the zone uses it.
 *
 * A page that has no such action must not render this at all: an empty "Danger
 * zone" is noise that teaches people to ignore the real one.
 */

withDefaults(defineProps<{ title?: string }>(), { title: 'Danger zone' })
</script>

<template>
  <section class="danger-zone" aria-labelledby="danger-zone-title" data-testid="danger-zone">
    <h2 id="danger-zone-title" class="danger-zone__title">{{ title }}</h2>
    <div class="danger-zone__body">
      <slot />
    </div>
  </section>
</template>

<style scoped>
.danger-zone {
  background: var(--ds-surface);
  border: 1px solid var(--ds-danger);
  border-radius: var(--ds-radius-lg);
  overflow: hidden;
}

.danger-zone__title {
  background: var(--ds-danger-soft);
  border-bottom: 1px solid var(--ds-danger);
  color: var(--ds-danger);
  font-size: var(--ds-font-size-md);
  margin: 0;
  padding: var(--ds-space-3) var(--ds-space-4);
}

.danger-zone__body {
  display: grid;
}

/* Each action is a row: what it does on the left, its button on the right. */
.danger-zone__body > :deep(*) {
  align-items: center;
  border-top: 1px solid var(--ds-border);
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3);
  justify-content: space-between;
  padding: var(--ds-space-3) var(--ds-space-4);
}

.danger-zone__body > :deep(*:first-child) {
  border-top: 0;
}
</style>
