<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, onMounted, ref } from 'vue'

import { hasRoleAtLeast } from '@/auth/roles'
import {
  DataTable,
  Dialog,
  FormField,
  Panel,
  SelectInput,
  StatusBadge,
  TextArea,
  TextInput,
  ViewState,
} from '@/components/ui'
import type { DataTableColumn, StatusKind } from '@/components/ui'
import { useToast } from '@/composables/useToast'
import { useSandboxRoles } from '@/views/dev/sandbox/previewRole'
import { sleep } from '@/views/dev/sandbox/fake'

/**
 * An announcements list: a table with status badges, a create and edit dialog, a
 * delete confirmation, and every state the list can be in. Sample only.
 *
 * What to look at: the list loads through the shared loading state, "Clear all" shows
 * the empty state with its way forward, the dialog validates on submit and cannot be
 * dismissed while saving, and the action buttons are absent for a viewer.
 */

type Status = 'draft' | 'scheduled' | 'live' | 'expired'

interface Announcement {
  id: number
  title: string
  body: string
  audience: string
  status: Status
  startsAt: string
}

const SEED: Announcement[] = [
  {
    id: 1,
    title: 'Season 4 starts Friday',
    body: 'New maps, a new weapon tier and a reset ladder.',
    audience: 'all',
    status: 'scheduled',
    startsAt: '2026-10-09 10:00',
  },
  {
    id: 2,
    title: 'Server move complete',
    body: 'Latency should be lower in most regions.',
    audience: 'all',
    status: 'live',
    startsAt: '2026-10-01 09:00',
  },
  {
    id: 3,
    title: 'Welcome back event',
    body: 'Returning players get a bonus pack.',
    audience: 'returning',
    status: 'draft',
    startsAt: '',
  },
  {
    id: 4,
    title: 'Weekend double XP',
    body: 'Ran 20 to 22 September.',
    audience: 'all',
    status: 'expired',
    startsAt: '2026-09-20 00:00',
  },
]

const toast = useToast()
const roles = useSandboxRoles()
const canEdit = computed(() => hasRoleAtLeast(roles.value, 'live_ops'))

const items = ref<Announcement[]>([])
const loading = ref(true)

async function load(restore = false): Promise<void> {
  loading.value = true
  await sleep()
  if (restore) items.value = SEED.map((item) => ({ ...item }))
  loading.value = false
}

onMounted(() => load(true))

function clearAll(): void {
  items.value = []
}

const columns: DataTableColumn[] = [
  { key: 'title', label: 'Title' },
  { key: 'status', label: 'Status' },
  { key: 'audience', label: 'Audience' },
  { key: 'startsAt', label: 'Starts', mono: true },
  { key: 'actions', label: '', align: 'end' },
]

const STATUS_KIND: Record<Status, StatusKind> = {
  live: 'ok',
  scheduled: 'info',
  draft: 'neutral',
  expired: 'warn',
}

/* The create and edit dialog. */
const editing = ref<Announcement | null>(null)
const dialogOpen = ref(false)
const title = ref('')
const body = ref('')
const audience = ref('all')
const attempted = ref(false)
const saving = ref(false)

const titleError = computed(() => {
  if (!attempted.value) return null
  if (title.value.trim() === '') return 'A title is required.'
  if (title.value.length > 80) return 'Keep the title to 80 characters.'
  return null
})
const bodyError = computed(() =>
  attempted.value && body.value.trim() === '' ? 'Write what players should read.' : null,
)

function openDialog(item: Announcement | null): void {
  editing.value = item
  title.value = item?.title ?? ''
  body.value = item?.body ?? ''
  audience.value = item?.audience ?? 'all'
  attempted.value = false
  dialogOpen.value = true
}

async function submit(): Promise<void> {
  attempted.value = true
  if (titleError.value !== null || bodyError.value !== null) return

  saving.value = true
  await sleep()
  saving.value = false

  const existing = editing.value
  if (existing === null) {
    const next = Math.max(0, ...items.value.map((item) => item.id)) + 1
    items.value = [
      {
        id: next,
        title: title.value,
        body: body.value,
        audience: audience.value,
        status: 'draft',
        startsAt: '',
      },
      ...items.value,
    ]
    toast.success('Draft created.')
  } else {
    items.value = items.value.map((item) =>
      item.id === existing.id
        ? { ...item, title: title.value, body: body.value, audience: audience.value }
        : item,
    )
    toast.success('Announcement updated.')
  }
  dialogOpen.value = false
}

