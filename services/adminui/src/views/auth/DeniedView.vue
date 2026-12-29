<script setup lang="ts">
import BrandLogo from '@/components/BrandLogo.vue'
import { IonButton, IonCard, IonCardContent, IonContent, IonPage } from '@ionic/vue'
import { computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'

import { sanitiseInternalPath } from '@/auth/paths'
import RoleGate from '@/components/RoleGate.vue'
import { PageHeader } from '@/components/ui'
import { useSessionStore } from '@/stores/session'

/**
 * The 403 page: where a signed-in visitor lands when their roles do not reach
 * what they asked for, whether they followed a link or typed the URL. The router
 * guard sends them here before the requested page is loaded, so nothing of that
 * page, not even its title or an empty frame of it, is rendered.
 *
 * Separate from the 404 because "no such page" and "not for you" deserve
 * different sentences, and because this one can offer a way onward.
 *
 * It says what the session holds and which path was refused, and nothing else:
 * no counts, no names, nothing read from the API.
 */

const store = useSessionStore()
const route = useRoute()
const router = useRouter()

/** Echoed back so the message can name the area. Sanitised, and text only. */
const area = computed(() => sanitiseInternalPath(route.query.area))
const held = computed(() => (store.roles.length === 0 ? 'no roles' : store.roles.join(', ')))

async function signOut(): Promise<void> {
  await store.signOut()
  await router.replace('/login')
}
</script>

<template>
  <IonPage>
    <IonContent class="auth-content">
      <div class="denied">
        <IonCard class="denied__card">
          <IonCardContent>
            <BrandLogo size="login" class="signin__logo" />
            <p class="denied__status" data-testid="denied-status">403 Forbidden</p>
            <PageHeader title="Not available to this account" />
            <p>
              You are signed in as <strong>{{ store.displayName }}</strong> with {{ held }}, which
              does not reach
              <code v-if="area !== null">{{ area }}</code>
              <span v-else>this area</span>.
            </p>
            <p class="denied__note">
              Ask an administrator if you need access. Signing in again will not change this.
            </p>

            <div class="denied__actions">
              <!-- Only offered to a role the dashboard route actually admits:
                   a link that the guard immediately refuses is worse than no
                   link at all. -->
              <RoleGate role="viewer">
                <IonButton router-link="/dashboard">Go to the dashboard</IonButton>
              </RoleGate>
              <IonButton fill="clear" color="medium" @click="signOut">Sign out</IonButton>
            </div>
          </IonCardContent>
        </IonCard>
      </div>
    </IonContent>
  </IonPage>
</template>

<style scoped>
.signin__logo {
  display: flex;
  justify-content: center;
  margin: var(--ds-space-5) 0 var(--ds-space-5);
}

.denied {
  display: flex;
  justify-content: center;
  padding: 8vh var(--ds-space-4) 0;
}

.denied__card {
  max-width: 36rem;
  width: 100%;
}

.denied__status {
  color: var(--ds-danger);
  font-family: var(--ds-font-mono);
  font-size: var(--ds-font-size-sm);
  font-weight: 700;
  letter-spacing: 0.08em;
  margin: 0 0 var(--ds-space-2);
  text-transform: uppercase;
}

.denied__note {
  color: var(--ds-text-muted);
}

.denied__actions {
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-2);
  margin-top: var(--ds-space-4);
}
</style>
