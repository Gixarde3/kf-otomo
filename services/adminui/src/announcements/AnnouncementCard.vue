<script setup lang="ts">
import { computed } from 'vue'

import AnnouncementBody from '@/announcements/AnnouncementBody.vue'
import { splitTags } from '@/announcements/html'

/**
 * One announcement as a player reads it on the game's news page: a plum card with its tag chips and
 * date, the title, and the body rendered as the game renders it (plain text, or the HTML subset in
 * src/announcements/html.ts). It is drawn from whatever it is given, so the editor passes the draft
 * as it is typed and the "What players see" panel the draft's feed: this is a live view of the
 * draft, never of what is already live.
 *
 * A body line "Tags: a, b" becomes chips, as on a news page and landing site; without
 * one the card shows "news".
 */

const props = defineProps<{
  title: string
  body: string
  /** The language of this row, shown small so a mixed feed is legible. */
  locale?: string
  /** The row's start, shown as the date chip (RFC 3339), when it has one. */
  startsAt?: string | null
}>()

const split = computed(() => splitTags(props.body))
const tags = computed(() => (split.value.tags.length > 0 ? split.value.tags : ['news']))
const date = computed(() => {
  if (props.startsAt === null || props.startsAt === undefined || props.startsAt === '') return ''
  const at = new Date(props.startsAt)
  return Number.isNaN(at.getTime())
    ? ''
    : at.toLocaleDateString(undefined, { month: 'short', day: 'numeric', year: 'numeric' })
})
</script>

<template>
  <article class="card" data-testid="announcement-card">
    <header class="card__chips">
      <span v-for="tag in tags" :key="tag" class="chip" data-testid="announcement-card-tag">{{
        tag
      }}</span>
      <span v-if="date !== ''" class="chip chip--date">{{ date }}</span>
      <span v-if="locale" class="card__locale">{{ locale }}</span>
    </header>
    <h3 class="card__title" data-testid="announcement-card-title">{{ title || 'Untitled' }}</h3>
    <AnnouncementBody v-if="split.body !== ''" class="card__body" :body="split.body" />
    <p v-else class="card__body card__empty">No body yet.</p>
  </article>
</template>

<style scoped>
.card {
  background: var(--game-plum);
  border: 3px solid var(--game-ink);
  border-radius: 26px 34px 28px 36px;
  box-shadow: 0 7px 0 var(--game-ink);
  color: var(--game-body);
  padding: var(--ds-space-4) var(--ds-space-5, 1.5rem);
}

.card__chips {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  margin-bottom: var(--ds-space-2);
}

.chip {
  background: var(--game-mint);
  border: 2px solid var(--game-ink);
  border-radius: 6px 10px 7px 11px;
  box-shadow: 2px 3px 0 var(--game-grape);
  color: var(--game-chip-ink);
  font-family: var(--game-font-heading);
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
  padding: 1px 12px 2px;
}

.chip--date {
  background: var(--game-sun);
  box-shadow: 2px 3px 0 var(--game-pink);
  font-weight: 700;
}

.card__locale {
  color: var(--game-lilac);
  font-family: var(--ds-font-mono);
  font-size: var(--ds-font-size-xs);
  margin-left: auto;
}

.card__title {
  color: var(--game-cream);
  font-family: var(--game-font-heading);
  font-size: 1.45rem;
  font-weight: 600;
  line-height: 1.2;
  margin: 0 0 var(--ds-space-2);
  overflow-wrap: anywhere;
}

.card__body {
  font-size: 1.02rem;
}

.card__empty {
  color: var(--game-lilac);
  margin: 0;
}
</style>
