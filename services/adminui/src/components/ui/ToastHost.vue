<script setup lang="ts">
import { computed } from 'vue'

import { activeToasts, dismissToast } from '@/composables/useToast'

/**
 * Draws the shared toast queue. Mounted once, in the shell; a page never renders
 * this, it calls `useToast()`.
 *
 * Two live regions rather than one, because the right politeness differs: a
 * success or an info is announced when the reader is next idle, an error
 * interrupts. Both regions are always in the DOM, empty, because a live region
 * added at the same moment as its text is often not announced at all.
 */

const toasts = activeToasts()
const polite = computed(() => toasts.value.filter((toast) => toast.kind !== 'error'))
const urgent = computed(() => toasts.value.filter((toast) => toast.kind === 'error'))
</script>

<template>
  <div class="toasts">
    <div class="toasts__region" role="status" aria-live="polite">
      <div
        v-for="toast in polite"
        :key="toast.id"
        class="toast"
        :class="`toast--${toast.kind}`"
        data-testid="toast"
      >
        <span class="toast__message">{{ toast.message }}</span>
        <button
          type="button"
          class="toast__close"
          aria-label="Dismiss"
          @click="dismissToast(toast.id)"
        >
          &times;
        </button>
      </div>
    </div>
    <div class="toasts__region" role="alert" aria-live="assertive">
      <div v-for="toast in urgent" :key="toast.id" class="toast toast--error" data-testid="toast">
        <span class="toast__message">{{ toast.message }}</span>
        <button
          type="button"
          class="toast__close"
          aria-label="Dismiss"
          @click="dismissToast(toast.id)"
        >
          &times;
        </button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.toasts {
  bottom: var(--ds-space-4);
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
  max-width: calc(100vw - 2 * var(--ds-space-4));
  pointer-events: none;
  position: fixed;
  right: var(--ds-space-4);
  width: 24rem;
  z-index: var(--ds-z-toast);
}

.toasts__region {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-2);
}

.toast {
  align-items: flex-start;
  animation: toast-in var(--ds-motion-fast) ease-out;
  background: var(--ds-surface-raised);
  border: 1px solid var(--ds-border);
  border-left-width: 4px;
  border-radius: var(--ds-radius-md);
  box-shadow: var(--ds-shadow-2);
  color: var(--ds-text);
  display: flex;
  gap: var(--ds-space-3);
  justify-content: space-between;
  padding: var(--ds-space-3) var(--ds-space-4);
  pointer-events: auto;
}

.toast--success {
  border-left-color: var(--ds-ok);
}

.toast--info {
  border-left-color: var(--ds-info);
}

.toast--warn {
  border-left-color: var(--ds-warn);
}

.toast--error {
  border-left-color: var(--ds-danger);
}

.toast__message {
  font-size: var(--ds-font-size-sm);
  line-height: var(--ds-line-height-normal);
}

.toast__close {
  background: none;
  border: 0;
  border-radius: var(--ds-radius-sm);
  color: var(--ds-text-muted);
  cursor: pointer;
  font-size: var(--ds-font-size-lg);
  line-height: 1;
  padding: 0 var(--ds-space-1);
}

.toast__close:hover {
  color: var(--ds-text);
}

.toast__close:focus-visible {
  box-shadow: var(--ds-focus-ring);
  outline: none;
}

@keyframes toast-in {
  from {
    opacity: 0;
    transform: translateY(0.5rem);
  }
  to {
    opacity: 1;
    transform: none;
  }
}

@media (prefers-reduced-motion: reduce) {
  .toast {
    animation: none;
  }
}
</style>
