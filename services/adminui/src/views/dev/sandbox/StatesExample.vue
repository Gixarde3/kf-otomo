<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, ref } from 'vue'

import { ApiError } from '@/api/errors'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { DataTable, Panel, StatusBadge, ViewState } from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'

/**
 * Every state a data screen can be in, one click apart, through the same
 * `ViewState` the real screens use.
 *
 * What to look at: the content is never on screen next to a spinner, a refusal or an
 * error; a refusal uses fixed wording and none of the server's own (the fake server
 * message below names a namespace on purpose, and it must not appear); and only a
 * failure offers a retry.
 */

type Choice = 'content' | 'loading' | 'empty' | 'failure' | 'forbidden'

const CHOICES: { key: Choice; label: string }[] = [
  { key: 'content', label: 'Content' },
  { key: 'loading', label: 'Loading' },
  { key: 'empty', label: 'Empty' },
  { key: 'failure', label: 'Failure' },
  { key: 'forbidden', label: 'Forbidden (403)' },
]

const choice = ref<Choice>('content')
const retries = ref(0)

const failure = computed<FailureMessage | null>(() => {
  if (choice.value === 'failure') {
    return describeFailure(
      new ApiError({
        status: 500,
        code: 'internal',
        message: 'upstream config service returned 500',
        requestId: 'req_7f3a91',
      }),
    )
  }
  if (choice.value === 'forbidden') {
    return describeFailure(
      new ApiError({
        status: 403,
        code: 'insufficient_role',
        // Named on purpose: this must never reach the screen.
        message: 'the admin role is required to read namespace server.tuning',
        requestId: 'req_403aa1',
      }),
    )
  }
  return null
})

const columns: DataTableColumn[] = [
  { key: 'name', label: 'Namespace' },
  { key: 'rev', label: 'Revision', align: 'end' },
]
const rows = [
  { name: 'balance.weapons', rev: 12 },
  { name: 'ui.presentation', rev: 7 },
]
</script>

<template>
  <div class="example">
    <Panel title="Pick a state">
      <div class="example__choices" role="group" aria-label="State to show">
        <IonButton
          v-for="option in CHOICES"
          :key="option.key"
          size="small"
          :fill="choice === option.key ? 'solid' : 'outline'"
          :aria-pressed="choice === option.key"
          @click="choice = option.key"
        >
          {{ option.label }}
        </IonButton>
      </div>
      <p class="example__note">
        Retries pressed: <StatusBadge small>{{ retries }}</StatusBadge>
      </p>
    </Panel>

    <Panel title="The screen" :padding="false">
      <ViewState
        :loading="choice === 'loading'"
        :failure="failure"
        :empty="choice === 'empty'"
        loading-label="Loading namespaces..."
        empty-title="No namespaces yet"
        empty-detail="An admin can create the first one."
        @retry="retries += 1"
      >
        <DataTable :columns="columns" :rows="rows" row-key="name" />
      </ViewState>
    </Panel>
  </div>
</template>

<style scoped>
.example {
  display: grid;
  gap: var(--ds-space-4);
}

.example__choices {
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
}

.example__note {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-3) 0 0;
}
</style>
