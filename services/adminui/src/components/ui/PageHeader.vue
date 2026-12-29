<script setup lang="ts">
import { computed } from 'vue'

/**
 * A page's title block: breadcrumb, title, optional subtitle and an actions slot.
 *
 * Shared so every view starts at the same place and the header carries the one
 * `<h1>` on the page.
 */

const props = defineProps<{
  title: string
  subtitle?: string
  /**
   * When the data on the page was last fetched. Rendered as "Updated 03:49" in
   * the header, so an operator looking at a status page can tell fresh from
   * stale. A page that has nothing to say about freshness leaves it out.
   */
  updatedAt?: number | string | Date | null
}>()

const freshness = computed(() => {
  if (props.updatedAt === undefined || props.updatedAt === null) return null
  const at = new Date(props.updatedAt)
  if (Number.isNaN(at.getTime())) return null
  const pad = (n: number): string => String(n).padStart(2, '0')
  return { iso: at.toISOString(), text: `${pad(at.getHours())}:${pad(at.getMinutes())}` }
})
</script>

<template>
  <header class="page-header">
    <div v-if="$slots.breadcrumb" class="page-header__breadcrumb">
      <slot name="breadcrumb" />
    </div>
    <div class="page-header__row">
      <div class="page-header__heading">
        <h1 class="page-header__title">{{ title }}</h1>
        <p v-if="subtitle !== undefined" class="page-header__subtitle">{{ subtitle }}</p>
      </div>
      <div v-if="$slots.actions || freshness" class="page-header__actions">
        <span v-if="freshness" class="page-header__updated" data-testid="page-updated">
          Updated <time :datetime="freshness.iso">{{ freshness.text }}</time>
        </span>
        <slot name="actions" />
      </div>
    </div>
  </header>
</template>

<style scoped>
.page-header {
  margin-bottom: var(--ds-space-5);
}

.page-header__breadcrumb {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin-bottom: var(--ds-space-2);
}

.page-header__row {
  align-items: flex-start;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-3);
  justify-content: space-between;
}

.page-header__title {
  color: var(--ds-text);
  font-size: var(--ds-font-size-2xl);
  font-weight: 800;
  line-height: var(--ds-line-height-tight);
  margin: 0;
}

.page-header__subtitle {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-md);
  line-height: var(--ds-line-height-normal);
  margin: var(--ds-space-1) 0 0;
}

.page-header__updated {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  white-space: nowrap;
}

.page-header__actions {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
}
</style>
