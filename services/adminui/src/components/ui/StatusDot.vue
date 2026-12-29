<script setup lang="ts">
import { computed } from 'vue'

import StatusIcon from '@/components/ui/StatusIcon.vue'
import type { StatusKind } from '@/components/ui/types'
import { STATUS_LABELS } from '@/components/ui/types'

/**
 * A status indicator that never relies on colour alone.
 *
 * It is the four-state model: icon (the shape's glyph), shape, colour and a text
 * label, of which a reader needs any three. Unless `compact` is set the label (or
 * the state's own name: Healthy, Degraded, Down, Not monitored) is rendered next
 * to the shape. The `aria-label` is always the label or the state's name.
 */

const props = withDefaults(
  defineProps<{
    status: StatusKind
    label?: string
    /** The shape only, no visible text. The accessible name is still set. */
    compact?: boolean
  }>(),
  { compact: false },
)

const text = computed(() => props.label ?? STATUS_LABELS[props.status])
</script>

<template>
  <span class="status-dot" role="img" :aria-label="text">
    <StatusIcon :status="status" />
    <span v-if="!compact" class="status-dot__label">{{ text }}</span>
  </span>
</template>

<style scoped>
.status-dot {
  align-items: center;
  display: inline-flex;
  gap: var(--ds-space-2);
  line-height: var(--ds-line-height-tight);
}

.status-dot__label {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}
</style>
