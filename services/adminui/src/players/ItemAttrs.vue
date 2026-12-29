<script setup lang="ts">
import { computed } from 'vue'

import type { AttrSpec, ItemAttrs } from '@/api/economy'
import { attrLines } from '@/players/attrs'

/**
 * An item's attributes, rendered generically from the instance's declared set: name,
 * value by type, and the declared bounds as a hint. A name the item still holds but the
 * instance no longer declares is marked as such.
 */
const props = defineProps<{ attrs: ItemAttrs; declared: AttrSpec[] }>()

const lines = computed(() => attrLines(props.attrs, props.declared))
</script>

<template>
  <span v-if="lines.length === 0" class="attrs__muted" data-testid="attrs-none">None set</span>
  <ul v-else class="attrs" data-testid="item-attrs">
    <li v-for="line in lines" :key="line.name" :title="line.description || undefined">
      <span class="attrs__name">{{ line.name }}</span>
      <span class="attrs__value" data-testid="attr-value">{{ line.text }}</span>
      <span v-if="line.relative !== ''" class="attrs__muted">({{ line.relative }})</span>
      <span v-if="line.hint !== ''" class="attrs__muted">{{ line.hint }}</span>
      <span v-if="line.undeclared" class="attrs__muted" data-testid="attr-undeclared">
        (no longer declared)
      </span>
    </li>
  </ul>
</template>

<style scoped>
.attrs {
  display: grid;
  gap: var(--ds-space-1);
  list-style: none;
  margin: 0;
  padding: 0;
}

.attrs li {
  align-items: baseline;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
}

.attrs__name {
  color: var(--ds-text-muted);
}

.attrs__value {
  font-variant-numeric: tabular-nums;
  font-weight: 600;
}

.attrs__muted {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
}
</style>
