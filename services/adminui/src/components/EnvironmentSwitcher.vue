<script setup lang="ts">
import { computed } from 'vue'

import { describeProfile, profileOf } from '@/shell/environment'
import { useEnvironmentStore, type Unreachable } from '@/stores/environment'

/**
 * The environment dropdown in the shell's header.
 *
 * It lists every environment the registry offers (the live game, the test copy of the game)
 * with a plain name and, beside it, the engineering word, because that word is the one a
 * person is asked to type later. An environment that does not answer is listed as such and
 * can still be chosen: choosing it is how to see why.
 *
 * Choosing is a full navigation to the other environment's address (`@/shell/selection`),
 * so nothing the current one loaded can carry over. It is hidden on an installation that has
 * only one environment, which is every installation until a registry file is configured.
 */

const env = useEnvironmentStore()

const visible = computed(() => !env.isLocal || env.entries.length > 1)

const help = computed(() => describeProfile(env.shownProfile))

function since(value: string | null, fallback: Unreachable | null): string {
  const at = value !== null ? new Date(value) : (fallback?.since ?? null)
  if (at === null || Number.isNaN(at.getTime())) return 'not reachable'
  return `not reachable since ${at.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })}`
}

function optionText(entry: (typeof env.entries)[number]): string {
  const word = profileOf(entry.kind) === 'unknown' ? '' : ` — ${entry.kind}`
  const down = entry.reachable
    ? ''
    : ` (${since(entry.unreachableSince, entry.name === env.name ? env.unreachable : null)})`
  return `${entry.label}${word}${down}`
}

function onChange(event: Event): void {
  const target = (event.target as HTMLSelectElement).value
  if (target !== env.name) env.switchTo(target)
}
</script>

<template>
  <label v-if="visible" class="envswitch" :title="help">
    <span class="envswitch__label">Working on</span>
    <select
      class="envswitch__select"
      :value="env.name"
      data-testid="environment-switcher"
      @change="onChange"
      @focus="env.loadEntries()"
      @mousedown="env.loadEntries()"
    >
      <option v-for="entry in env.entries" :key="entry.name" :value="entry.name">
        {{ optionText(entry) }}
      </option>
    </select>
  </label>
</template>

<style scoped>
.envswitch {
  align-items: center;
  display: inline-flex;
  gap: var(--ds-space-2);
  letter-spacing: normal;
  text-transform: none;
}

.envswitch__label {
  font-size: var(--ds-font-size-xs);
  font-weight: 700;
}

/* A plain control on a coloured strip: its own surface, so its text keeps its contrast
 * whichever environment colours the strip. */
.envswitch__select {
  background: var(--ds-surface);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-md);
  color: var(--ds-text);
  font-family: inherit;
  font-size: var(--ds-font-size-xs);
  max-width: 16rem;
  padding: 2px var(--ds-space-2);
}
</style>
