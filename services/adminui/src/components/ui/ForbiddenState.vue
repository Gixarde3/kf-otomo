<script setup lang="ts">
import CopyableId from '@/components/ui/CopyableId.vue'

/**
 * "The server refused, and nothing here will change that."
 *
 * Shown in place of a page's content when an API call comes back
 * `insufficient_role`, which is the gateway disagreeing with what the SPA's own
 * role check allowed. It is deliberately bare: fixed wording, no server message,
 * no code, nothing read from the response. The server's words for a refusal can
 * name the resource or the policy, and a person who may not read the data must
 * not learn about it from the error. The only thing carried through is the
 * request id, which is what a support conversation needs and says nothing about
 * the data.
 *
 * It is not an `ErrorPanel` because there is no retry: refreshing cannot change a
 * role.
 */

defineProps<{ requestId?: string | null }>()
</script>

<template>
  <div class="forbidden" role="alert" data-testid="state-forbidden">
    <p class="forbidden__title">You do not have access to this</p>
    <p class="forbidden__detail">
      Your role does not include it. Ask an administrator if you need access.
    </p>
    <p v-if="requestId" class="forbidden__reference">
      Reference <CopyableId :value="requestId" label="reference" />
    </p>
  </div>
</template>

<style scoped>
.forbidden {
  background: var(--ds-surface-raised);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-md);
  color: var(--ds-text);
  padding: var(--ds-space-5) var(--ds-space-4);
  text-align: center;
}

.forbidden__title {
  font-size: var(--ds-font-size-md);
  font-weight: 600;
  line-height: var(--ds-line-height-tight);
  margin: 0 0 var(--ds-space-1);
}

.forbidden__detail,
.forbidden__reference {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-1) 0 0;
}
</style>
