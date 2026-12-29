<script setup lang="ts">
/**
 * "The answer has not arrived yet."
 *
 * One loading block for every view, so a list, a table and a detail page wait the
 * same way. It says what is being waited for and nothing about what the answer
 * might hold: no row counts, no placeholder names, no skeleton shaped like the
 * data, because a person who turns out not to be allowed to see it must not have
 * been shown its outline first.
 *
 * Plain CSS rather than an Ionic spinner so it renders anywhere, including the
 * 403 path that never mounts Ionic content, and in a unit test.
 */

withDefaults(defineProps<{ label?: string }>(), { label: 'Loading...' })
</script>

<template>
  <div class="loading" role="status" aria-live="polite" data-testid="state-loading">
    <span class="loading__dots" aria-hidden="true">
      <span class="loading__dot" />
      <span class="loading__dot" />
      <span class="loading__dot" />
    </span>
    <p class="loading__label">{{ label }}</p>
  </div>
</template>

<style scoped>
.loading {
  align-items: center;
  color: var(--ds-text-muted);
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
  padding: var(--ds-space-6) var(--ds-space-4);
}

.loading__dots {
  display: inline-flex;
  gap: var(--ds-space-1);
}

.loading__dot {
  animation: loading-pulse 1.2s ease-in-out infinite;
  background: var(--ds-text-muted);
  border-radius: 50%;
  height: 0.5rem;
  width: 0.5rem;
}

.loading__dot:nth-child(2) {
  animation-delay: 0.15s;
}

.loading__dot:nth-child(3) {
  animation-delay: 0.3s;
}

.loading__label {
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

@keyframes loading-pulse {
  0%,
  80%,
  100% {
    opacity: 0.25;
  }
  40% {
    opacity: 1;
  }
}

@media (prefers-reduced-motion: reduce) {
  .loading__dot {
    animation: none;
    opacity: 0.6;
  }
}
</style>
