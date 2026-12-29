<script setup lang="ts">
import { IonButton } from '@ionic/vue'
import { computed, ref } from 'vue'

import { hasRoleAtLeast } from '@/auth/roles'
import {
  DataTable,
  Dialog,
  EmptyState,
  FormField,
  Grid,
  LoadingState,
  Panel,
  SelectInput,
  StatTile,
  TextArea,
  TextInput,
} from '@/components/ui'
import type { DataTableColumn } from '@/components/ui'
import { useToast } from '@/composables/useToast'
import { useSessionStore } from '@/stores/session'
import { useSandboxRoles } from '@/views/dev/sandbox/previewRole'
import { sleep } from '@/views/dev/sandbox/fake'

/**
 * A wallet lookup and grant screen: find a player, read their balances and ledger,
 * grant currency with a required reason. Sample only; the players are made up.
 *
 * What to look at: a lookup with a miss, balance tiles, a ledger table, a grant
 * dialog whose reason is required and whose submit shows a busy state, and a
 * refusal (a grant over 5000 is "rejected by the server") that keeps the dialog open
 * with the reason intact. Try p_1001 and p_1002; anything else is a miss.
 */

type Currency = 'coins' | 'gems'

interface LedgerEntry {
  id: number
  at: string
  currency: Currency
  amount: number
  reason: string
  by: string
}

interface Wallet {
  id: string
  name: string
  coins: number
  gems: number
  ledger: LedgerEntry[]
}

const WALLETS: Record<string, Wallet> = {
  p_1001: {
    id: 'p_1001',
    name: 'Mika',
    coins: 4200,
    gems: 35,
    ledger: [
      {
        id: 2,
        at: '2026-10-02 18:40',
        currency: 'coins',
        amount: -800,
        reason: 'Shop: Arc Rifle skin',
        by: 'system',
      },
      {
        id: 1,
        at: '2026-10-01 09:12',
        currency: 'gems',
        amount: 50,
        reason: 'Season 3 reward',
        by: 'system',
      },
    ],
  },
  p_1002: {
    id: 'p_1002',
    name: 'Ren',
    coins: 120,
    gems: 0,
    ledger: [],
  },
}

const MAX_GRANT = 5000

const toast = useToast()
const store = useSessionStore()
const roles = useSandboxRoles()
const canGrant = computed(() => hasRoleAtLeast(roles.value, 'live_ops'))

const query = ref('p_1001')
const searching = ref(false)
const searched = ref(false)
const wallet = ref<Wallet | null>(null)

async function find(): Promise<void> {
  searching.value = true
  searched.value = false
  await sleep(400)
  const found = WALLETS[query.value.trim()]
  // A copy, so a grant changes this screen's wallet and not the next lookup's.
  wallet.value = found === undefined ? null : { ...found, ledger: [...found.ledger] }
  searching.value = false
  searched.value = true
}

const ledgerColumns: DataTableColumn[] = [
  { key: 'at', label: 'When', mono: true },
  { key: 'currency', label: 'Currency' },
  { key: 'amount', label: 'Amount', align: 'end' },
  { key: 'reason', label: 'Reason' },
  { key: 'by', label: 'By' },
]

/* The grant dialog. */
const open = ref(false)
const currency = ref<Currency>('coins')
const amount = ref('100')
const reason = ref('')
const attempted = ref(false)
const busy = ref(false)

const amountNumber = computed(() => Number(amount.value))
const amountError = computed(() => {
  if (!attempted.value) return null
  if (amount.value.trim() === '' || !Number.isInteger(amountNumber.value)) {
    return 'Enter a whole number.'
  }
  if (amountNumber.value <= 0) return 'The amount must be more than zero.'
  return null
})
const reasonError = computed(() => {
  if (!attempted.value) return null
  if (reason.value.trim().length < 10) return 'Give a reason of at least 10 characters.'
  return null
})

function openGrant(): void {
  currency.value = 'coins'
  amount.value = '100'
  reason.value = ''
  attempted.value = false
  open.value = true
}

async function grant(): Promise<void> {
  attempted.value = true
  const target = wallet.value
  if (target === null || amountError.value !== null || reasonError.value !== null) return

  busy.value = true
  await sleep()
  busy.value = false

  // The server's own limit, which the form does not know about.
  if (amountNumber.value > MAX_GRANT) {
    toast.error(`Rejected: a single grant is limited to ${MAX_GRANT}. Nothing was changed.`)
    return
  }

  target[currency.value] += amountNumber.value
  target.ledger = [
    {
      id: Math.max(0, ...target.ledger.map((entry) => entry.id)) + 1,
      at: '2026-10-05 23:00',
      currency: currency.value,
      amount: amountNumber.value,
      reason: reason.value.trim(),
      by: store.displayName,
    },
    ...target.ledger,
  ]
  open.value = false
  toast.success(`Granted ${amountNumber.value} ${currency.value} to ${target.name}.`)
}

