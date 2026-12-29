<script setup lang="ts">
import { computed } from 'vue'

import type { RouteClass } from '@/api/ops'
import { StatusBadge } from '@/components/ui'

/**
 * Which route classes keep working while a hard window is on (02-ops-gates §9, R23).
 *
 * The choices come from the service's registry, never from a list typed here: the
 * registry is the one place that says which classes exist and which can be gated, so a
 * class added there appears here with no change to this file.
 *
 * Three groups, because the registry has three kinds of class:
 * - classes a window can block, as checkboxes. Ticking one keeps it open;
 * - classes no window ever blocks (patch downloads, token refresh, staff and internal
 *   routes), listed so nobody wonders where they are, and not tickable;
 * - names the record holds that the registry no longer knows, so they can be cleared
 *   rather than silently kept or silently dropped.
 *
 * A write class lets players change state while the game is closed, which is an admin's
 * decision. It stays tickable only for an admin, but a role that cannot add one can still
 * untick one that is there: loosening is never refused.
 */

const model = defineModel<string[]>({ required: true })

const props = defineProps<{
  classes: RouteClass[]
  /** Whether this session may newly exempt a write class. */
  canExemptWrites: boolean
  disabled?: boolean
}>()

const choices = computed(() => props.classes.filter((entry) => entry.exemptible))
const alwaysOpen = computed(() => props.classes.filter((entry) => !entry.exemptible))
const unknown = computed(() =>
  model.value.filter((name) => !props.classes.some((entry) => entry.name === name)),
)

function ticked(name: string): boolean {
  return model.value.includes(name)
}

function locked(entry: RouteClass): boolean {
  if (props.disabled === true) return true
  return entry.exemptNeedsAdmin && !props.canExemptWrites && !ticked(entry.name)
}

function toggle(name: string, on: boolean): void {
  const without = model.value.filter((existing) => existing !== name)
  model.value = on ? [...without, name].sort() : without
}
</script>

<template>
  <fieldset class="picker" data-testid="class-picker">
    <legend class="picker__legend">Route classes that keep working</legend>
    <p class="picker__hint">
      Tick a class to keep it open while players are blocked. Anything not ticked is refused.
    </p>

    <ul class="picker__list">
      <li v-for="entry in choices" :key="entry.name" class="picker__item">
        <label class="picker__label">
          <input
            type="checkbox"
            :checked="ticked(entry.name)"
            :disabled="locked(entry)"
            :data-testid="`class-${entry.name}`"
            @change="toggle(entry.name, ($event.target as HTMLInputElement).checked)"
          />
          <span class="picker__name">{{ entry.name }}</span>
          <StatusBadge v-if="entry.exemptNeedsAdmin" status="warn" small :icon="false">
            admin only
          </StatusBadge>
        </label>
        <span v-if="entry.bound.length > 0" class="picker__routes">
          {{ entry.bound.join(' · ') }}
        </span>
        <span v-else class="picker__routes">No route uses this class yet.</span>
        <span
          v-if="entry.exemptNeedsAdmin && locked(entry)"
          class="picker__why"
          :data-testid="`class-${entry.name}-locked`"
        >
          Keeping this open lets players change state during a window, which needs the admin role.
        </span>
      </li>
    </ul>

    <details v-if="alwaysOpen.length > 0" class="picker__fixed">
      <summary>Always open ({{ alwaysOpen.length }})</summary>
      <p class="picker__hint">No window blocks these, so there is nothing to tick.</p>
      <ul class="picker__list">
        <li v-for="entry in alwaysOpen" :key="entry.name" class="picker__item">
          <span class="picker__name">{{ entry.name }}</span>
          <span v-if="entry.bound.length > 0" class="picker__routes">
            {{ entry.bound.join(' · ') }}
          </span>
        </li>
      </ul>
    </details>

    <div v-if="unknown.length > 0" class="picker__unknown" data-testid="class-unknown">
      <p class="picker__hint">
        The record names classes the registry does not know. Clear them to save.
      </p>
      <ul class="picker__list">
        <li v-for="name in unknown" :key="name" class="picker__item">
          <label class="picker__label">
            <input
              type="checkbox"
              checked
              :disabled="disabled"
              :data-testid="`class-${name}`"
              @change="toggle(name, ($event.target as HTMLInputElement).checked)"
            />
            <span class="picker__name">{{ name }}</span>
          </label>
        </li>
      </ul>
    </div>
  </fieldset>
</template>

<style scoped>
.picker {
  border: 0;
  margin: 0;
  min-width: 0;
  padding: 0;
}

.picker__legend {
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
  padding: 0;
}

.picker__hint {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-1) 0 var(--ds-space-2);
}

.picker__list {
  display: grid;
  gap: var(--ds-space-2);
  list-style: none;
  margin: 0;
  padding: 0;
}

.picker__item {
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-md);
  display: grid;
  gap: var(--ds-space-1);
  padding: var(--ds-space-2) var(--ds-space-3);
}

.picker__label {
  align-items: center;
  cursor: pointer;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
}

.picker__name {
  font-family: var(--ds-font-mono);
  font-size: var(--ds-font-size-sm);
}

.picker__routes {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  overflow-wrap: anywhere;
}

.picker__why {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
}

.picker__fixed {
  margin-top: var(--ds-space-3);
}

.picker__fixed summary {
  cursor: pointer;
  font-size: var(--ds-font-size-sm);
}

.picker__unknown {
  margin-top: var(--ds-space-3);
}
</style>
