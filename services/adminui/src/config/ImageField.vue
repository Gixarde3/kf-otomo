<script setup lang="ts">
import { ref } from 'vue'

import { uploadImage } from '@/api/config'
import { ApiError } from '@/api/errors'
import { useToast } from '@/composables/useToast'
import { IMAGE_ACCEPT, imageAssetName, imageFileProblem, isImageHash } from '@/config/images'
import ImageThumb from '@/config/ImageThumb.vue'

/**
 * The edit control for an `x-otomo-image` value (design/17 UI-33): the thumbnail,
 * a button that uploads one PNG or WebP through Config's asset upload, and one that
 * clears the value. The value written is the uploaded image's hash, so the document
 * holds 64 characters, never the picture.
 *
 * `compact` is the table-cell form: a small thumbnail with icon-sized buttons, and
 * any problem shown as the cell's tooltip rather than below it.
 */

const props = withDefaults(
  defineProps<{
    value: unknown
    label: string
    disabled?: boolean
    compact?: boolean
    dataCell?: string
  }>(),
  { disabled: false, compact: false, dataCell: undefined },
)

const emit = defineEmits<{ 'update:value': [value: unknown]; focus: [] }>()

const toast = useToast()
const input = ref<HTMLInputElement | null>(null)
const busy = ref(false)
const problem = ref<string | null>(null)

function choose(): void {
  if (props.disabled || busy.value) return
  input.value?.click()
}

async function onFile(event: Event): Promise<void> {
  const target = event.target as HTMLInputElement
  const file = target.files?.[0]
  target.value = ''
  if (file === undefined) return

  problem.value = await imageFileProblem(file)
  if (problem.value !== null) {
    report(file.name)
    return
  }

  busy.value = true
  try {
    const { pack } = await uploadImage(imageAssetName(file.name), file)
    emit('update:value', pack.sha256)
  } catch (error) {
    problem.value =
      error instanceof ApiError ? error.message : 'The image could not be uploaded. Try again.'
    report(file.name)
  } finally {
    busy.value = false
  }
}

/**
 * Says why a file was not used. The form shows the problem under the control. A
 * table cell has no room for a sentence, so it also raises a toast naming the
 * cell and the file, and outlines itself until the next upload or clear.
 */
function report(fileName: string): void {
  if (props.compact && problem.value !== null) {
    toast.error(`${props.label}: ${fileName} was not used. ${problem.value}`)
  }
}

function clear(): void {
  problem.value = null
  emit('update:value', undefined)
}
</script>

<template>
  <div
    class="image-field"
    :class="{ 'image-field--compact': compact, 'image-field--problem': problem !== null }"
    :data-problem="problem ?? undefined"
    :title="compact && problem !== null ? problem : undefined"
  >
    <ImageThumb :value="value" :size="compact ? 28 : 64" :alt="label" />
    <template v-if="!disabled">
      <button
        type="button"
        class="image-field__button"
        :disabled="busy"
        :aria-label="`${isImageHash(value) ? 'Replace' : 'Upload'} ${label}`"
        :data-cell="dataCell"
        data-testid="image-upload"
        @click="choose"
        @focus="emit('focus')"
      >
        {{ busy ? '…' : compact ? '↑' : isImageHash(value) ? 'Replace' : 'Upload' }}
      </button>
      <button
        v-if="value !== undefined"
        type="button"
        class="image-field__button"
        :disabled="busy"
        :aria-label="`Remove ${label}`"
        data-testid="image-clear"
        @click="clear"
      >
        {{ compact ? '×' : 'Remove' }}
      </button>
      <input
        ref="input"
        class="image-field__file"
        type="file"
        :accept="IMAGE_ACCEPT"
        tabindex="-1"
        aria-hidden="true"
        data-testid="image-file"
        @change="onFile"
      />
    </template>
    <code v-if="!compact && isImageHash(value)" class="image-field__hash">{{
      value.slice(0, 12)
    }}</code>
    <p v-if="!compact && problem !== null" class="image-field__problem" role="alert">
      {{ problem }}
    </p>
  </div>
</template>

<style scoped>
.image-field {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
}

.image-field--compact {
  flex-wrap: nowrap;
  gap: 4px;
}

.image-field--problem.image-field--compact {
  border-radius: 4px;
  box-shadow: 0 0 0 2px var(--ds-danger);
}

.image-field__button {
  background: none;
  border: 1px solid var(--ds-border);
  border-radius: 4px;
  color: var(--ds-text);
  cursor: pointer;
  font: inherit;
  font-size: var(--ds-font-size-sm);
  padding: 2px 8px;
}

.image-field--compact .image-field__button {
  font-size: var(--ds-font-size-xs);
  padding: 2px 6px;
}

.image-field__file {
  display: none;
}

.image-field__hash {
  color: var(--ds-text-muted);
  font-family: var(--app-font-mono);
  font-size: var(--ds-font-size-xs);
}

.image-field__problem {
  color: var(--ds-danger);
  flex-basis: 100%;
  font-size: var(--ds-font-size-sm);
  margin: 0;
}
</style>
