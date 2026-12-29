<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, ref } from 'vue'

import { EmptyState } from '@/components/ui'
import { useEnvironmentStore } from '@/stores/environment'

/**
 * What takes the page's place when the environment on screen cannot be trusted or cannot
 * be reached. Neither covers the header, so the switcher still works: choosing the other
 * environment is never blocked by a problem with this one.
 *
 *  - A mismatch: the server says it is not the environment that was chosen. The page is
 *    blocked outright and nothing can be changed; the only way on is to open an
 *    environment that is what it says it is.
 *  - Unreachable: the relay could not reach the environment (usually the tunnel is down).
 *    The page says since when, and offers a retry.
 */

const env = useEnvironmentStore()
const retrying = ref(false)

const sinceText = computed(() => {
  const at = env.unreachable?.since
  if (at === undefined || Number.isNaN(at.getTime())) return ''
  return at.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
})

const localEntry = computed(() => env.entries.find((entry) => entry.local) ?? null)

async function retry(): Promise<void> {
  if (retrying.value) return
  retrying.value = true
  try {
    await env.verify()
    // Answering again means the pages that failed can load: start them over.
    if (env.unreachable === null && env.verification === 'ok') window.location.reload()
  } finally {
    retrying.value = false
  }
}
</script>

<template>
  <section
    v-if="env.mismatch !== null"
    class="envguard envguard--mismatch"
    role="alert"
    data-testid="environment-mismatch"
  >
    <h2 class="envguard__title">This page is not showing what you chose</h2>
    <p>
      You chose <strong>{{ env.mismatch.chosen }}</strong
      >, but the server that answered says it is <strong>{{ env.mismatch.reported }}</strong> ({{
        env.mismatch.reportedName
      }}). Nothing can be changed here until that is sorted out, so a change cannot land in the
      wrong place.
    </p>
    <p>Ask whoever looks after the servers to check the list of environments.</p>
    <IonButton v-if="localEntry !== null" fill="outline" @click="env.switchTo(localEntry.name)">
      Go to {{ localEntry.label }}
    </IonButton>
  </section>

  <section
    v-else-if="env.unreachable !== null"
    class="envguard"
    role="status"
    data-testid="environment-unreachable"
  >
    <EmptyState
      :title="`${env.label} is unreachable${sinceText === '' ? '' : ` since ${sinceText}`}`"
      detail="The connection to it is down. Check the tunnel, then try again. The other environment is not affected."
    >
      <template #actions>
        <IonButton :disabled="retrying" data-testid="environment-retry" @click="retry">
          Try again
        </IonButton>
      </template>
    </EmptyState>
  </section>
</template>

<style scoped>
.envguard {
  background: var(--ds-bg);
  flex: 1 1 auto;
  padding: var(--ds-space-6) var(--ds-space-5);
}

.envguard--mismatch {
  border-top: 4px solid var(--ds-danger);
  color: var(--ds-text);
}

.envguard__title {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-lg);
  margin: 0 0 var(--ds-space-3);
}
</style>
