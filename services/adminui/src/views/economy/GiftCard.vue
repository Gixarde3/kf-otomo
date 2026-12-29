<script setup lang="ts">
import { computed } from 'vue'

import { contentId, contentLabel, type GiftContent } from '@/api/gifts'

/**
 * One gift as the player meets it in the game's gift box: a plum card with the "gift" chip and when
 * it fades, the title, the note, what is inside, and the Open button. It is drawn from whatever it is
 * given, so the send dialog passes the form as it is typed: a live view of the draft, not of a gift
 * already sent. The look follows a gift box (Scripts/Menu/GiftBoxPanel.cs) in the
 * --game-* tokens; names are spelled out from the item ids, with the id on hover.
 */

const props = defineProps<{
  title: string
  message: string
  contents: readonly GiftContent[]
  /** When it fades (ISO instant), or '' for never. */
  expiresAt: string
}>()

const expiry = computed(() => {
  if (props.expiresAt === '') return ''
  const at = Date.parse(props.expiresAt)
  if (Number.isNaN(at)) return ''
  const left = at - Date.now()
  if (left <= 0) return 'faded'
  if (left < 3_600_000) return `fades in ${Math.max(1, Math.floor(left / 60_000))} min`
  if (left < 48 * 3_600_000) return `fades in ${Math.floor(left / 3_600_000)} h`
  return `until ${new Date(at).toLocaleDateString(undefined, { month: 'short', day: 'numeric' })}`
})
</script>

<template>
  <article class="gcard" data-testid="gift-card">
    <div class="gcard__main">
      <header class="gcard__chips">
        <span class="chip chip--gift">gift</span>
        <span v-if="expiry !== ''" class="chip chip--date" data-testid="gift-card-expiry">{{
          expiry
        }}</span>
      </header>
      <h3 class="gcard__title" data-testid="gift-card-title">
        {{ title.trim() || 'A gift for you' }}
      </h3>
      <p v-if="message.trim() !== ''" class="gcard__message">{{ message.trim() }}</p>
      <p class="gcard__inside">INSIDE</p>
      <ul class="gcard__contents">
        <li v-for="(c, i) in contents" :key="i" :title="contentId(c)" data-testid="gift-card-entry">
          <span class="gcard__dot" aria-hidden="true" />
          <span class="gcard__amount">x{{ c.amount.toLocaleString() }}</span>
          <span>{{ contentLabel(c) }}</span>
        </li>
        <li v-if="contents.length === 0" class="gcard__none">Choose what is inside</li>
      </ul>
    </div>
    <span class="gcard__open" aria-hidden="true">Open</span>
  </article>
</template>

<style scoped>
.gcard {
  align-items: center;
  background: var(--game-plum);
  border: 3px solid var(--game-ink);
  border-radius: 26px 34px 28px 36px;
  box-shadow: 0 7px 0 var(--game-ink);
  color: var(--game-body);
  display: flex;
  gap: var(--ds-space-4);
  padding: var(--ds-space-4) var(--ds-space-5, 1.5rem);
}

.gcard__main {
  flex: 1;
  min-width: 0;
}

.gcard__chips {
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  margin-bottom: var(--ds-space-2);
}

.chip {
  border: 2px solid var(--game-ink);
  border-radius: 6px 10px 7px 11px;
  color: var(--game-chip-ink);
  font-family: var(--game-font-heading);
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
  padding: 1px 12px 2px;
}

.chip--gift {
  background: var(--game-pink);
  box-shadow: 2px 3px 0 var(--game-sun);
}

.chip--date {
  background: var(--game-sun);
  box-shadow: 2px 3px 0 var(--game-pink);
  font-weight: 700;
}

.gcard__title {
  color: var(--game-cream);
  font-family: var(--game-font-heading);
  font-size: 1.4rem;
  font-weight: 600;
  line-height: 1.2;
  margin: 0;
  overflow-wrap: anywhere;
}

.gcard__message {
  margin: var(--ds-space-1) 0 0;
  overflow-wrap: anywhere;
  white-space: pre-line;
}

.gcard__inside {
  color: var(--game-lilac);
  font-family: var(--game-font-heading);
  font-size: var(--ds-font-size-xs);
  font-weight: 700;
  letter-spacing: 0.04em;
  margin: var(--ds-space-2) 0 var(--ds-space-1);
}

.gcard__contents {
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  list-style: none;
  margin: 0;
  padding: 0;
}

.gcard__contents li {
  align-items: center;
  background: var(--game-ink-soft);
  border: 2px solid var(--game-grape);
  border-radius: 14px 18px 14px 18px;
  color: var(--game-cream);
  display: flex;
  gap: var(--ds-space-2);
  padding: 3px 12px 3px 8px;
}

.gcard__dot {
  background: var(--game-grape);
  border: 2px solid var(--game-ink);
  border-radius: 50%;
  height: 16px;
  width: 16px;
}

.gcard__amount {
  color: var(--game-sun);
  font-family: var(--game-font-heading);
  font-weight: 700;
}

.gcard__none {
  border-style: dashed !important;
  color: var(--game-lilac) !important;
}

.gcard__open {
  background: var(--game-sun);
  border: 3px solid var(--game-ink);
  border-radius: 12px 18px 14px 20px;
  box-shadow: 3px 6px 0 var(--game-pink);
  color: var(--game-chip-ink);
  font-family: var(--game-font-heading);
  font-size: 1.1rem;
  font-weight: 700;
  padding: 10px 26px;
}
</style>