function rowKey(row: LedgerEntry): number {
  return row.id
}

function signed(value: number): string {
  return value > 0 ? `+${value}` : String(value)
}
</script>

<template>
  <div class="example">
    <p class="example__real" data-testid="sandbox-real-page">
      This is a sample on made-up players. The real pages are <code>Players</code>, then a player's
      Economy and Ledger tabs (<code>/players/:id</code>), and <code>Reconciliation</code> under
      Economy. The real grant differs from this sample on purpose: it names a configured reward
      class and never an amount, because the economy refuses an amount.
    </p>
    <Panel title="Find a player">
      <form class="example__find" @submit.prevent="find">
        <FormField v-slot="{ id }" label="Player id" hint="Try p_1001 or p_1002.">
          <TextInput :id="id" v-model="query" placeholder="p_1001" />
        </FormField>
        <IonButton type="submit" class="example__find-button" :disabled="searching">
          Find
        </IonButton>
      </form>
    </Panel>

    <LoadingState v-if="searching" label="Looking up the player..." />

    <EmptyState
      v-else-if="searched && wallet === null"
      title="No player with that id"
      detail="Check the id and try again."
    />

    <template v-else-if="wallet !== null">
      <Panel :title="`${wallet.name} (${wallet.id})`">
        <template #actions>
          <IonButton v-if="canGrant" data-testid="economy-grant" @click="openGrant">
            Grant currency
          </IonButton>
        </template>
        <Grid :min="160" :gap="3">
          <StatTile label="Coins" :value="wallet.coins" />
          <StatTile label="Gems" :value="wallet.gems" />
        </Grid>
        <p v-if="!canGrant" class="example__note">
          Your role can read a wallet but not change it. Granting needs the live_ops or admin role.
        </p>
      </Panel>

      <Panel title="Ledger" :padding="false">
        <DataTable :columns="ledgerColumns" :rows="wallet.ledger" :row-key="rowKey">
          <template #cell-amount="{ row }">
            <span :class="row.amount < 0 ? 'example__neg' : 'example__pos'">
              {{ signed(row.amount) }}
            </span>
          </template>
          <template #empty>No ledger entries yet.</template>
        </DataTable>
      </Panel>
    </template>

    <Dialog
      :open="open"
      title="Grant currency"
      :busy="busy"
      data-testid="grant-dialog"
      @close="open = false"
    >
      <form class="example__form" novalidate @submit.prevent="grant">
        <div class="example__pair">
          <FormField v-slot="{ id }" label="Currency">
            <SelectInput :id="id" v-model="currency">
              <option value="coins">Coins</option>
              <option value="gems">Gems</option>
            </SelectInput>
          </FormField>
          <FormField
            v-slot="{ id, describedBy, invalid }"
            label="Amount"
            :error="amountError"
            required
          >
            <TextInput
              :id="id"
              v-model="amount"
              inputmode="numeric"
              :aria-describedby="describedBy"
              :aria-invalid="invalid"
            />
          </FormField>
        </div>
        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="Reason"
          hint="Recorded in the ledger and the audit log."
          :error="reasonError"
          required
        >
          <TextArea
            :id="id"
            v-model="reason"
            rows="3"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
          />
        </FormField>
        <div class="example__dialog-actions">
          <IonButton fill="clear" color="medium" :disabled="busy" @click="open = false">
            Cancel
          </IonButton>
          <IonButton type="submit" :disabled="busy">{{ busy ? 'Granting...' : 'Grant' }}</IonButton>
        </div>
      </form>
    </Dialog>
  </div>
</template>

<style scoped>
.example {
  display: grid;
  gap: var(--ds-space-4);
}

.example__real {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0;
}

.example__find {
  align-items: end;
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: minmax(10rem, 20rem) auto;
}

.example__find-button {
  justify-self: start;
}

.example__form {
  display: grid;
  gap: var(--ds-space-3);
}

.example__pair {
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: repeat(auto-fit, minmax(10rem, 1fr));
}

.example__dialog-actions {
  display: flex;
  gap: var(--ds-space-2);
  justify-content: flex-end;
}

.example__note {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: var(--ds-space-3) 0 0;
}

.example__pos {
  color: var(--ds-ok);
  font-variant-numeric: tabular-nums;
}

.example__neg {
  color: var(--ds-danger);
  font-variant-numeric: tabular-nums;
}
</style>
