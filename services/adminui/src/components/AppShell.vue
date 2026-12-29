<script setup lang="ts">
import {
  IonItem,
  IonLabel,
  IonList,
  IonMenu,
  IonMenuToggle,
  IonRouterOutlet,
  IonSplitPane,
} from '@ionic/vue'
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { RouterLink, useRoute, useRouter } from 'vue-router'

import { envConfig } from '@/api/env'
import { routes } from '@/router'
import { navGroups, type NavEntry } from '@/router/nav'
import { StatusBadge } from '@/components/ui'
import { hasRoleAtLeast } from '@/auth/roles'
import { environmentBanner } from '@/shell/environment'
import { useEnvironmentStore } from '@/stores/environment'
import { useProposalsStore } from '@/stores/proposals'
import { useSessionStore } from '@/stores/session'
import BrandLogo from '@/components/BrandLogo.vue'
import EnvironmentGuard from '@/components/EnvironmentGuard.vue'
import EnvironmentSwitcher from '@/components/EnvironmentSwitcher.vue'
import RoutePalette from '@/components/RoutePalette.vue'
import ThemeToggle from '@/components/ThemeToggle.vue'

/**
 * The signed-in shell: an environment banner, a grouped side navigation, the
 * route palette and the router outlet.
 *
 * The navigation is derived from the route table (`@/router/nav`) rather than
 * written a second time here, so the menu and the guard cannot disagree about
 * who may see what. A route appears when it says `meta.nav`, in the group it
 * names, and only for a session whose roles reach its `meta.minRole`.
 */

const store = useSessionStore()
const proposals = useProposalsStore()
const route = useRoute()
const router = useRouter()

const environment = useEnvironmentStore()

const appTitle = envConfig().appTitle
const signedIn = computed(() => store.status === 'authenticated')
// The server's own answer once there is one; before the page has chosen an environment (a bare
// local page) it is what env.json says.
const banner = computed(() =>
  environmentBanner(environment.chosen ? environment.shownProfile : envConfig().environment),
)
// Nothing of the page is shown while the environment is untrustworthy or out of reach, but the
// header stays, so the other environment can always be chosen.
const blocked = computed(() => environment.mismatch !== null || environment.unreachable !== null)
const sections = computed(() => navGroups(routes, store.roles))
const initial = computed(() => (store.displayName.trim()[0] ?? '?').toUpperCase())

/**
 * A session that can read but not change anything: a viewer. Every mutating
 * control in the console needs `live_ops`, so this is said in the shell once, up
 * front, rather than leaving a viewer to find out page by page why the buttons
 * other roles see are not there. A session that holds no role this build can rank
 * is not read-only, it is locked out, and is not told it can read.
 */
const readOnly = computed(
  () => hasRoleAtLeast(store.roles, 'viewer') && !hasRoleAtLeast(store.roles, 'live_ops'),
)

/**
 * The Review item shows how many change proposals are waiting. It is read when the
 * session becomes available and again on each navigation, which is when a person
 * who has just approved or proposed something looks at the menu; there is no timer.
 * A session that cannot open the page never asks.
 */
const reviewVisible = computed(() => hasRoleAtLeast(store.roles, 'viewer'))
// Once signed in, ask the server which environment it is and which others exist. The answer,
// not the choice made in the address bar, is what the banner and the confirmations go by.
watch(
  signedIn,
  (isIn) => {
    if (!isIn || !environment.chosen) return
    void environment.verify()
    void environment.loadEntries()
  },
  { immediate: true },
)

watch(
  () => [signedIn.value, route.path] as const,
  ([isIn]) => {
    if (isIn && reviewVisible.value) void proposals.refresh()
    if (!isIn) proposals.reset()
  },
  { immediate: true },
)

function badgeFor(item: NavEntry): number {
  return item.name === 'config-proposals' ? proposals.pendingCount : 0
}

const paletteOpen = ref(false)

// `navigator.platform` is the signal the task names, and the one that survives
// a user agent string rewritten by a privacy extension.
const isMac =
  typeof navigator !== 'undefined' && /Mac|iPhone|iPad|iPod/.test(navigator.platform ?? '')
const shortcutLabel = isMac ? '⌘K' : 'Ctrl K'

/**
 * Below Ionic's `md` breakpoint (768px), where the split pane collapses and the
 * menu becomes a drawer. A keyboard shortcut hint is noise there: the search is
 * a tap target and a phone has no Ctrl key. It follows the viewport rather than
 * the device, so it is the same threshold the layout itself switches on.
 */
const MOBILE_QUERY = '(max-width: 767px)'
const isMobile = ref(
  typeof window !== 'undefined' && typeof window.matchMedia === 'function'
    ? window.matchMedia(MOBILE_QUERY).matches
    : false,
)
let mobileQuery: MediaQueryList | null = null

