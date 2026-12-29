<script setup lang="ts">
import { computed } from 'vue'

import StatusIcon from '@/components/ui/StatusIcon.vue'
import type { StatusKind } from '@/components/ui/types'

/**
 * A short status label in a pill: "draft", "live", "root", "unpublished".
 *
 * This replaces the one-off `__badge` and `__chip` classes pages grew for
 * themselves. It always carries text, so the status never rests on colour alone,
 * and it takes its colours from the same `--ds-*` status roles as `StatusDot` and
 * `ErrorPanel`, which is what keeps "warning" the same amber everywhere.
 *
 * Use `StatusDot` instead when the status sits inline in a table cell next to
 * other text and a pill would be too loud; use this when the label is the point.
 */

const props = withDefaults(
  defineProps<{
    status?: StatusKind
    /** A smaller pill, for use inside a dense table row. */
    small?: boolean
    /**
     * Draw the status shape before the text. On by default for the three health
     * states (healthy, degraded, down), whose shapes carry meaning; off for a
     * neutral or informational label such as a role, where a hollow circle would
     * read as "not monitored".
     */
    icon?: boolean
  }>(),
  { status: 'neutral', small: false, icon: undefined },
)

const showIcon = computed(
  () =>
    props.icon ?? (props.status === 'ok' || props.status === 'warn' || props.status === 'danger'),
)
</script>

<template>
  <span class="badge" :class="[`badge--${status}`, { 'badge--small': small }]">
    <StatusIcon v-if="showIcon" :status="status" :size="12" />
    <slot />
  </span>
</template>

<style scoped>
.badge {
  align-items: center;
  background: var(--ds-neutral-soft);
  border-radius: var(--ds-radius-pill);
  color: var(--ds-neutral);
  display: inline-flex;
  font-size: var(--ds-font-size-xs);
  font-weight: 600;
  gap: var(--ds-space-1);
  line-height: var(--ds-line-height-tight);
  padding: 2px var(--ds-space-3);
  white-space: nowrap;
}

.badge--small {
  padding: 0 var(--ds-space-2);
}

.badge--ok {
  background: var(--ds-ok-soft);
  color: var(--ds-ok);
}

.badge--warn {
  background: var(--ds-warn-soft);
  color: var(--ds-warn);
}

.badge--danger {
  background: var(--ds-danger-soft);
  color: var(--ds-danger);
}

.badge--info {
  background: var(--ds-info-soft);
  color: var(--ds-info);
}
</style>
