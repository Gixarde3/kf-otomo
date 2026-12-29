<script setup lang="ts">
import '@/theme/controls.css'

/** A multi-line text input. Wrap it in a `FormField`. Attributes fall through. */

const model = defineModel<string>({ default: '' })
</script>

<template>
  <textarea v-model="model" class="ds-control" />
</template>
