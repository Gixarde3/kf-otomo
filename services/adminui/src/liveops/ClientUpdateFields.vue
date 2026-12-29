<script setup lang="ts">
import { IonButton } from '@ionic/vue'

import { FormField, Panel, SelectInput, TextArea, TextInput } from '@/components/ui'
import {
  ACTION_TYPES,
  LAUNCHERS,
  LIMITS,
  PLATFORMS,
  type ClientUpdateForm,
  type FormErrors,
  type KeyedRow,
} from '@/liveops/clientUpdate'

/**
 * The client update's form: the versions that gate a platform, the button a blocked player
 * is offered, and the message they read.
 *
 * It edits a value and says nothing about where it goes. The page owns loading, the
 * preview and publishing; this owns only the inputs, so the same fields serve a read-only
 * look at the saved block (every input disabled) and an edit.
 *
 * Two kinds of lock, because two roles meet here. `locked` disables everything (a viewer,
 * or a session that may not add the first gate). `versionsLocked` disables only the latest
 * version and the minimums, which the server reserves to an admin while letting live_ops
 * reword the message and change the button (R14).
 *
 * Errors arrive keyed by the JSON path the server would name, so a fault found here and a
 * refusal from the server land on the same input.
 */

const form = defineModel<ClientUpdateForm>({ required: true })

const props = defineProps<{
  errors: FormErrors
  /** Show errors now. Off for a form nobody has touched, so a fresh one is not a wall of red. */
  showErrors: boolean
  locked: boolean
  versionsLocked: boolean
}>()

function problem(path: string): string | null {
  return props.showErrors ? (props.errors[path] ?? null) : null
}

function patch(change: Partial<ClientUpdateForm>): void {
  form.value = { ...form.value, ...change }
}

type ListName = 'platformMins' | 'messages' | 'storeLinks'

function setRow(list: ListName, index: number, change: Partial<KeyedRow>): void {
  patch({ [list]: form.value[list].map((row, at) => (at === index ? { ...row, ...change } : row)) })
}

function addRow(list: ListName, key = ''): void {
  patch({ [list]: [...form.value[list], { key, value: '' }] })
}

function removeRow(list: ListName, index: number): void {
  patch({ [list]: form.value[list].filter((_row, at) => at !== index) })
}

/** The first platform not yet used in a list, so "Add" proposes something valid. */
function nextPlatform(list: 'platformMins' | 'storeLinks'): string {
  const used = new Set(form.value[list].map((row) => row.key))
  return PLATFORMS.find((platform) => platform !== 'default' && !used.has(platform)) ?? ''
}

const platformChoices = PLATFORMS.filter((platform) => platform !== 'default')

/** A character count that counts what a person sees, not bytes. */
const length = (text: string): number => [...text.trim()].length
</script>

