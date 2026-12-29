<script setup lang="ts">
import { IonButton, IonSpinner } from '@ionic/vue'
import { computed, ref, watch } from 'vue'

import { Dialog, TextInput } from '@/components/ui'

/**
 * The console's one confirmation modal.
 *
 * Friction scales with risk (principle 5): a medium action gets a plain
 * confirmation that states the consequence; a severe one on LIVE adds
 * type-to-confirm. Pass `requireText` ("live") and the confirm button stays
 * disabled until that word is typed exactly.
 *
 * Two rules every caller gets for free:
 * - the confirm button is labelled with the action ("Close the game"), never
 *   "OK", so `confirmLabel` is required;
 * - while `pending` the modal cannot be dismissed, because a request is in flight.
 *
 * The consequence is the `message` or, when it needs a list, the default slot.
 */

const props = withDefaults(
  defineProps<{
    isOpen: boolean
    title: string
    message?: string
    /** The action, as a verb phrase: "Roll back", "Reset MFA". Never "OK". */
    confirmLabel: string
    /** Paint the confirm button as destructive. */
    danger?: boolean
    pending?: boolean
    /** The word to type before the action unlocks; omit for a plain confirmation. */
    requireText?: string
    /** Lets a page keep its own test id on the confirm button. */
    confirmTestId?: string
  }>(),
  {
    message: undefined,
    danger: false,
    pending: false,
    requireText: undefined,
    confirmTestId: 'confirm-dialog-confirm',
  },
)

const emit = defineEmits<{ confirm: []; cancel: [] }>()

const typed = ref('')

// A fresh gate every time the dialog opens: a word typed for the last action
// must not unlock the next one.
watch(
  () => props.isOpen,
  (open) => {
    if (open) typed.value = ''
  },
)

const unlocked = computed(
  () => props.requireText === undefined || typed.value.trim() === props.requireText,
)

function confirm(): void {
  if (!props.pending && unlocked.value) emit('confirm')
}
</script>

<template>
  <Dialog
    :open="isOpen"
    :title="title"
    size="sm"
    :busy="pending"
    data-testid="confirm-dialog"
    @close="emit('cancel')"
  >
    <p v-if="message !== undefined" class="confirm__message" data-testid="confirm-dialog-message">
      {{ message }}
    </p>
    <slot />

    <label v-if="requireText !== undefined" class="confirm__gate">
      <span>
        Type <code>{{ requireText }}</code> to confirm
      </span>
      <TextInput
        v-model="typed"
        type="text"
        autocomplete="off"
        autocapitalize="off"
        spellcheck="false"
        :aria-label="`Type ${requireText} to confirm`"
        :disabled="pending"
        data-testid="confirm-dialog-typed"
        @keydown.enter.prevent="confirm"
      />
    </label>

    <template #actions>
      <IonButton
        fill="clear"
        color="medium"
        type="button"
        :disabled="pending"
        @click="emit('cancel')"
      >
        Cancel
      </IonButton>
      <IonButton
        :color="danger ? 'danger' : 'primary'"
        :disabled="pending || !unlocked"
        :data-testid="confirmTestId"
        @click="confirm"
      >
        <IonSpinner v-if="pending" name="dots" />
        <span v-else>{{ confirmLabel }}</span>
      </IonButton>
    </template>
  </Dialog>
</template>

<style scoped>
.confirm__message {
  margin: 0;
}

.confirm__gate {
  display: flex;
  flex-direction: column;
  font-size: var(--ds-font-size-sm);
  gap: var(--ds-space-1);
  margin-top: var(--ds-space-4);
}
</style>
