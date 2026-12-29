<script setup lang="ts">
import type { StatusKind } from '@/components/ui/types'

/**
 * The shape half of the four-state status model.
 *
 * Colour is never the only signal (Carbon asks for three of icon, shape, colour
 * and label). Each state has its own silhouette, so it reads in greyscale and for
 * a reader who cannot tell the hues apart:
 *
 *   ok       a filled circle with a tick      Healthy
 *   warn     a filled triangle with a bang    Degraded
 *   danger   a filled rounded square with ×   Down
 *   neutral  a hollow circle                  Not monitored
 *   info     a ring with a dot                (a note, not a health state)
 *
 * The glyph inside a filled shape is cut out in the surface colour, so it works
 * on a card and on a tinted badge in both themes.
 */

defineProps<{ status: StatusKind; size?: number }>()
</script>

<template>
  <svg
    class="status-icon"
    :class="`status-icon--${status}`"
    :width="size ?? 14"
    :height="size ?? 14"
    viewBox="0 0 16 16"
    aria-hidden="true"
    focusable="false"
  >
    <template v-if="status === 'ok'">
      <circle cx="8" cy="8" r="7" fill="currentColor" />
      <path
        d="M4.9 8.2l2.2 2.2 4-4.3"
        fill="none"
        stroke="var(--ds-surface)"
        stroke-width="1.8"
        stroke-linecap="round"
        stroke-linejoin="round"
      />
    </template>
    <template v-else-if="status === 'warn'">
      <path
        d="M8 1.6c.4 0 .8.2 1 .6l5.6 10c.4.7-.1 1.6-1 1.6H2.4c-.9 0-1.4-.9-1-1.6l5.6-10c.2-.4.6-.6 1-.6z"
        fill="currentColor"
        stroke="currentColor"
        stroke-width="1"
        stroke-linejoin="round"
      />
      <path d="M8 6v3.2" stroke="var(--ds-surface)" stroke-width="1.7" stroke-linecap="round" />
      <circle cx="8" cy="11.4" r="1" fill="var(--ds-surface)" />
    </template>
    <template v-else-if="status === 'danger'">
      <rect x="1.5" y="1.5" width="13" height="13" rx="3" fill="currentColor" />
      <path
        d="M5.6 5.6l4.8 4.8M10.4 5.6l-4.8 4.8"
        stroke="var(--ds-surface)"
        stroke-width="1.8"
        stroke-linecap="round"
      />
    </template>
    <template v-else-if="status === 'info'">
      <circle cx="8" cy="8" r="6.2" fill="none" stroke="currentColor" stroke-width="1.8" />
      <circle cx="8" cy="8" r="1.9" fill="currentColor" />
    </template>
    <template v-else>
      <circle cx="8" cy="8" r="6.2" fill="none" stroke="currentColor" stroke-width="1.8" />
    </template>
  </svg>
</template>

<style scoped>
.status-icon {
  display: inline-block;
  flex: none;
}

.status-icon--ok {
  color: var(--ds-ok);
}

.status-icon--warn {
  color: var(--ds-warn);
}

.status-icon--danger {
  color: var(--ds-danger);
}

.status-icon--info {
  color: var(--ds-info);
}

.status-icon--neutral {
  color: var(--ds-neutral);
}
</style>