<template>
  <div class="fields">
    <Panel title="Versions">
      <p v-if="versionsLocked && !locked" class="fields__note" data-testid="cu-versions-locked">
        Changing the latest version or a minimum needs the admin role. You can change everything
        else.
      </p>
      <div class="fields__grid">
        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="Latest version"
          hint="What a launcher should fetch."
          :error="problem('client_update.latest_version')"
          required
        >
          <TextInput
            :id="id"
            :model-value="form.latestVersion"
            :disabled="locked || versionsLocked"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
            data-testid="cu-latest"
            @update:model-value="patch({ latestVersion: $event })"
          />
        </FormField>
        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="Minimum version"
          hint="Any platform without its own minimum below. Must equal the release's minimum."
          :error="problem('client_update.min_version.default')"
          required
        >
          <TextInput
            :id="id"
            :model-value="form.defaultMin"
            :disabled="locked || versionsLocked"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
            data-testid="cu-default-min"
            @update:model-value="patch({ defaultMin: $event })"
          />
        </FormField>
      </div>

      <p class="fields__label">Platform minimums</p>
      <p v-if="problem('client_update.min_version')" class="fields__error" role="alert">
        {{ problem('client_update.min_version') }}
      </p>
      <p v-if="form.platformMins.length === 0" class="fields__note">
        None: every platform uses the minimum above.
      </p>
      <div
        v-for="(row, index) in form.platformMins"
        :key="index"
        class="fields__row"
        data-testid="cu-min-row"
      >
        <FormField v-slot="{ id }" label="Platform">
          <SelectInput
            :id="id"
            :model-value="row.key"
            :disabled="locked || versionsLocked"
            @update:model-value="setRow('platformMins', index, { key: $event })"
          >
            <option value="">Choose...</option>
            <option v-for="platform in platformChoices" :key="platform" :value="platform">
              {{ platform }}
            </option>
          </SelectInput>
        </FormField>
        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="Minimum"
          :error="problem(`client_update.min_version.${row.key}`)"
        >
          <TextInput
            :id="id"
            :model-value="row.value"
            :disabled="locked || versionsLocked"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
            @update:model-value="setRow('platformMins', index, { value: $event })"
          />
        </FormField>
        <IonButton
          v-if="!locked && !versionsLocked"
          fill="clear"
          color="danger"
          size="small"
          @click="removeRow('platformMins', index)"
        >
          Remove
        </IonButton>
      </div>
      <IonButton
        v-if="!locked && !versionsLocked"
        fill="outline"
        size="small"
        data-testid="cu-add-min"
        @click="addRow('platformMins', nextPlatform('platformMins'))"
      >
        Add a platform minimum
      </IonButton>
    </Panel>

    <Panel title="Button">
      <div class="fields__grid">
        <FormField
          v-slot="{ id, describedBy }"
          label="Launcher"
          hint="A hint. The client's build may override it."
        >
          <SelectInput
            :id="id"
            :model-value="form.launcher"
            :disabled="locked"
            :aria-describedby="describedBy"
            data-testid="cu-launcher"
            @update:model-value="patch({ launcher: $event })"
          >
            <option v-for="launcher in LAUNCHERS" :key="launcher" :value="launcher">
              {{ launcher }}
            </option>
          </SelectInput>
        </FormField>
        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="What the button does"
          :error="problem('client_update.action.type')"
        >
          <SelectInput
            :id="id"
            :model-value="form.actionType"
            :disabled="locked"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
            data-testid="cu-action-type"
            @update:model-value="patch({ actionType: $event })"
          >
            <option v-for="action in ACTION_TYPES" :key="action" :value="action">
              {{
                {
                  url: 'Open a web page',
                  store: "Open the platform's store",
                  steam: 'Run through Steam',
                  none: 'No button, message only',
                }[action]
              }}
            </option>
          </SelectInput>
        </FormField>
      </div>

      <FormField
        v-if="form.actionType === 'url'"
        v-slot="{ id, describedBy, invalid }"
        label="Page to open"
        hint="An https URL, for every platform."
        :error="problem('client_update.action.url')"
        required
      >
        <TextInput
          :id="id"
          :model-value="form.actionUrl"
          :disabled="locked"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="cu-action-url"
          @update:model-value="patch({ actionUrl: $event })"
        />
      </FormField>

      <FormField
        v-if="form.actionType === 'steam'"
        v-slot="{ id, describedBy, invalid }"
        label="Steam app id"
        hint="Opens steam://run/<app id>."
        :error="problem('client_update.steam_appid')"
        required
      >
        <TextInput
          :id="id"
          :model-value="form.steamAppId"
          inputmode="numeric"
          :disabled="locked"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="cu-steam-id"
          @update:model-value="patch({ steamAppId: $event })"
        />
      </FormField>

      <p class="fields__label">Store links</p>
      <p class="fields__note">
        {{
          form.actionType === 'store'
            ? 'The button opens the link for the player’s platform. A platform with no link gets no button.'
            : 'Used by a store action.'
        }}
      </p>
      <p v-if="problem('client_update.store_links')" class="fields__error" role="alert">
        {{ problem('client_update.store_links') }}
      </p>
      <div
        v-for="(row, index) in form.storeLinks"
        :key="index"
        class="fields__row"
        data-testid="cu-store-row"
      >
        <FormField v-slot="{ id }" label="Platform">
          <SelectInput
            :id="id"
            :model-value="row.key"
            :disabled="locked"
            @update:model-value="setRow('storeLinks', index, { key: $event })"
          >
            <option value="">Choose...</option>
            <option v-for="platform in PLATFORMS" :key="platform" :value="platform">
              {{ platform }}
            </option>
          </SelectInput>
        </FormField>
        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="Link"
          :error="problem(`client_update.store_links.${row.key}`)"
        >
          <TextInput
            :id="id"
            :model-value="row.value"
            :disabled="locked"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
            @update:model-value="setRow('storeLinks', index, { value: $event })"
          />
        </FormField>
        <IonButton
          v-if="!locked"
          fill="clear"
          color="danger"
          size="small"
          @click="removeRow('storeLinks', index)"
        >
          Remove
        </IonButton>
      </div>
      <IonButton
        v-if="!locked && form.storeLinks.length < LIMITS.storeLinks"
        fill="outline"
        size="small"
        data-testid="cu-add-store"
        @click="addRow('storeLinks', nextPlatform('storeLinks'))"
      >
        Add a store link
      </IonButton>

      <FormField
        v-slot="{ id, describedBy, invalid }"
        label="Support page"
        hint="Optional. An https URL."
        :error="problem('client_update.support_url')"
      >
        <TextInput
          :id="id"
          :model-value="form.supportUrl"
          :disabled="locked"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="cu-support-url"
          @update:model-value="patch({ supportUrl: $event })"
        />
      </FormField>
    </Panel>

    <Panel title="Message">
      <FormField
        v-slot="{ id, describedBy, invalid }"
        label="Message"
        :hint="`What a blocked player reads. ${length(form.messageDefault)} of ${LIMITS.message} characters.`"
        :error="problem('client_update.message.default')"
        required
      >
        <TextArea
          :id="id"
          :model-value="form.messageDefault"
          rows="3"
          :disabled="locked"
          :aria-describedby="describedBy"
          :aria-invalid="invalid"
          data-testid="cu-message-default"
          @update:model-value="patch({ messageDefault: $event })"
        />
      </FormField>

      <p class="fields__label">Other languages</p>
      <p class="fields__note">
        A player whose language matches one of these reads it instead. Everyone else reads the
        message above.
      </p>
      <p v-if="problem('client_update.message')" class="fields__error" role="alert">
        {{ problem('client_update.message') }}
      </p>
      <div
        v-for="(row, index) in form.messages"
        :key="index"
        class="fields__row fields__row--tall"
        data-testid="cu-locale-row"
      >
        <FormField v-slot="{ id, describedBy, invalid }" label="Language tag">
          <TextInput
            :id="id"
            :model-value="row.key"
            placeholder="ja"
            :disabled="locked"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
            @update:model-value="setRow('messages', index, { key: $event })"
          />
        </FormField>
        <FormField
          v-slot="{ id, describedBy, invalid }"
          label="Message"
          :hint="`${length(row.value)} of ${LIMITS.message} characters.`"
          :error="problem(`client_update.message.${row.key}`)"
        >
          <TextArea
            :id="id"
            :model-value="row.value"
            rows="2"
            :disabled="locked"
            :aria-describedby="describedBy"
            :aria-invalid="invalid"
            @update:model-value="setRow('messages', index, { value: $event })"
          />
        </FormField>
        <IonButton
          v-if="!locked"
          fill="clear"
          color="danger"
          size="small"
          @click="removeRow('messages', index)"
        >
          Remove
        </IonButton>
      </div>
      <IonButton
        v-if="!locked && form.messages.length < LIMITS.locales"
        fill="outline"
        size="small"
        data-testid="cu-add-locale"
        @click="addRow('messages')"
      >
        Add a language
      </IonButton>
    </Panel>
  </div>
</template>

<style scoped>
.fields {
  display: grid;
  gap: var(--ds-space-4);
}

.fields__grid {
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: repeat(auto-fit, minmax(min(100%, 14rem), 1fr));
}

.fields__row {
  align-items: end;
  display: grid;
  gap: var(--ds-space-3);
  grid-template-columns: minmax(8rem, 12rem) minmax(0, 1fr) auto;
  margin-bottom: var(--ds-space-2);
}

.fields__row--tall {
  align-items: start;
}

.fields__label {
  font-size: var(--ds-font-size-sm);
  font-weight: 600;
  margin: var(--ds-space-4) 0 var(--ds-space-1);
}

.fields__note {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-2);
}

.fields__error {
  color: var(--ds-danger);
  font-size: var(--ds-font-size-sm);
  margin: 0 0 var(--ds-space-2);
}

@media (max-width: 640px) {
  .fields__row {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
