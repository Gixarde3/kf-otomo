<script setup lang="ts">
import { IonButton, IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, ref } from 'vue'
import { RouterLink } from 'vue-router'

import {
  DataTable,
  Dialog,
  EmptyState,
  FormField,
  PageHeader,
  Panel,
  SelectInput,
  StatusBadge,
  StatusDot,
  TextArea,
  TextInput,
} from '@/components/ui'
import type { DataTableColumn, StatusKind } from '@/components/ui'
import { useToast } from '@/composables/useToast'

/**
 * Every shared component on one page, in each of its states.
 *
 * This exists for the visual review: a screen that adopts the design system can be
 * compared against what each piece is supposed to look like, in both themes and at
 * laptop width, without having to reach the state in a real flow first (a field
 * with an error, a dialog that is open, an error toast).
 *
 * It is registered only in mock mode (`npm run dev:mock`), so it is not in a
 * production build and nothing links to it. Open it at `/admin/styleguide`.
 */

const toast = useToast()

const statuses: StatusKind[] = ['ok', 'warn', 'danger', 'info', 'neutral']

const name = ref('')
const reason = ref('')
const channel = ref('dev')
const notes = ref('')
const nameError = computed(() => (name.value.trim() === '' ? 'A name is required.' : null))

const dialogOpen = ref(false)
const confirmOpen = ref(false)
const busy = ref(false)

function confirmSlowly(): void {
  busy.value = true
  setTimeout(() => {
    busy.value = false
    confirmOpen.value = false
    toast.success('Release rolled back.')
  }, 1500)
}

interface Row {
  id: string
  name: string
  state: StatusKind
  label: string
  revision: number
}

const columns: DataTableColumn[] = [
  { key: 'name', label: 'Namespace' },
  { key: 'state', label: 'State' },
  { key: 'revision', label: 'Revision', align: 'end' },
]

const rows: Row[] = [
  { id: 'a', name: 'balance.weapons', state: 'ok', label: 'published', revision: 12 },
  { id: 'b', name: 'ui.presentation', state: 'warn', label: 'unpublished changes', revision: 7 },
  { id: 'c', name: 'server.tuning', state: 'neutral', label: 'draft', revision: 2 },
]

function rowKey(row: unknown): string {
  return (row as Row).id
}
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <IonMenuButton slot="start" />
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page">
        <PageHeader
          title="Style guide"
          subtitle="The shared components in each state. Mock mode only."
        >
          <template #actions>
            <RouterLink class="guide__link" to="/sandbox">Sample screens in the sandbox</RouterLink>
          </template>
        </PageHeader>

        <div class="guide">
          <Panel title="Status badge">
            <div class="guide__row" data-testid="guide-badges">
              <StatusBadge v-for="status in statuses" :key="status" :status="status">
                {{ status }}
              </StatusBadge>
              <StatusBadge status="warn" small>small</StatusBadge>
            </div>
            <p class="guide__note">
              A pill for a label that is the point. <StatusDot status="ok" label="StatusDot" />
              is the quieter form for a table cell.
            </p>
          </Panel>

          <Panel title="Form fields">
            <div class="guide__form">
              <FormField
                v-slot="{ id, describedBy, invalid }"
                label="Namespace name"
                hint="Lowercase, dot separated."
                :error="nameError"
                required
              >
                <TextInput
                  :id="id"
                  v-model="name"
                  :aria-describedby="describedBy"
                  :aria-invalid="invalid"
                  placeholder="balance.weapons"
                />
              </FormField>

              <FormField v-slot="{ id, describedBy }" label="Channel">
                <SelectInput :id="id" v-model="channel" :aria-describedby="describedBy">
                  <option value="dev">dev</option>
                  <option value="staging">staging</option>
                  <option value="live">live</option>
                </SelectInput>
              </FormField>

              <FormField v-slot="{ id, describedBy }" label="Reason" hint="Shown in the audit log.">
                <TextInput :id="id" v-model="reason" :aria-describedby="describedBy" />
              </FormField>

              <FormField v-slot="{ id }" label="Notes">
                <TextArea :id="id" v-model="notes" rows="3" />
              </FormField>

              <FormField v-slot="{ id }" label="Disabled field">
                <TextInput :id="id" model-value="Read only for this role" disabled />
              </FormField>
            </div>
          </Panel>

          <Panel title="Table" :padding="false">
            <DataTable :columns="columns" :rows="rows" :row-key="rowKey">
              <template #cell-state="{ row }">
                <StatusBadge :status="(row as Row).state" small>{{
                  (row as Row).label
                }}</StatusBadge>
              </template>
            </DataTable>
          </Panel>

          <Panel title="Empty state">
            <EmptyState title="No announcements yet" detail="A live_ops operator can write one.">
              <template #actions>
                <IonButton>Write announcement</IonButton>
              </template>
            </EmptyState>
          </Panel>

          <Panel title="Dialog">
            <div class="guide__row">
              <IonButton @click="dialogOpen = true">Open a form dialog</IonButton>
              <IonButton color="danger" @click="confirmOpen = true">Open a confirmation</IonButton>
            </div>
          </Panel>

          <Panel title="Toast">
            <div class="guide__row">
              <IonButton fill="outline" @click="toast.success('Draft saved.')">Success</IonButton>
              <IonButton fill="outline" @click="toast.info('Copied to the clipboard.')">
                Info
              </IonButton>
              <IonButton fill="outline" @click="toast.warn('This release is not on live yet.')">
                Warning
              </IonButton>
              <IonButton
                fill="outline"
                color="danger"
                @click="toast.error('Could not save: someone else saved this draft first.')"
              >
                Error
              </IonButton>
            </div>
          </Panel>
        </div>
      </div>
    </IonContent>

    <Dialog :open="dialogOpen" title="Create namespace" @close="dialogOpen = false">
      <FormField v-slot="{ id }" label="Name" hint="Lowercase, dot separated." required>
        <TextInput :id="id" v-model="name" />
      </FormField>
      <template #actions>
        <IonButton fill="clear" color="medium" @click="dialogOpen = false">Cancel</IonButton>
        <IonButton @click="dialogOpen = false">Create</IonButton>
      </template>
    </Dialog>

    <Dialog
      :open="confirmOpen"
      title="Roll back release"
      size="sm"
      :busy="busy"
      @close="confirmOpen = false"
    >
      <p>
        This rolls the channel back to the previous release. While it runs the dialog cannot be
        dismissed.
      </p>
      <template #actions>
        <IonButton fill="clear" color="medium" :disabled="busy" @click="confirmOpen = false">
          Cancel
        </IonButton>
        <IonButton color="danger" :disabled="busy" @click="confirmSlowly">
          {{ busy ? 'Rolling back...' : 'Roll back' }}
        </IonButton>
      </template>
    </Dialog>
  </IonPage>
</template>

<style scoped>
.guide {
  align-items: start;
  display: grid;
  gap: var(--ds-space-4);
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 26rem), 1fr));
}

.guide__link {
  color: var(--ds-accent);
  font-size: var(--ds-font-size-sm);
}

.guide__row {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
}

.guide__form {
  display: grid;
  gap: var(--ds-space-3);
}

.guide__note {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-3) 0 0;
}
</style>
