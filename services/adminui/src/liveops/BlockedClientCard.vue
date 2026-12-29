<script setup lang="ts">
import { computed } from 'vue'

import { StatusBadge } from '@/components/ui'
import type { BlockedCard } from '@/liveops/blockedClient'

/**
 * What a player on a build below the minimum is shown, drawn from the same 426 body their
 * client receives (design/23-update-gate.md §3).
 *
 * The game draws its own dialog; otomo only supplies the message and what the button
 * opens. So this card is not a mock of any game's art. It shows the two things the game is
 * given, in the order a player meets them: the words, then the button, with the exact
 * address the button opens printed under it, because "opens the store" is a promise an
 * operator should be able to check against the link.
 *
 * When the author asked for a button and there is nothing for it to open on this platform,
 * the card shows no button, as the client will, and says why outside the card: a dead
 * button is worse than none, so the server drops it, and the operator should see that it
 * did.
 */

const props = defineProps<{ card: BlockedCard }>()

const KIND: Record<string, string> = {
  url: 'Opens a web page',
  store: 'Opens the store',
  steam: 'Runs through Steam',
}

const kind = computed(() => KIND[props.card.authoredAction] ?? '')

const why = computed(() => {
  if (!props.card.missingTarget) return ''
  switch (props.card.authoredAction) {
    case 'store':
      return `The button is a store link, and there is no store link for ${props.card.platform}. A player on ${props.card.platform} sees no button.`
    case 'steam':
      return 'The button runs through Steam, and there is no Steam app id. Players see no button.'
    default:
      return 'The button has nothing to open. Players see no button.'
  }
})
</script>

<template>
  <div class="blocked">
    <div
      class="blocked__card"
      role="group"
      aria-label="What a blocked player sees"
      data-testid="blocked-card"
    >
      <p class="blocked__title">Update required</p>
      <p class="blocked__message" data-testid="blocked-card-message">{{ card.message }}</p>

      <div v-if="card.target !== null" class="blocked__action">
        <span class="blocked__button" data-testid="blocked-card-button">Update</span>
        <p class="blocked__target" data-testid="blocked-card-target">
          <span class="blocked__kind">{{ kind }}</span>
          <code>{{ card.target }}</code>
        </p>
      </div>
      <p v-else class="blocked__nobutton" data-testid="blocked-card-nobutton">No button.</p>

      <p v-if="card.supportUrl !== null" class="blocked__support">
        Need help? <code>{{ card.supportUrl }}</code>
      </p>

      <p class="blocked__facts" data-testid="blocked-card-facts">
        <StatusBadge status="danger" small>
          {{ card.reason === 'missing_version' ? 'no version sent' : 'below the minimum' }}
        </StatusBadge>
        <span>
          {{ card.platform }} · this build {{ card.have || 'unknown' }} · required
          {{ card.minimum }} · latest {{ card.latest }}
        </span>
      </p>
    </div>

    <p
      v-if="card.missingTarget"
      class="blocked__warning"
      role="alert"
      data-testid="blocked-card-missing"
    >
      {{ why }}
    </p>
  </div>
</template>

<style scoped>
.blocked {
  display: grid;
  gap: var(--ds-space-2);
}

.blocked__card {
  background: var(--ds-surface-raised);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-lg);
  box-shadow: var(--ds-shadow-1);
  display: grid;
  gap: var(--ds-space-3);
  padding: var(--ds-space-4);
}

.blocked__title {
  font-size: var(--ds-font-size-lg);
  font-weight: 700;
  margin: 0;
}

.blocked__message {
  line-height: var(--ds-line-height-relaxed);
  margin: 0;
  overflow-wrap: anywhere;
  white-space: pre-wrap;
}

.blocked__action {
  display: grid;
  gap: var(--ds-space-2);
}

.blocked__button {
  background: var(--ds-accent);
  border-radius: var(--ds-radius-md);
  color: var(--ds-accent-contrast);
  font-weight: 600;
  justify-self: start;
  padding: var(--ds-space-2) var(--ds-space-5);
}

.blocked__target {
  align-items: baseline;
  color: var(--ds-text-muted);
  display: flex;
  flex-wrap: wrap;
  font-size: var(--ds-font-size-sm);
  gap: var(--ds-space-2);
  margin: 0;
}

.blocked__target code,
.blocked__support code {
  background: var(--ds-neutral-soft);
  border-radius: var(--ds-radius-sm);
  font-family: var(--ds-font-mono);
  overflow-wrap: anywhere;
  padding: 0 var(--ds-space-1);
}

.blocked__kind {
  font-weight: 600;
}

.blocked__nobutton,
.blocked__support {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.blocked__facts {
  align-items: center;
  border-top: 1px solid var(--ds-border);
  color: var(--ds-text-muted);
  display: flex;
  flex-wrap: wrap;
  font-size: var(--ds-font-size-xs);
  gap: var(--ds-space-2);
  margin: 0;
  padding-top: var(--ds-space-3);
}

.blocked__warning {
  background: var(--ds-warn-soft);
  border: 1px solid var(--ds-warn);
  border-radius: var(--ds-radius-md);
  color: var(--ds-text);
  font-size: var(--ds-font-size-sm);
  margin: 0;
  padding: var(--ds-space-2) var(--ds-space-3);
}
</style>
