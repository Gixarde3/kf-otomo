<script setup lang="ts">
import type { FailureMessage } from '@/api/messages'
import EmptyState from '@/components/ui/EmptyState.vue'
import ErrorPanel from '@/components/ui/ErrorPanel.vue'
import ForbiddenState from '@/components/ui/ForbiddenState.vue'
import LoadingState from '@/components/ui/LoadingState.vue'

/**
 * What a data view shows, decided in one place.
 *
 * Every view that loads something used to carry its own `v-if loading / v-else-if
 * failure / v-else-if empty / v-else` ladder, with its own spinner CSS, and each
 * copy was free to get the order or the wording slightly different. This is that
 * ladder once, in a fixed order:
 *
 *   loading   -> LoadingState   (never the content, never a placeholder of it)
 *   forbidden -> ForbiddenState (fixed wording; the server's words are dropped)
 *   failure   -> ErrorPanel     (with a retry)
 *   empty     -> EmptyState     (a successful answer that held nothing)
 *   otherwise -> the default slot
 *
 * The default slot is rendered only in the last case, so content can never appear
 * beside, or under, a refusal. That is the property that matters for a role that
 * may not read the data: a 403 is not an empty list, and a view mid-reload does
 * not keep showing the previous answer.
 *
 * `empty` is only meaningful once a request has succeeded, which is why it comes
 * after the failure branches: an unauthorised role must meet the refusal, never
 * "Nothing recorded".
 */

withDefaults(
  defineProps<{
    loading?: boolean
    failure?: FailureMessage | null
    /** The request succeeded and returned nothing. */
    empty?: boolean
    loadingLabel?: string
    emptyTitle?: string
    emptyDetail?: string
    retryLabel?: string
  }>(),
  {
    loading: false,
    failure: null,
    empty: false,
    loadingLabel: 'Loading...',
    emptyTitle: 'Nothing to show',
    emptyDetail: undefined,
    retryLabel: 'Try again',
  },
)

const emit = defineEmits<{ retry: [] }>()
</script>

<template>
  <LoadingState v-if="loading" :label="loadingLabel" />
  <ForbiddenState v-else-if="failure?.forbidden === true" :request-id="failure.reference" />
  <ErrorPanel
    v-else-if="failure !== null"
    :message="failure.summary"
    :detail="failure.detail"
    :request-id="failure.reference"
    :retry-label="retryLabel"
    @retry="emit('retry')"
  />
  <EmptyState v-else-if="empty" :title="emptyTitle" :detail="emptyDetail">
    <template v-if="$slots['empty-actions']" #actions>
      <slot name="empty-actions" />
    </template>
  </EmptyState>
  <slot v-else />
</template>
