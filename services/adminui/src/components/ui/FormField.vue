<script setup lang="ts">
import { computed, useId } from 'vue'

/**
 * A label, a control, a hint and an error, wired together.
 *
 * The part that is easy to get wrong by hand is the accessibility wiring: the
 * label must point at the control, and the hint and the error must be announced
 * with it. This generates the ids once and hands the control what it needs through
 * the slot, so a page cannot forget `aria-describedby`:
 *
 *   <FormField label="Reason" hint="Shown in the audit log." :error="problem" required
 *              v-slot="{ id, describedBy, invalid }">
 *     <TextInput :id="id" v-model="reason" :aria-describedby="describedBy"
 *                :aria-invalid="invalid" />
 *   </FormField>
 *
 * An error replaces nothing: the hint stays, because the person still needs it
 * to fix the problem. The error is announced politely as it appears.
 */

const props = defineProps<{
  label: string
  hint?: string
  /** A problem with the current value. Empty or absent means there is none. */
  error?: string | null
  required?: boolean
}>()

const id = useId()
const hintId = `${id}-hint`
const errorId = `${id}-error`

const hasError = computed(() => typeof props.error === 'string' && props.error !== '')
const describedBy = computed(() => {
  const parts: string[] = []
  if (props.hint !== undefined && props.hint !== '') parts.push(hintId)
  if (hasError.value) parts.push(errorId)
  return parts.length > 0 ? parts.join(' ') : undefined
})
</script>

<template>
  <div class="field">
    <label :for="id" class="field__label">
      {{ label }}
      <span v-if="required" class="field__required" aria-hidden="true">*</span>
      <span v-if="required" class="field__sr">(required)</span>
    </label>
    <slot :id="id" :described-by="describedBy" :invalid="hasError" />
    <p v-if="hint !== undefined && hint !== ''" :id="hintId" class="field__hint">{{ hint }}</p>
    <p v-if="hasError" :id="errorId" class="field__error" aria-live="polite">{{ error }}</p>
  </div>
</template>

<style scoped>
.field {
  display: flex;
  flex-direction: column;
  gap: var(--ds-space-1);
}

.field__label {
  color: var(--ds-text);
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
}

.field__required {
  color: var(--ds-danger);
  margin-left: var(--ds-space-1);
}

.field__sr {
  border: 0;
  clip: rect(0 0 0 0);
  height: 1px;
  margin: -1px;
  overflow: hidden;
  padding: 0;
  position: absolute;
  white-space: nowrap;
  width: 1px;
}

.field__hint,
.field__error {
  font-size: var(--ds-font-size-sm);
  line-height: var(--ds-line-height-normal);
  margin: 0;
}

.field__hint {
  color: var(--ds-text-muted);
}

.field__error {
  color: var(--ds-danger);
}
</style>
