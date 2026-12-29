<script setup lang="ts">
import { computed } from 'vue'

import type { ClassOutcome, Decision, MaintenancePreview } from '@/api/ops'
import { FormField, SelectInput, StatusBadge } from '@/components/ui'
import type { StatusKind } from '@/components/ui'

/**
 * What the window would do, class by class, at a moment the operator picks.
 *
 * Every row is the service's own answer (`POST /api/admin/ops/preview`), made by the code
 * the enforcers run, so this table cannot promise something the game then does not do.
 * Nothing here is worked out in the browser: a scheduled window is `off` until it starts,
 * and only the service knows what "starts" means to two enforcers twenty seconds apart.
 *
 * The moment matters because a scheduled window is mostly not in force. Previewing "now"
 * for next Tuesday's window would show an open game and look like a bug, so the operator
 * chooses: the warning period, the window itself, or the moment after it ends.
 */

export interface Moment {
  value: string
  label: string
}

const moment = defineModel<string>('moment', { required: true })

const props = defineProps<{
  state: 'idle' | 'loading' | 'ready' | 'refused'
  preview: MaintenancePreview | null
  /** Why the preview could not be drawn, when it could not. */
  refusal: string
  moments: Moment[]
  /** The notice players are shown, so it is read here in the place the window is judged. */
  title: string
  message: string
}>()

const MODE_LABEL = {
  off: 'The game is open',
  warning: 'Players are warned, nothing is blocked',
  hard: 'Players are blocked',
} as const

const modeStatus = computed<StatusKind>(() => {
  switch (props.preview?.effectiveMode) {
    case 'hard':
      return 'danger'
    case 'warning':
      return 'warn'
    default:
      return 'ok'
  }
})

const login = computed<ClassOutcome | null>(
  () => props.preview?.classes.find((entry) => entry.name === 'auth.login') ?? null,
)

const noticeShown = computed(() => props.preview !== null && props.preview.effectiveMode !== 'off')

const DECISION_STATUS: Record<Decision, StatusKind> = {
  allow: 'ok',
  warn: 'warn',
  block: 'danger',
}

const DECISION_LABEL: Record<Decision, string> = {
  allow: 'Allowed',
  warn: 'Allowed, with a warning',
  block: 'Denied',
}

/** The service's rule, in words an operator reads. */
function why(row: ClassOutcome, mode: string): string {
  switch (row.rule) {
    case 'always_exempt':
      return 'No window blocks this class.'
    case 'staff_bypass':
      return 'Staff are never blocked.'
    case 'hard_maintenance':
      return row.name === 'auth.login'
        ? 'New logins are blocked while the window is on.'
        : 'Blocked by the window.'
    case 'warning':
      return mode === 'hard' ? 'Exempt: stays open, with a warning.' : 'Warned, not blocked.'
    default:
      return mode === 'off' ? 'No window is in force at this moment.' : 'Not affected.'
  }
}
</script>

<template>
  <div class="preview" data-testid="maintenance-preview">
    <FormField v-slot="{ id }" label="Show me what happens">
      <SelectInput
        :id="id"
        v-model="moment"
        :disabled="moments.length < 2"
        data-testid="maintenance-moment"
      >
        <option v-for="option in moments" :key="option.value" :value="option.value">
          {{ option.label }}
        </option>
      </SelectInput>
    </FormField>

    <!-- The notice is the operator's own text, so it is drawn at once, not after the answer. -->
    <div class="preview__notice" data-testid="maintenance-preview-notice">
      <p class="preview__title">{{ title || 'Maintenance' }}</p>
      <p class="preview__message">{{ message || 'The message players read goes here.' }}</p>
    </div>

    <p v-if="state === 'loading'" class="preview__note" aria-live="polite">Working it out...</p>
    <p
      v-else-if="state === 'refused'"
      class="preview__refused"
      role="alert"
      data-testid="maintenance-preview-refused"
    >
      {{ refusal }}
    </p>
    <p v-else-if="state === 'idle'" class="preview__note" data-testid="maintenance-preview-idle">
      Fix the highlighted fields to see the preview.
    </p>

    <template v-else-if="preview !== null">
      <p class="preview__mode">
        <StatusBadge :status="modeStatus" data-testid="maintenance-preview-mode">
          {{ MODE_LABEL[preview.effectiveMode] }}
        </StatusBadge>
        <span class="preview__at"
          >at
          {{
            preview.at
              .replace(/\.\d+Z$/, 'Z')
              .replace('T', ' ')
              .replace('Z', ' UTC')
          }}</span
        >
      </p>

      <p v-if="login !== null" class="preview__login" data-testid="maintenance-preview-login">
        <strong>New logins:</strong>
        {{
          login.decision === 'block'
            ? 'refused. Players already in a match are not kicked.'
            : 'still work.'
        }}
      </p>

      <p v-if="!noticeShown" class="preview__note" data-testid="maintenance-preview-unseen">
        Players do not see this notice at this moment, because no window is in force. It is shown
        here so you can read it before turning the gate on.
      </p>

      <table class="preview__table" data-testid="maintenance-classes">
        <thead>
          <tr>
            <th scope="col">Route class</th>
            <th scope="col">Players get</th>
            <th scope="col">Why</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="row in preview.classes" :key="row.name" :data-testid="`outcome-${row.name}`">
            <th scope="row">
              <span class="preview__class">{{ row.name }}</span>
              <span v-if="row.bound.length > 0" class="preview__routes">
                {{ row.bound.join(' · ') }}
              </span>
            </th>
            <td>
              <StatusBadge
                :status="DECISION_STATUS[row.decision]"
                small
                :data-decision="row.decision"
              >
                {{ DECISION_LABEL[row.decision] }}
              </StatusBadge>
            </td>
            <td class="preview__why">{{ why(row, preview.effectiveMode) }}</td>
          </tr>
        </tbody>
      </table>
    </template>
  </div>
</template>

<style scoped>
.preview {
  display: grid;
  gap: var(--ds-space-3);
}

.preview__note {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.preview__refused {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.preview__mode {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  margin: 0;
}

.preview__at {
  color: var(--ds-text-muted);
  font-family: var(--ds-font-mono);
  font-size: var(--ds-font-size-xs);
}

.preview__login {
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.preview__notice {
  background: var(--ds-bg);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-md);
  padding: var(--ds-space-3) var(--ds-space-4);
  text-align: center;
}

.preview__title {
  font-size: var(--ds-font-size-lg);
  font-weight: 600;
  margin: 0 0 var(--ds-space-1);
}

.preview__message {
  color: var(--ds-text-muted);
  margin: 0;
  overflow-wrap: anywhere;
}

.preview__table {
  border-collapse: collapse;
  font-size: var(--ds-font-size-sm);
  width: 100%;
}

.preview__table th,
.preview__table td {
  border-top: 1px solid var(--ds-border);
  padding: var(--ds-space-2);
  text-align: left;
  vertical-align: top;
}

.preview__table thead th {
  border-top: 0;
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
  font-weight: 600;
}

.preview__class {
  display: block;
  font-family: var(--ds-font-mono);
  font-weight: 500;
}

.preview__routes {
  color: var(--ds-text-muted);
  display: block;
  font-size: var(--ds-font-size-xs);
  font-weight: 400;
  overflow-wrap: anywhere;
}

.preview__why {
  color: var(--ds-text-muted);
}
</style>
