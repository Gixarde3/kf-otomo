<script setup lang="ts">
import {
  IonButton,
  IonContent,
  IonHeader,
  IonMenuButton,
  IonPage,
  IonSpinner,
  IonToolbar,
} from '@ionic/vue'
import { computed, onMounted, ref } from 'vue'

import {
  agentSnippets,
  listCliTokens,
  mintCliToken,
  revokeCliToken,
  type CliToken,
  type MintedCliToken,
} from '@/api/cliTokens'
import { envConfig } from '@/api/env'
import { describeFailure, type FailureMessage } from '@/api/messages'
import { hasRoleAtLeast } from '@/auth/roles'
import {
  DataTable,
  ErrorPanel,
  FormField,
  PageHeader,
  Panel,
  SelectInput,
  TextInput,
} from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'
import { useSessionStore } from '@/stores/session'

/**
 * "Connect an agent", at `/account/agent`: mint a short-lived token for a coding agent
 * or the otomo CLI, so the agent never holds a password or a code.
 *
 * The server decides everything that matters (the role may not exceed the person's,
 * the code is checked, the lifetime is capped); this page offers only the roles the
 * person holds and shows the token once, with ready-to-paste snippets. The list shows
 * label, role and state, never a token.
 */

const store = useSessionStore()

const ROLES = ['viewer', 'live_ops', 'admin'] as const
const roleChoices = computed(() => ROLES.filter((role) => hasRoleAtLeast(store.roles, role)))
const LIFETIMES = [
  { seconds: 3600, label: '1 hour' },
  { seconds: 2 * 3600, label: '2 hours' },
  { seconds: 4 * 3600, label: '4 hours' },
  { seconds: 8 * 3600, label: '8 hours (the longest allowed)' },
]

const agent = ref('claude-code')
const role = ref<string>(roleChoices.value[0] ?? 'viewer')
const ttl = ref('3600')
const code = ref('')
const pending = ref(false)
const failure = ref<FailureMessage | null>(null)
const minted = ref<MintedCliToken | null>(null)
const copied = ref<string | null>(null)

const snippets = computed(() =>
  minted.value === null
    ? null
    : agentSnippets(minted.value.token, envConfig().environment, window.location.origin),
)

const ready = computed(
  () => agent.value.trim() !== '' && /^\d{6}$/.test(code.value.trim()) && !pending.value,
)

async function mint(): Promise<void> {
  if (!ready.value) return
  pending.value = true
  failure.value = null
  try {
    minted.value = await mintCliToken({
      agent: agent.value.trim(),
      role: role.value,
      ttlSeconds: Number(ttl.value),
      code: code.value.trim(),
    })
    code.value = ''
    await loadTokens()
  } catch (error) {
    failure.value = describeFailure(error)
  } finally {
    pending.value = false
  }
}

async function copy(what: string, text: string): Promise<void> {
  try {
    await navigator.clipboard?.writeText(text)
    copied.value = what
  } catch {
    copied.value = null
  }
}

const tokens = ref<CliToken[]>([])
const listFailure = ref<FailureMessage | null>(null)
const columns: DataTableColumn[] = [
  { key: 'agent', label: 'Agent' },
  { key: 'role', label: 'Role' },
  { key: 'status', label: 'State' },
  { key: 'expiresAt', label: 'Expires' },
  { key: 'actions', label: '' },
]

async function loadTokens(): Promise<void> {
  try {
    tokens.value = await listCliTokens()
    listFailure.value = null
  } catch (error) {
    listFailure.value = describeFailure(error)
  }
}

async function revoke(id: string): Promise<void> {
  try {
    await revokeCliToken(id)
    if (minted.value?.id === id) minted.value = null
    await loadTokens()
  } catch (error) {
    listFailure.value = describeFailure(error)
  }
}

function formatWhen(value: string): string {
  const at = Date.parse(value)
  return Number.isNaN(at) ? value : new Date(at).toLocaleString()
}

onMounted(() => {
  void loadTokens()
})
</script>