/* The delete confirmation. */
const deleting = ref<Announcement | null>(null)
const deletingBusy = ref(false)

async function confirmDelete(): Promise<void> {
  const target = deleting.value
  if (target === null) return
  deletingBusy.value = true
  await sleep()
  deletingBusy.value = false
  items.value = items.value.filter((item) => item.id !== target.id)
  deleting.value = null
  toast.success(`Deleted "${target.title}".`)
}

function rowKey(row: Announcement): number {
  return row.id
}
</script>

<template>
  <div class="example">
    <Panel title="Announcements" :padding="false">
      <template #actions>
        <IonButton fill="clear" :disabled="loading" @click="load(false)">Reload</IonButton>
        <IonButton fill="clear" color="medium" :disabled="loading" @click="clearAll">
          Clear all
        </IonButton>
        <IonButton v-if="canEdit" :disabled="loading" @click="openDialog(null)">
          New announcement
        </IonButton>
      </template>

      <ViewState
        :loading="loading"
        :empty="items.length === 0"
        loading-label="Loading announcements..."
        empty-title="No announcements yet"
        empty-detail="Players see nothing in the news feed."
      >
        <template v-if="canEdit" #empty-actions>
          <IonButton @click="openDialog(null)">Write the first one</IonButton>
        </template>

        <DataTable :columns="columns" :rows="items" :row-key="rowKey">
          <template #cell-status="{ row }">
            <StatusBadge :status="STATUS_KIND[row.status]" small>{{ row.status }}</StatusBadge>
          </template>
          <template #cell-actions="{ row }">
            <template v-if="canEdit">
              <IonButton size="small" fill="clear" @click.stop="openDialog(row)">Edit</IonButton>
              <IonButton size="small" fill="clear" color="danger" @click.stop="deleting = row">
                Delete
              </IonButton>
            </template>
          </template>
        </DataTable>
      </ViewState>
    </Panel>

    <Dialog
      :open="dialogOpen"
      :title="editing === null ? 'New announcement' : 'Edit announcement'"
      :busy="saving"
      @close="dialogOpen = false"
    >
      <form class="example__form" novalidate @submit.prevent="submit">
        <FormField v-slot="{ id, describedBy, invalid }" label="Title" :error="titleError" required>
          <TextInput
            :id="id"
            v-model="title"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
          />
        </FormField>
        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="Message"
          hint="Plain text. Players see it in the news feed."
          :error="bodyError"
          required
        >
          <TextArea
            :id="id"
            v-model="body"
            rows="4"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
          />
        </FormField>
        <FormField v-slot="{ id }" label="Audience">
          <SelectInput :id="id" v-model="audience">
            <option value="all">Everyone</option>
            <option value="new">New players</option>
            <option value="returning">Returning players</option>
          </SelectInput>
        </FormField>
        <div class="example__dialog-actions">
          <IonButton fill="clear" color="medium" :disabled="saving" @click="dialogOpen = false">
            Cancel
          </IonButton>
          <IonButton type="submit" :disabled="saving">
            {{ saving ? 'Saving...' : 'Save' }}
          </IonButton>
        </div>
      </form>
    </Dialog>

    <Dialog
      :open="deleting !== null"
      title="Delete announcement?"
      size="sm"
      :busy="deletingBusy"
      @close="deleting = null"
    >
      <p>"{{ deleting?.title }}" is removed from the feed for everyone.</p>
      <template #actions>
        <IonButton fill="clear" color="medium" :disabled="deletingBusy" @click="deleting = null">
          Cancel
        </IonButton>
        <IonButton color="danger" :disabled="deletingBusy" @click="confirmDelete">
          {{ deletingBusy ? 'Deleting...' : 'Delete' }}
        </IonButton>
      </template>
    </Dialog>
  </div>
</template>

<style scoped>
.example {
  display: grid;
  gap: var(--ds-space-4);
}

.example__form {
  display: grid;
  gap: var(--ds-space-3);
}

.example__dialog-actions {
  display: flex;
  gap: var(--ds-space-2);
  justify-content: flex-end;
  margin-top: var(--ds-space-2);
}
</style>
