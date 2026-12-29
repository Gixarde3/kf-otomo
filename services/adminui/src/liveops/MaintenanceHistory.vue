<script setup lang="ts">
import type { MaintenanceAuditEntry } from '@/api/ops'
import { StatusBadge } from '@/components/ui'

/**
 * Who changed the maintenance record, when, and why (02-ops-gates R25).
 *
 * Ops keeps its own audit trail and the merged audit page does not read it, so the trail
 * for this record is shown here, where the change was made. `highlight` marks the entry a
 * save just produced, so "was that audited?" has an answer on screen rather than a promise.
 */

defineProps<{
  entries: MaintenanceAuditEntry[]
  /** The id of the entry the last save wrote, if this page just saved. */
  highlight: number | null
  /** The zone times are shown in. */
  zone: string
}>()

function when(iso: string, zone: string): string {
  const parsed = new Date(iso)
  if (Number.isNaN(parsed.getTime())) return iso
  try {
    return new Intl.DateTimeFormat('en-GB', {
      timeZone: zone,
      dateStyle: 'medium',
      timeStyle: 'short',
    }).format(parsed)
  } catch {
    return iso
  }
}
</script>

<template>
  <div class="history" data-testid="maintenance-history">
    <p v-if="entries.length === 0" class="history__empty">Nothing has been recorded yet.</p>
    <ol v-else class="history__list">
      <li
        v-for="entry in entries"
        :key="entry.id"
        class="history__item"
        :class="{ 'history__item--new': entry.id === highlight }"
        :data-testid="`audit-${entry.id}`"
      >
        <p class="history__line">
          <strong>{{ entry.actorName || entry.actorId || 'Unknown' }}</strong>
          <span class="history__when">{{ when(entry.at, zone) }}</span>
          <StatusBadge v-if="entry.id === highlight" status="ok" small>just saved</StatusBadge>
        </p>
        <p class="history__reason">{{ entry.reason || 'No note.' }}</p>
      </li>
    </ol>
  </div>
</template>

<style scoped>
.history__empty {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.history__list {
  display: grid;
  gap: var(--ds-space-2);
  list-style: none;
  margin: 0;
  padding: 0;
}

.history__item {
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-md);
  padding: var(--ds-space-2) var(--ds-space-3);
}

.history__item--new {
  background: var(--ds-ok-soft);
  border-color: var(--ds-ok);
}

.history__line {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  margin: 0;
}

.history__when {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
}

.history__reason {
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-1) 0 0;
  overflow-wrap: anywhere;
}
</style>
