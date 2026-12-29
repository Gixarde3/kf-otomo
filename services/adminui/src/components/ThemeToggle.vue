<script setup lang="ts">
import { computed } from 'vue'

import { currentTheme, toggleTheme } from '@/theme/theme'

/**
 * Light or dark, one press. The choice is stored (see `@/theme/theme`), so it is
 * there on the next visit. The accessible name says what a press will do rather
 * than what is showing.
 */

const next = computed(() => (currentTheme.value === 'dark' ? 'light' : 'dark'))
</script>

<template>
  <button
    type="button"
    class="theme-toggle"
    :aria-label="`Switch to ${next} theme`"
    :title="`Switch to ${next} theme`"
    data-testid="theme-toggle"
    @click="toggleTheme"
  >
    <svg
      v-if="currentTheme === 'dark'"
      width="18"
      height="18"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      stroke-width="2"
      stroke-linecap="round"
      stroke-linejoin="round"
      aria-hidden="true"
    >
      <circle cx="12" cy="12" r="4" />
      <path
        d="M12 2v2M12 20v2M4.9 4.9l1.4 1.4M17.7 17.7l1.4 1.4M2 12h2M20 12h2M4.9 19.1l1.4-1.4M17.7 6.3l1.4-1.4"
      />
    </svg>
    <svg
      v-else
      width="18"
      height="18"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      stroke-width="2"
      stroke-linecap="round"
      stroke-linejoin="round"
      aria-hidden="true"
    >
      <path d="M21 12.8A9 9 0 1 1 11.2 3a7 7 0 0 0 9.8 9.8z" />
    </svg>
  </button>
</template>

<style scoped>
.theme-toggle {
  align-items: center;
  background: transparent;
  border: 1px solid transparent;
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text-muted);
  cursor: pointer;
  display: inline-flex;
  height: 2rem;
  justify-content: center;
  width: 2rem;
}

.theme-toggle:hover {
  background: var(--ds-neutral-soft);
  color: var(--ds-text);
}

.theme-toggle:focus-visible {
  box-shadow: var(--ds-focus-ring);
  outline: none;
}
</style>
