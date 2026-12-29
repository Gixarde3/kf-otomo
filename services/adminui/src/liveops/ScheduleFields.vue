<script setup lang="ts">
import { computed } from 'vue'

import { FormField, SelectInput, TextInput } from '@/components/ui'
import { utcLabel, withZone, zoneChoices, type MaintenanceForm } from '@/liveops/maintenanceForm'

/**
 * When a window starts and ends, written in the zone the operator thinks in, with the UTC
 * instant that will actually be saved shown under each time.
 *
 * The service stores UTC and compares at one-minute granularity. An operator planning a
 * Tuesday-night window thinks in their own evening, so the fields take that, and the line
 * under each one says what the service will keep. Switching the zone rewrites the two
 * times to the same instants rather than reinterpreting what was typed, so changing it to
 * double-check a window never moves the window.
 */

const form = defineModel<MaintenanceForm>({ required: true })

defineProps<{
  /** The schedule's problem, when it should be shown. */
  error: string | null
  disabled?: boolean
}>()

const zones = computed(() => zoneChoices(form.value.timeZone))
const startUtc = computed(() => utcLabel(form.value.startsAt, form.value.timeZone))
const endUtc = computed(() => utcLabel(form.value.endsAt, form.value.timeZone))

function setZone(zone: string): void {
  form.value = withZone(form.value, zone)
}
</script>

<template>
  <div class="schedule">
    <FormField
      v-slot="{ id, describedBy }"
      label="Time zone"
      hint="The zone you type the times in. The service keeps them in UTC."
    >
      <SelectInput
        :id="id"
        :model-value="form.timeZone"
        :disabled="disabled"
        :aria-describedby="describedBy"
        data-testid="maintenance-zone"
        @update:model-value="setZone"
      >
        <option v-for="zone in zones" :key="zone" :value="zone">{{ zone }}</option>
      </SelectInput>
    </FormField>

    <div class="schedule__pair">
      <FormField
        v-slot="{ id, describedBy, invalid }"
        label="Starts"
        hint="Leave both empty for no schedule."
        :error="error"
      >
        <TextInput
          :id="id"
          v-model="form.startsAt"
          type="datetime-local"
          :disabled="disabled"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="maintenance-starts"
        />
      </FormField>
      <FormField v-slot="{ id, describedBy, invalid }" label="Ends" :error="error">
        <TextInput
          :id="id"
          v-model="form.endsAt"
          type="datetime-local"
          :disabled="disabled"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="maintenance-ends"
        />
      </FormField>
    </div>

    <p v-if="startUtc !== '' || endUtc !== ''" class="schedule__utc" data-testid="maintenance-utc">
      Saved as
      <code v-if="startUtc !== ''">{{ startUtc }}</code>
      <template v-if="startUtc !== '' && endUtc !== ''"> to </template>
      <code v-if="endUtc !== ''">{{ endUtc }}</code>
    </p>
  </div>
</template>

<style scoped>
.schedule {
  display: grid;
  gap: var(--ds-space-3);
}

.schedule__pair {
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: repeat(auto-fit, minmax(10rem, 1fr));
}

.schedule__utc {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.schedule__utc code {
  background: var(--ds-neutral-soft);
  border-radius: var(--ds-radius-sm);
  font-family: var(--ds-font-mono);
  padding: 0 var(--ds-space-1);
}
</style>
