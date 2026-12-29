<script setup lang="ts">
import { computed } from 'vue'

import ConfirmActionDialog from '@/admin/ConfirmActionDialog.vue'
import { PRODUCTION_WORD, plainName, type EnvironmentProfile } from '@/shell/environment'
import { answerConfirmation, waitingConfirmation } from '@/shell/mutationGate'

/**
 * The dialog a change in a production environment waits behind (`@/shell/mutationGate`).
 *
 * It is the console's one confirmation modal with the word `production` as its gate, so it
 * behaves like the LIVE confirmations elsewhere: the button stays locked until the word is
 * typed exactly, and the dialog names the environment and what is about to be sent.
 */

const waiting = waitingConfirmation()

const plain = computed(() =>
  waiting.value === null ? '' : plainName(waiting.value.environmentPlain as EnvironmentProfile),
)

const title = computed(() => (waiting.value === null ? '' : `Change ${plain.value}?`))

const message = computed(() =>
  waiting.value === null
    ? ''
    : `You are about to make a change to ${waiting.value.environmentLabel}. Changes here reach real players.`,
)
</script>

<template>
  <ConfirmActionDialog
    :is-open="waiting !== null"
    :title="title"
    :message="message"
    confirm-label="Make the change"
    danger
    :require-text="PRODUCTION_WORD"
    confirm-test-id="environment-confirm"
    @confirm="answerConfirmation(true)"
    @cancel="answerConfirmation(false)"
  >
    <p v-if="waiting !== null" class="envconfirm__what" data-testid="environment-confirm-what">
      Environment: <strong>{{ waiting.environmentLabel }}</strong
      ><br />
      Request: <code>{{ waiting.method }} {{ waiting.path }}</code>
    </p>
  </ConfirmActionDialog>
</template>

<style scoped>
.envconfirm__what {
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-3) 0 0;
}
</style>
