<script setup lang="ts">
import type { PlayerEntitlement } from '@/api/economy'
import { StatusBadge } from '@/components/ui'
import { entitlementBadge, entitlementState, metaPairs, priceText } from '@/players/entitlements'
import { formatRelative, formatTime } from '@/players/format'

/**
 * A player's entitlement rows, as the service reports them. Presentational: the page owns
 * loading, failure and the claimed toggle. `now` is a prop so a test can fix the clock.
 */
withDefaults(defineProps<{ rows: PlayerEntitlement[]; now?: number }>(), { now: undefined })
</script>

<template>
  <ul class="ent" data-testid="entitlement-list">
    <li
      v-for="row in rows"
      :key="row.id"
      class="ent__row"
      data-testid="entitlement-row"
      :data-state="entitlementState(row, now)"
    >
      <div class="ent__head">
        <strong class="ent__kind" data-testid="entitlement-kind">{{ row.kind }}</strong>
        <span class="ent__muted">
          class <code data-testid="entitlement-class">{{ row.class }}</code>
        </span>
        <StatusBadge
          :status="entitlementBadge(entitlementState(row, now)).kind"
          small
          data-testid="entitlement-status"
        >
          {{ entitlementBadge(entitlementState(row, now)).label }}
        </StatusBadge>
        <span v-if="row.claimedAt !== null" class="ent__muted" data-testid="entitlement-claimed-at">
          <time :datetime="row.claimedAt">{{ formatTime(row.claimedAt) }}</time>
          ({{ formatRelative(row.claimedAt, now) }})
        </span>
      </div>

      <dl class="ent__facts">
        <dt>Available</dt>
        <dd data-testid="entitlement-available">
          <time :datetime="row.availableAt">{{ formatTime(row.availableAt) }}</time>
          <span class="ent__muted"> ({{ formatRelative(row.availableAt, now) }})</span>
        </dd>
        <dt>Source</dt>
        <dd data-testid="entitlement-source">
          <template v-if="row.source !== ''">{{ row.source }}</template>
          <span v-else class="ent__muted">None</span>
        </dd>
        <dt>Meta</dt>
        <dd data-testid="entitlement-meta">
          <span v-if="metaPairs(row.meta).length === 0" class="ent__muted">None</span>
          <ul v-else class="ent__meta">
            <li v-for="pair in metaPairs(row.meta)" :key="pair.key">
              <span class="ent__muted">{{ pair.key }}</span>
              <code>{{ pair.value }}</code>
            </li>
          </ul>
        </dd>
        <template v-if="priceText(row.earlyClaimPrice) !== null">
          <dt>Early claim</dt>
          <dd data-testid="entitlement-price">{{ priceText(row.earlyClaimPrice) }}</dd>
        </template>
      </dl>
    </li>
  </ul>
</template>

<style scoped>
.ent,
.ent__meta {
  list-style: none;
  margin: 0;
  padding: 0;
}

.ent__row {
  border-top: 1px solid var(--ds-border);
  padding: var(--ds-space-3) 0;
}

.ent__row:first-child {
  border-top: 0;
  padding-top: 0;
}

.ent__head {
  align-items: baseline;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3);
}

.ent__facts {
  display: grid;
  gap: var(--ds-space-1) var(--ds-space-5);
  grid-template-columns: 7rem 1fr;
  margin: var(--ds-space-2) 0 0;
}

.ent__facts dt {
  color: var(--ds-text-muted);
}

.ent__facts dd {
  margin: 0;
}

.ent__meta {
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-1) var(--ds-space-4);
}

.ent__meta li {
  display: inline-flex;
  gap: var(--ds-space-2);
}

.ent__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}
</style>
