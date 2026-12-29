<script setup lang="ts">
import { IonContent, IonHeader, IonMenuButton, IonPage, IonToolbar } from '@ionic/vue'
import { computed, ref, type Component } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'

import { hasRoleAtLeast } from '@/auth/roles'
import { FormField, PageHeader, SelectInput, StatusBadge } from '@/components/ui'
import { useSessionStore } from '@/stores/session'
import { provideSandboxRoles } from '@/views/dev/sandbox/previewRole'
import AnnouncementsExample from '@/views/dev/sandbox/AnnouncementsExample.vue'
import EconomyExample from '@/views/dev/sandbox/EconomyExample.vue'
import PlayersExample from '@/views/dev/sandbox/PlayersExample.vue'
import StatesExample from '@/views/dev/sandbox/StatesExample.vue'

/**
 * Sample screens built from the shared components, running on fake data.
 *
 * The style guide shows each piece alone. This shows them working together the way
 * the live-ops screens use them: a list with its states and a dialog, a lookup with
 * a grant, a filtered table, and every state a data screen can be in. Nothing here is a real screen, nothing reaches an
 * API, and nothing is saved: it is a place to try the visual pass and to judge it
 * at laptop width, in both themes, and as each role.
 *
 * Mock mode only (`npm run dev:mock`), at `/admin/sandbox`, and open to every role: it
 * is in the menu under Developer. Sign in as a viewer to see the read-only version of
 * each screen as that person sees it. A higher role also gets a "Preview as" picker,
 * offering the roles at or below its own, which changes what the sample screens draw
 * and nothing else. The selected example is in the URL (`?example=economy`), like
 * the real pages' state, so a reload keeps it.
 */

interface Example {
  key: string
  label: string
  summary: string
  component: Component
}

const EXAMPLES: Example[] = [
  {
    key: 'announcements',
    label: 'Announcements',
    summary:
      'A list with status badges, a create and edit dialog, a delete confirmation and an empty state.',
    component: AnnouncementsExample,
  },
  {
    key: 'economy',
    label: 'Economy',
    summary: 'A player lookup, balance tiles, a ledger, and a grant dialog that can be refused.',
    component: EconomyExample,
  },
  {
    key: 'players',
    label: 'Players',
    summary: 'Filters over a table, status badges, and a search that finds nothing.',
    component: PlayersExample,
  },
  {
    key: 'states',
    label: 'States',
    summary: 'Loading, empty, failure and a 403, through the same component the real screens use.',
    component: StatesExample,
  },
]

const route = useRoute()
const router = useRouter()

const current = computed(
  () => EXAMPLES.find((example) => example.key === route.query.example) ?? EXAMPLES[0],
)

function select(key: string): void {
  void router.replace({ query: { ...route.query, example: key } })
}

/**
 * The role the sample screens act as: the signed-in one, or a lower one to see what
 * that role is shown. Provided to every example through `previewRole`.
 */
const store = useSessionStore()
const preview = ref('actual')
const previewRoles = computed<readonly string[]>(() =>
  preview.value === 'actual' ? store.roles : [preview.value],
)
provideSandboxRoles(previewRoles)

/**
 * The roles this session may preview as: its own and the ones below it. A viewer has
 * none below, so it gets no picker and simply sees the screens as a viewer does; a
 * higher role is never offered, so the picker cannot show a screen more than the
 * session could do for real.
 */
const previewChoices = computed(() =>
  (['viewer', 'live_ops', 'admin'] as const).filter((role) => hasRoleAtLeast(store.roles, role)),
)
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
          title="Sandbox"
          subtitle="Sample screens on fake data. Nothing is saved or sent."
        >
          <template #actions>
            <StatusBadge status="warn">not a real screen</StatusBadge>
            <RouterLink class="sandbox__link" to="/styleguide">Component style guide</RouterLink>
          </template>
        </PageHeader>

        <div v-if="previewChoices.length > 1" class="sandbox__preview">
          <FormField
            v-slot="{ id, describedBy }"
            label="Preview as"
            hint="Changes what the sample screens show. It does not change your session or the menu."
          >
            <SelectInput
              :id="id"
              v-model="preview"
              :aria-describedby="describedBy"
              data-testid="sandbox-preview-role"
            >
              <option value="actual">My role ({{ store.roles.join(', ') || 'none' }})</option>
              <option v-for="role in previewChoices" :key="role" :value="role">{{ role }}</option>
            </SelectInput>
          </FormField>
        </div>

        <div class="sandbox__tabs" role="tablist" aria-label="Examples">
          <button
            v-for="example in EXAMPLES"
            :id="`tab-${example.key}`"
            :key="example.key"
            type="button"
            role="tab"
            class="sandbox__tab"
            :class="{ 'sandbox__tab--active': example.key === current.key }"
            :aria-selected="example.key === current.key"
            :aria-controls="`panel-${example.key}`"
            :data-testid="`sandbox-tab-${example.key}`"
            @click="select(example.key)"
          >
            {{ example.label }}
          </button>
        </div>

        <section
          :id="`panel-${current.key}`"
          role="tabpanel"
          :aria-labelledby="`tab-${current.key}`"
          class="sandbox__panel"
        >
          <p class="sandbox__summary">{{ current.summary }}</p>
          <!-- Keyed, so switching examples resets each one's state. -->
          <component :is="current.component" :key="current.key" />
        </section>
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.sandbox__link {
  color: var(--ds-accent);
  font-size: var(--ds-font-size-sm);
}

.sandbox__preview {
  max-width: 24rem;
  margin-top: var(--ds-space-3);
}

.sandbox__tabs {
  border-bottom: 1px solid var(--ds-border);
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-1);
  margin: var(--ds-space-3) 0 var(--ds-space-4);
}

.sandbox__tab {
  background: none;
  border: 0;
  border-bottom: 2px solid transparent;
  color: var(--ds-text-muted);
  cursor: pointer;
  font-family: inherit;
  font-size: var(--ds-font-size-md);
  padding: var(--ds-space-2) var(--ds-space-4);
}

.sandbox__tab:hover {
  color: var(--ds-text);
}

.sandbox__tab:focus-visible {
  box-shadow: var(--ds-focus-ring);
  outline: none;
}

.sandbox__tab--active {
  border-bottom-color: var(--ds-accent);
  color: var(--ds-text);
  font-weight: 600;
}

.sandbox__summary {
  color: var(--ds-text-muted);
  margin: 0 0 var(--ds-space-4);
}
</style>
