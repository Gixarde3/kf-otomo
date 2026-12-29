import { computed } from 'vue'

import { envConfig } from '@/api/env'
import { PRODUCTION_WORD } from '@/shell/environment'
import { useEnvironmentStore } from '@/stores/environment'

/**
 * The word a screen's own type-to-confirm box asks for, for the screens that gate a change
 * on the environment as a whole (maintenance, the update gate, grants, disbanding a party).
 *
 * Once the page has chosen its environment (`useEnvironmentStore().choose`, at start-up) the
 * answer follows the environment the server reported: production, or one that would not say
 * what it is, asks for `production`. Before that (a bare page with only `env.json`) it keeps
 * the older rule, `live` on a live deployment, which is also what the unit tests of those
 * screens exercise.
 *
 * Screens that gate on a release CHANNEL called `live` are a different question and keep
 * their own word.
 */
export function useLiveConfirm() {
  const environment = useEnvironmentStore()
  const isLive = computed(() =>
    environment.chosen ? environment.requiresConfirmation : envConfig().environment === 'live',
  )
  const word = computed(() => (environment.chosen ? PRODUCTION_WORD : 'live'))
  return { isLive, word }
}