function syncMobile(event: MediaQueryListEvent): void {
  isMobile.value = event.matches
}

onMounted(() => {
  if (typeof window.matchMedia !== 'function') return
  mobileQuery = window.matchMedia(MOBILE_QUERY)
  isMobile.value = mobileQuery.matches
  mobileQuery.addEventListener('change', syncMobile)
})

onBeforeUnmount(() => {
  mobileQuery?.removeEventListener('change', syncMobile)
  mobileQuery = null
})

/**
 * A sidebar item is current on its own route, and on a child route that names it
 * as its breadcrumb parent (the namespace editor, under the namespace list).
 */
function isActive(item: NavEntry): boolean {
  if (route.path === item.path) return true
  return item.name !== undefined && route.meta?.crumbParent === item.name
}

async function signOut(): Promise<void> {
  await store.signOut()
  await router.replace('/login')
}
</script>

<template>
  <div class="shell">
    <!--
      Full width, above the menu and the outlet, so the deployment cannot be
      mistaken whichever page is open. `role="status"` announces it to a screen
      reader once without stealing focus.
    -->
    <div
      class="shell__banner"
      :class="`shell__banner--${banner.kind}`"
      role="status"
      data-environment-banner
    >
      <span class="shell__banner-text">{{ banner.text }}</span>
      <EnvironmentSwitcher class="shell__switcher" />
    </div>

    <EnvironmentGuard />

    <!-- The sign-in screens have no sidebar, so the theme toggle sits in the corner. -->
    <div v-if="!signedIn" class="shell__corner">
      <ThemeToggle />
    </div>

    <!--
      `disabled` as well as the v-if below: with no menu in the tree the split
      pane has nothing to open, and this keeps it that way for the edge-swipe
      gesture, which is driven by the split pane rather than by the menu's
      presence.
    -->
    <IonSplitPane
      v-show="!blocked"
      content-id="otomo-main"
      when="md"
      :disabled="!signedIn"
      class="shell__split"
    >
      <IonMenu v-if="signedIn" content-id="otomo-main" class="shell__menu">
        <!-- A column of its own rather than Ionic's content area, so the account
             block stays at the bottom whatever the height of the window and only
             the navigation scrolls. -->
        <div class="shell__column">
          <div class="shell__brand">
            <BrandLogo size="sidebar" />
            <span class="shell__sr-title">{{ appTitle }}</span>
          </div>

          <!-- Its own row rather than beside the logo: the menu is a fixed, narrow
               column on a laptop, and a logo and a button do not both fit in it. -->
          <div class="shell__search-row">
            <button
              type="button"
              class="shell__search"
              :aria-label="isMobile ? 'Search pages' : `Search pages (${shortcutLabel})`"
              @click="paletteOpen = true"
            >
              <span>Search</span>
              <kbd v-if="!isMobile" class="shell__shortcut">{{ shortcutLabel }}</kbd>
            </button>
          </div>

          <nav class="shell__nav" aria-label="Sections">
            <div v-for="section in sections" :key="section.group" class="shell__group">
              <p class="shell__group-label">{{ section.label }}</p>
              <IonList>
                <!--
                  IonMenuToggle so the overlay closes after a tap on a narrow
                  screen, where the menu is a drawer rather than a column.

                  `auto-hide="false"` is not optional. The component's default is
                  to hide ITSELF while the menu is visible, which is the right
                  behaviour for the hamburger that opens the drawer and the wrong
                  one for these items: on a wide screen the split pane keeps the
                  menu visible, so every entry rendered as `display: none` and
                  the navigation looked empty. `auto-hide` controls the item's
                  own visibility, never whether a tap closes the menu, so turning
                  it off costs nothing.
                -->
                <IonMenuToggle v-for="item in section.items" :key="item.path" :auto-hide="false">
                  <IonItem
                    :router-link="item.path"
                    router-direction="root"
                    :detail="false"
                    lines="none"
                    class="shell__item"
                    :class="{ 'shell__item--active': isActive(item) }"
                    :aria-current="isActive(item) ? 'page' : undefined"
                  >
                    <IonLabel>{{ item.label }}</IonLabel>
                    <StatusBadge
                      v-if="badgeFor(item) > 0"
                      class="shell__badge"
                      status="warn"
                      small
                      :icon="false"
                      data-testid="nav-pending-badge"
                      :aria-label="`${badgeFor(item)} pending`"
                      >{{ badgeFor(item) }}</StatusBadge
                    >
                  </IonItem>
                </IonMenuToggle>
              </IonList>
            </div>
          </nav>

          <div class="shell__account" data-testid="shell-account">
            <div class="shell__who">
              <span class="shell__avatar" aria-hidden="true">{{ initial }}</span>
              <div class="shell__who-text">
                <div class="shell__name-row">
                  <span class="shell__name">{{ store.displayName }}</span>
                  <span class="shell__roles" data-testid="shell-roles">
                    <StatusBadge v-for="role in store.roles" :key="role" small>{{
                      role
                    }}</StatusBadge>
                    <StatusBadge v-if="readOnly" status="info" small data-testid="shell-read-only">
                      read-only
                    </StatusBadge>
                    <span v-if="store.roles.length === 0" class="shell__no-roles">no roles</span>
                  </span>
                </div>
                <span v-if="store.email" class="shell__email">{{ store.email }}</span>
              </div>
            </div>
            <div class="shell__account-actions">
              <IonMenuToggle :auto-hide="false">
                <RouterLink to="/account" class="shell__link" data-testid="account-link">
                  Account
                </RouterLink>
              </IonMenuToggle>
              <IonMenuToggle :auto-hide="false">
                <RouterLink to="/account/agent" class="shell__link" data-testid="agent-link">
                  Connect an agent
                </RouterLink>
              </IonMenuToggle>
              <!-- A quiet text button: signing out is routine, not dangerous, so it
                   does not borrow the colour that means danger. -->
              <button type="button" class="shell__link shell__signout" @click="signOut">
                Sign out
              </button>
              <ThemeToggle class="shell__theme" />
            </div>
          </div>
        </div>
      </IonMenu>

      <IonRouterOutlet id="otomo-main" />
    </IonSplitPane>

    <RoutePalette v-if="signedIn" v-model:open="paletteOpen" />
  </div>
