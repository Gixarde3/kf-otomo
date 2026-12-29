<script setup lang="ts">
import '@/theme/controls.css'

/**
 * A single-line text input. Wrap it in a `FormField` for its label, hint and error.
 *
 * Everything else a native input takes (`type`, `placeholder`, `autocomplete`,
 * `aria-*`, `data-testid`) falls through to the element, so this adds the look and
 * the `v-model` and nothing that has to be learned.
 */

const model = defineModel<string>({ default: '' })
</script>

<template>
  <input v-model="model" class="ds-control" />
</template>
