import type { Router } from 'vue-router'

import { sanitiseInternalPath } from '@/auth/paths'
import { routeAdmits } from '@/auth/roles'
import { envConfig } from '@/api/env'
import { profileOf } from '@/shell/environment'
import { ENV_PARAM } from '@/shell/selection'
import { useEnvironmentStore } from '@/stores/environment'
import { useSessionStore } from '@/stores/session'

/**
 * The navigation policy, in one place.
 *
 * Two rules and one restoration:
 *
 *  - a route that is not public needs a session, and a visitor without one is
 *    sent to `/login` carrying the path they wanted;
 *  - a route with a `minRole` needs the session's roles to reach it, and being
 *    signed in is not the same as being allowed.
 *
 * The role check reads `meta.minRole`, which mirrors the gateway's route table
 * (`services/gateway_dev/internal/router/dev.go`) and is a UX mirror only. The
 * gateway refuses the request regardless of what this decided, so a mistake here
 * shows a page that cannot load rather than leaking anything.
 *
 * It is the ONLY place a page is refused for its role. A view never renders
 * itself empty because the session lacks a role: it is not reached at all, and
 * the visitor lands on the 403 page at `/denied`. The menu hides what this would
 * refuse by asking the same question of the same route table (`@/router/nav`).
 *
 * The check fails closed. A route that names no `minRole` is open only when it
 * says so with `meta.anySession`; one that says neither is a route somebody
 * forgot to classify, and is refused to everyone rather than shown to all.
 */

export const LOGIN_PATH = '/login'
export const MFA_PATH = '/login/mfa'
export const ENROLL_PATH = '/login/enroll'
export const ONBOARD_PATH = '/onboard'
export const DENIED_PATH = '/denied'

/** The public pages a signed-in visitor has no business on. */
const SIGNED_OUT_ONLY = new Set(['login', 'onboard', 'mfa-enroll'])

/** Where a signed-in visitor lands when nothing better is on offer. */
export const HOME_PATH = '/dashboard'

/**
 * Installed by the router module, and also called directly by the guard tests
 * against a memory-history router built from the same route table.
 */
export function installGuards(router: Router): void {
  router.beforeEach(async (to) => {
    // A page for a relayed environment keeps `?env=<name>` on every address, so a reload or a
    // bookmark can never land in the other environment (see @/shell/selection).
    const environment = useEnvironmentStore()
    if (!environment.isLocal && to.query[ENV_PARAM] !== environment.name) {
      return {
        path: to.path,
        query: { ...to.query, [ENV_PARAM]: environment.name },
        hash: to.hash,
        replace: true,
      }
    }

    const session = useSessionStore()

    // One question per page load, and the store's status is what makes it once:
    // it starts at 'unknown' and never returns to it. A failed restore lands on
    // 'anonymous', so an unreachable auth service shows the sign-in screen
    // rather than hanging the app on a splash.
    if (session.status === 'unknown') await session.restore()

    if (to.meta.public === true) {
      // A visitor who already has a session has no business on the sign-in,
      // onboarding or enrollment screens, and the back button should not be able
      // to strand them there.
      if (session.status === 'authenticated' && SIGNED_OUT_ONLY.has(String(to.name))) {
        return sanitiseInternalPath(to.query.returnTo) ?? HOME_PATH
      }
      return true
    }

    if (session.status !== 'authenticated') {
      // The whole path, query and all, so a deep link into the editor survives
      // one trip through the sign-in form.
      return { path: LOGIN_PATH, query: { returnTo: to.fullPath } }
    }

    if (!routeAdmits(to.meta, session.roles)) {
      // Denied rather than bounced to a home page. Redirecting to the dashboard
      // would be a silent no-op for a token whose roles this build cannot rank,
      // and the guard would then refuse the dashboard and redirect again.
      return { path: DENIED_PATH, query: { area: to.fullPath } }
    }

    return true
  })

  // The route's own title, prefixed with the deployment's. Set here rather than
  // per view so a new page cannot forget it. A live deployment also carries a
  // `[LIVE]` prefix, so a tab left open on staging is not mistaken for one on
  // production.
  router.afterEach((to) => {
    const title = typeof to.meta.title === 'string' ? to.meta.title : null
    const app = envConfig().appTitle
    // The live game is marked in the tab so one left open on the test copy is not mistaken for
    // it; a relayed test copy is marked too, because it is served by the live game's page.
    const environment = useEnvironmentStore()
    const profile = environment.chosen
      ? environment.shownProfile
      : profileOf(envConfig().environment)
    const prefix =
      profile === 'production'
        ? '[LIVE] '
        : !environment.isLocal && profile === 'staging'
          ? '[STAGING] '
          : ''
    document.title = title === null ? `${prefix}${app}` : `${prefix}${title} - ${app}`
  })
}
