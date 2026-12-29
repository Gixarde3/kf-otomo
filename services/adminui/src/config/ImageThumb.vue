<script setup lang="ts">
import { ref, watch } from 'vue'

import { imageObjectUrl } from '@/api/config'
import { isImageHash } from '@/config/images'

/**
 * An image Config stores, drawn from its hash (design/17 UI-33).
 *
 * Display only. The bytes are fetched with the staff token and shown through a
 * `blob:` URL (see `imageObjectUrl`), so the CSP is unchanged. While loading, with
 * no value, or when Config has no image under the hash, it draws an empty square of
 * the same size, so a row of icons never shifts as they arrive. A value that is not
 * a hash at all is never requested: the schema reports it.
 */

const props = withDefaults(defineProps<{ value: unknown; size?: number; alt?: string }>(), {
  size: 28,
  alt: '',
})

const url = ref<string | null>(null)
const failed = ref(false)

watch(
  () => props.value,
  (value) => {
    url.value = null
    failed.value = false
    if (!isImageHash(value)) return
    imageObjectUrl(value).then(
      (next) => {
        if (props.value === value) url.value = next
      },
      () => {
        if (props.value === value) failed.value = true
      },
    )
  },
  { immediate: true },
)
</script>

<template>
  <img
    v-if="url !== null"
    class="image-thumb"
    :src="url"
    :alt="alt"
    :width="size"
    :height="size"
    data-testid="image-thumb"
  />
  <span
    v-else
    class="image-thumb image-thumb--empty"
    :class="{ 'image-thumb--missing': failed || (value !== undefined && !isImageHash(value)) }"
    :style="{ width: `${size}px`, height: `${size}px` }"
    :title="failed ? 'Config has no image with this hash' : undefined"
    role="img"
    :aria-label="alt || undefined"
    :aria-hidden="alt === '' ? 'true' : undefined"
  />
</template>

<style scoped>
.image-thumb {
  border-radius: 4px;
  display: inline-block;
  flex: none;
  object-fit: contain;
  vertical-align: middle;
}

.image-thumb--empty {
  background: var(--ds-surface-raised);
  border: 1px dashed var(--ds-border);
  box-sizing: border-box;
}

.image-thumb--missing {
  border-color: var(--ds-danger);
}
</style>
