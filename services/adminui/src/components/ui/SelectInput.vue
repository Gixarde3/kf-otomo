<script setup lang="ts">
import '@/theme/controls.css'

/**
 * A native select, styled. The options are the default slot, as `<option>` elements,
 * so a page keeps full control of them. Wrap it in a `FormField`.
 */

const model = defineModel<string>({ default: '' })
</script>

<template>
  <select v-model="model" class="ds-control">
    <slot />
  </select>
</template>
