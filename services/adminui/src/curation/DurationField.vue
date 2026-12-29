<script setup lang="ts">
import { FormField, SelectInput, TextInput } from '@/components/ui'
import { DURATION_UNITS, type DurationDraft, type DurationUnit } from '@/curation/rule'

/** A whole number and a unit (minutes, hours, days): the only spelling the document accepts. */
defineProps<{
  label: string
  hint?: string
  error?: string | null
  disabled?: boolean
  testid: string
}>()

const model = defineModel<DurationDraft>({ required: true })

const UNIT_LABELS: Record<DurationUnit, string> = { m: 'minutes', h: 'hours', d: 'days' }
</script>

<template>
  <FormField v-slot="{ id, describedBy, invalid }" :label="label" :hint="hint" :error="error">
    <div class="duration">
      <TextInput
        :id="id"
        :model-value="model.amount"
        inputmode="numeric"
        autocomplete="off"
        :aria-describedby="describedBy"
        :aria-invalid="invalid"
        :disabled="disabled"
        :data-testid="`${testid}-amount`"
        @update:model-value="model = { ...model, amount: $event }"
      />
      <SelectInput
        :model-value="model.unit"
        :aria-label="`${label} unit`"
        :disabled="disabled"
        :data-testid="`${testid}-unit`"
        @update:model-value="model = { ...model, unit: $event as DurationUnit }"
      >
        <option v-for="u in DURATION_UNITS" :key="u" :value="u">{{ UNIT_LABELS[u] }}</option>
      </SelectInput>
    </div>
  </FormField>
</template>

<style scoped>
.duration {
  display: grid;
  gap: var(--ds-space-2);
  grid-template-columns: minmax(4rem, 1fr) minmax(6rem, 1.5fr);
}
</style>
