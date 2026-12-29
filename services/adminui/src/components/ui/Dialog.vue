<script setup lang="ts">
import { IonModal } from '@ionic/vue'

/**
 * The modal every confirmation and form in the console opens in.
 *
 * Eleven dialogs each built their own IonModal, header, body padding and button
 * row. This is that shell once: a title, a body, and an `actions` row that sits at
 * the bottom right with the same spacing everywhere. Ionic provides the focus
 * trap, the Escape key and the backdrop; this adds the sizes and one rule about
 * leaving.
 *
 * The panel is a column of three parts: a header that never shrinks, a body that
 * scrolls, and, when there are actions, a footer that stays put. So a tall dialog
 * (the grant dialog on LIVE, with its type-to-confirm box) keeps its title at the
 * top and its buttons in view, and only the middle scrolls. The header is plain
 * markup rather than Ionic's header and toolbar, which are styled by page-level
 * rules and collapsed to nothing in this layout.
 *
 * While `busy` the dialog cannot be dismissed by the backdrop or Escape, because a
 * request is in flight and closing would leave the person not knowing whether it
 * happened. The page owns `open`, and `close` is asked for rather than taken.
 *
 *   <Dialog :open="open" title="Roll back release" size="sm" :busy="pending" @close="open = false">
 *     <p>...</p>
 *     <template #actions>
 *       <IonButton fill="clear" @click="open = false">Cancel</IonButton>
 *       <IonButton color="danger" @click="confirm">Roll back</IonButton>
 *     </template>
 *   </Dialog>
 */

withDefaults(
  defineProps<{
    open: boolean
    title: string
    size?: 'sm' | 'md' | 'lg'
    busy?: boolean
  }>(),
  { size: 'md', busy: false },
)

const emit = defineEmits<{ close: [] }>()
</script>

<template>
  <IonModal
    :is-open="open"
    :backdrop-dismiss="!busy"
    :keyboard-close="!busy"
    class="ds-dialog"
    :class="`ds-dialog--${size}`"
    @did-dismiss="emit('close')"
  >
    <div class="ds-dialog__panel">
      <header class="ds-dialog__header">
        <h2 class="ds-dialog__title" data-testid="dialog-title">{{ title }}</h2>
      </header>
      <div class="ds-dialog__body" data-testid="dialog-body">
        <slot />
      </div>
      <footer v-if="$slots.actions" class="ds-dialog__footer" data-testid="dialog-actions">
        <slot name="actions" />
      </footer>
    </div>
  </IonModal>
</template>

<style>
/* Unscoped: the modal's size is set through custom properties on the ion-modal
   element, which is outside this component's scoped attribute. */
ion-modal.ds-dialog {
  --border-radius: var(--ds-radius-lg);
  --height: auto;
  --max-height: min(90vh, 52rem);
  --width: var(--ds-dialog-width-md);
  --box-shadow: var(--ds-shadow-2);
}

ion-modal.ds-dialog--sm {
  --width: var(--ds-dialog-width-sm);
}

ion-modal.ds-dialog--lg {
  --width: var(--ds-dialog-width-lg);
}

.ds-dialog__panel {
  background: var(--ds-surface);
  color: var(--ds-text);
  display: flex;
  flex-direction: column;
  /* The modal's own cap, so the body (not the whole dialog) is what scrolls. */
  max-height: min(90vh, 52rem);
  min-height: 0;
  width: 100%;
}

.ds-dialog__header {
  border-bottom: 1px solid var(--ds-border);
  flex: none;
  min-height: 3.25rem;
  padding: var(--ds-space-4) var(--ds-space-5) var(--ds-space-3);
}

.ds-dialog__title {
  color: var(--ds-text);
  font-size: var(--ds-font-size-lg);
  line-height: var(--ds-line-height-tight);
  margin: 0;
}

.ds-dialog__body {
  flex: 1 1 auto;
  min-height: 0;
  overflow-y: auto;
  padding: var(--ds-space-4) var(--ds-space-5);
}

/* Sticky: always in view, whatever the body's height. */
.ds-dialog__footer {
  background: var(--ds-surface);
  border-top: 1px solid var(--ds-border);
  display: flex;
  flex: none;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  justify-content: flex-end;
  padding: var(--ds-space-3) var(--ds-space-5);
}
</style>