</template>

<style scoped>
/* The menu is a fixed column on a laptop. Ionic's default takes 28% of the
 * window, which is 360px at 1280 and leaves the tables the room they most need. */
.shell__split {
  --side-max-width: var(--ds-sidebar-width);
  --side-min-width: var(--ds-sidebar-width);
  --side-width: var(--ds-sidebar-width);
}

/* A column so the banner keeps its height and the split pane takes the rest,
 * rather than the banner overlaying the page. */
.shell {
  display: flex;
  flex: 1 1 auto;
  flex-direction: column;
  min-height: 0;
  position: relative;
}

.shell :deep(ion-split-pane) {
  flex: 1 1 auto;
  min-height: 0;
  /* Ionic positions the split pane absolutely over the whole viewport, which
   * would cover the banner; in flow it takes the space below it instead. */
  position: relative;
}

.shell__banner {
  align-items: center;
  display: flex;
  flex: none;
  flex-wrap: wrap;
  gap: var(--ds-space-2) var(--ds-space-4);
  justify-content: center;
  font-family: var(--ds-font-heading);
  font-size: var(--ds-font-size-xs);
  font-weight: 800;
  letter-spacing: 0.06em;
  padding: var(--ds-space-1) var(--ds-space-4);
  text-align: center;
  text-transform: uppercase;
}

.shell__banner-text {
  flex: 0 1 auto;
}

.shell__switcher {
  flex: none;
}

/* PRODUCTION is solid red with the contrast colour on it, the strongest strip the shell has;
 * STAGING is violet, a hue no status uses, so neither can be read as the other or as a
 * warning. The word on the strip is what says which, so colour is never the only signal. */
.shell__banner--danger {
  background: var(--ds-danger);
  box-shadow: inset 0 -2px 0 var(--ds-danger-contrast);
  color: var(--ds-danger-contrast);
}

.shell__banner--staging {
  background: var(--ds-staging-soft);
  box-shadow: inset 0 -2px 0 var(--ds-staging);
  color: var(--ds-staging);
}

.shell__banner--info {
  background: var(--ds-accent-soft);
  box-shadow: inset 0 -2px 0 var(--ds-accent);
  color: var(--ds-accent);
}

.shell__corner {
  position: absolute;
  right: var(--ds-space-4);
  top: calc(var(--ds-space-6) + var(--ds-space-2));
  z-index: 10;
}

/* The menu is a surface in the design system, not Ionic's idea of one. */
.shell__menu {
  --ion-background-color: var(--ds-surface);
  --background: var(--ds-surface);
  border-right: 1px solid var(--ds-border);
}

.shell__column {
  background: var(--ds-surface);
  display: flex;
  flex-direction: column;
  height: 100%;
  min-height: 0;
  width: 100%;
}

.shell__brand {
  padding: var(--ds-space-5) var(--ds-space-5) var(--ds-space-3);
}

.shell__sr-title {
  height: 1px;
  overflow: hidden;
  position: absolute;
  width: 1px;
  clip-path: inset(50%);
}

.shell__search-row {
  padding: var(--ds-space-2) var(--ds-space-4) var(--ds-space-2);
}