<template>
  <IonPage>
    <IonHeader>
      <IonToolbar>
        <IonMenuButton slot="start" />
      </IonToolbar>
    </IonHeader>

    <IonContent>
      <div class="ds-page" data-testid="connect-agent-page">
        <PageHeader
          title="Connect an agent"
          subtitle="Give a coding agent or the otomo CLI a short-lived token with your role or a lower one. It never sees your password or your code."
        />

        <Panel title="New token">
          <form data-testid="agent-form" @submit.prevent="mint">
            <FormField label="Agent label" hint="Shown in the audit log next to your name.">
              <TextInput v-model="agent" maxlength="64" data-testid="agent-label" />
            </FormField>
            <FormField label="Role" hint="The agent can do only what this role allows.">
              <SelectInput v-model="role" data-testid="agent-role">
                <option v-for="choice in roleChoices" :key="choice" :value="choice">
                  {{ choice }}
                </option>
              </SelectInput>
            </FormField>
            <FormField
              label="Lifetime"
              hint="It cannot be extended; mint a new one when it runs out."
            >
              <SelectInput v-model="ttl" data-testid="agent-ttl">
                <option v-for="life in LIFETIMES" :key="life.seconds" :value="String(life.seconds)">
                  {{ life.label }}
                </option>
              </SelectInput>
            </FormField>
            <FormField label="Code from your authenticator app" required>
              <TextInput
                v-model="code"
                inputmode="numeric"
                autocomplete="one-time-code"
                data-testid="agent-code"
              />
            </FormField>

            <ErrorPanel
              v-if="failure !== null"
              class="agent__failure"
              :message="failure.summary"
              :detail="failure.detail"
              :request-id="failure.reference"
            />

            <IonButton
              type="submit"
              class="ion-margin-top"
              data-testid="agent-mint"
              :disabled="!ready"
            >
              <IonSpinner v-if="pending" name="dots" />
              <span v-else>Create token</span>
            </IonButton>
          </form>
        </Panel>

        <Panel v-if="minted !== null && snippets !== null" title="Your token" class="agent__panel">
          <p class="agent__warning" data-testid="agent-once">
            Copy it now: it is shown only once. Anyone holding it can act as you, with the
            {{ minted.role }} role, until {{ formatWhen(minted.expiresAt) }} or until you revoke it.
          </p>
          <pre class="agent__code" data-testid="agent-token">{{ minted.token }}</pre>
          <IonButton
            fill="outline"
            size="small"
            data-testid="agent-copy-token"
            @click="copy('token', minted.token)"
          >
            {{ copied === 'token' ? 'Copied' : 'Copy token' }}
          </IonButton>

          <h3 class="agent__heading">In a terminal (OTOMO_TOKEN)</h3>
          <pre class="agent__code" data-testid="agent-shell">{{ snippets.shell }}</pre>
          <IonButton fill="outline" size="small" @click="copy('shell', snippets.shell)">
            {{ copied === 'shell' ? 'Copied' : 'Copy' }}
          </IonButton>

          <h3 class="agent__heading">In your repository's .mcp.json</h3>
          <pre class="agent__code" data-testid="agent-mcp">{{ snippets.mcp }}</pre>
          <IonButton fill="outline" size="small" @click="copy('mcp', snippets.mcp)">
            {{ copied === 'mcp' ? 'Copied' : 'Copy' }}
          </IonButton>
        </Panel>

        <Panel title="Your agent tokens" class="agent__panel" :padding="false">
          <ErrorPanel
            v-if="listFailure !== null"
            class="agent__failure"
            :message="listFailure.summary"
            :detail="listFailure.detail"
            :request-id="listFailure.reference"
          />
          <DataTable :columns="columns" :rows="tokens" row-key="id" data-testid="agent-tokens">
            <template #cell-expiresAt="{ row }">{{ formatWhen(row.expiresAt) }}</template>
            <template #cell-actions="{ row }">
              <IonButton
                v-if="row.status === 'active'"
                fill="clear"
                color="danger"
                size="small"
                :data-testid="`agent-revoke-${row.id}`"
                @click="revoke(row.id)"
              >
                Revoke
              </IonButton>
            </template>
            <template #empty>No agent tokens yet.</template>
          </DataTable>
        </Panel>
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.agent__panel {
  margin-top: var(--ds-space-5);
}

.agent__failure {
  margin-top: var(--ds-space-3);
}

.agent__warning {
  color: var(--ds-warn);
  font-weight: 600;
  margin: 0 0 var(--ds-space-3);
}

.agent__heading {
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-4) 0 var(--ds-space-2);
}

.agent__code {
  background: var(--ds-surface-sunken);
  border-radius: var(--ds-radius-sm);
  font-size: var(--ds-font-size-xs);
  overflow-x: auto;
  padding: var(--ds-space-3);
  user-select: all;
  white-space: pre-wrap;
  word-break: break-all;
}
</style>
