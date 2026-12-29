<script setup lang="ts">
import { IonApp } from '@ionic/vue'

import { watchEffect } from 'vue'

import AppShell from '@/components/AppShell.vue'
import EnvironmentConfirmHost from '@/components/EnvironmentConfirmHost.vue'
import { ToastHost } from '@/components/ui'
import { setToastEnvironment } from '@/composables/useToast'
import { useEnvironmentStore } from '@/stores/environment'

const environment = useEnvironmentStore()

// Success toasts name the environment whenever there is more than one to mix up.
watchEffect(() =>
  setToastEnvironment(environment.multi ? `${environment.label} (${environment.name})` : null),
)
</script>

<template>
  <IonApp>
    <!-- The shell holds the navigation and the outlet. It renders nothing but
         the outlet when no session exists, which is the sign-in screen's case. -->
    <AppShell />
    <!-- Once, outside the shell, so a toast raised on the sign-in screen shows too. -->
    <ToastHost />
    <!-- A change in a production environment waits here for the word `production`. -->
    <EnvironmentConfirmHost />
  </IonApp>
</template>