.shell__search {
  align-items: center;
  background: var(--ds-bg);
  border: 1px solid var(--ds-border);
  border-radius: var(--ds-radius-md);
  color: var(--ds-text-muted);
  cursor: pointer;
  display: flex;
  font-family: inherit;
  font-size: var(--ds-font-size-sm);
  justify-content: space-between;
  padding: var(--ds-space-2) var(--ds-space-3);
  width: 100%;
}

.shell__search:hover,
.shell__search:focus-visible {
  border-color: var(--ds-accent);
  color: var(--ds-text);
  outline: none;
}

.shell__shortcut {
  background: var(--ds-surface);
  border: 1px solid var(--ds-border);
  border-radius: 6px;
  color: var(--ds-text-muted);
  font-family: var(--ds-font-mono);
  font-size: var(--ds-font-size-xs);
  padding: 0 var(--ds-space-1);
}

.shell__nav {
  flex: 1 1 auto;
  min-height: 0;
  overflow-y: auto;
  padding: var(--ds-space-2) var(--ds-space-3) var(--ds-space-4);
}

.shell__nav ion-list {
  background: transparent;
  padding: 0;
}

.shell__group-label {
  color: var(--ds-text-muted);
  font-family: var(--ds-font-heading);
  font-size: var(--ds-font-size-xs);
  font-weight: 800;
  letter-spacing: 0.08em;
  margin: var(--ds-space-4) var(--ds-space-3) var(--ds-space-1);
  text-transform: uppercase;
}

/* One item: a soft rounded row. The current page gets a tinted row and a thin
 * brand-gradient bar on its left edge, the only place the gradient appears in
 * the navigation. */
.shell__badge {
  margin-inline-start: var(--ds-space-2);
}

.shell__item {
  --background: transparent;
  --background-hover: var(--ds-bg);
  --background-focused: var(--ds-bg);
  --border-radius: var(--ds-radius-md);
  --color: var(--ds-text);
  --min-height: 2.25rem;
  --padding-start: var(--ds-space-3);
  --inner-padding-end: var(--ds-space-2);
  font-size: var(--ds-font-size-md);
  margin: 1px 0;
  position: relative;
}

.shell__item::before {
  background: var(--ds-gradient-indicator);
  border-radius: var(--ds-radius-pill);
  bottom: 8px;
  content: '';
  left: 0;
  opacity: 0;
  position: absolute;
  top: 8px;
  width: 3px;
  z-index: 1;
}

.shell__item--active {
  --background: var(--ds-accent-soft);
  --background-hover: var(--ds-accent-soft);
  --background-focused: var(--ds-accent-soft);
  --color: var(--ds-accent);
  font-weight: 700;
}

.shell__item--active::before {
  opacity: 1;
}

.shell__account {
  border-top: 1px solid var(--ds-border);
  display: flex;
  flex: none;
  flex-direction: column;
  gap: var(--ds-space-2);
  padding: var(--ds-space-3) var(--ds-space-4) var(--ds-space-4);
}

.shell__who {
  align-items: center;
  display: flex;
  gap: var(--ds-space-3);
  min-width: 0;
}

.shell__avatar {
  align-items: center;
  background: var(--ds-accent-soft);
  border-radius: var(--ds-radius-pill);
  color: var(--ds-accent);
  display: inline-flex;
  flex: none;
  font-family: var(--ds-font-heading);
  font-weight: 800;
  height: 2.25rem;
  justify-content: center;
  width: 2.25rem;
}

.shell__who-text {
  display: flex;
  flex-direction: column;
  min-width: 0;
}

/* The role chip sits beside the name, not under it. */
.shell__name-row {
  align-items: center;
  display: flex;
  flex-wrap: wrap;
  gap: var(--ds-space-1) var(--ds-space-2);
}

.shell__name {
  font-family: var(--ds-font-heading);
  font-weight: 700;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.shell__roles {
  display: inline-flex;
  flex-wrap: wrap;
  gap: var(--ds-space-1);
}

.shell__no-roles,
.shell__email {
  color: var(--ds-text-muted);
  font-size: var(--ds-font-size-xs);
}

.shell__email {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.shell__account-actions {
  align-items: center;
  display: flex;
  gap: var(--ds-space-3);
}

.shell__link {
  background: none;
  border: 0;
  color: var(--ds-text-muted);
  cursor: pointer;
  font: inherit;
  font-size: var(--ds-font-size-sm);
  padding: var(--ds-space-1) 0;
  text-decoration: none;
}

.shell__link:hover,
.shell__link:focus-visible {
  color: var(--ds-text);
  outline: none;
  text-decoration: underline;
}

.shell__theme {
  margin-left: auto;
}
</style>
