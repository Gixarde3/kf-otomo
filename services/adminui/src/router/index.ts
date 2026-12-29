import { createWebHistory, type RouteRecordRaw, type Router } from 'vue-router'
// From @ionic/vue-router, not vue-router: its createRouter wraps the one it
// re-exports so that `install` provides the `navManager` and `viewStacks` that
// IonRouterOutlet injects. Building the router with vue-router's factory instead
// leaves IonRouterOutlet with nothing to inject and it throws during setup, so
// the app renders its startup-failure panel on every route. Nothing caught that
// until the first browser test.
import { createRouter as createIonicRouter } from '@ionic/vue-router'

import {
  DENIED_PATH,
  ENROLL_PATH,
  HOME_PATH,
  installGuards,
  LOGIN_PATH,
  MFA_PATH,
  ONBOARD_PATH,
} from '@/auth/guard'
import type { StaffRole } from '@/auth/roles'
import type { NavGroup } from '@/router/nav'

/**
 * The route table from WEB-1: `/login`, `/config/*`, `/dashboard/*`.
 *
 * `meta.minRole` is declared here and enforced in the navigation guard
 * (`@/auth/guard`). The navigation model is derived from THIS table rather than
 * kept in a second list, so the menu and the guard cannot disagree about who may
 * see what: `meta.nav` marks what the shell shows, `meta.title` is both the menu
 * label and the document title.
 *
 * The role bar per prefix is set by gateway_dev's route table
 * (internal/router/dev.go), not chosen here:
 *
 *   /api/admin/config/*                              viewer
 *   POST /api/admin/config/channels/live/releases     admin
 *   POST /api/admin/config/proposals (and /withdraw)  live_ops
 *   POST /api/admin/config/proposals/{id}/approve     admin  (and /reject)
 *   /api/admin/dashboard/*                            viewer
 *     (including /api/admin/dashboard/gameservers)
 *   /api/admin/session/*                              viewer
 *   /api/admin/economy/*                              viewer
 *   /api/admin/patch/*                                viewer
 *   POST /api/admin/economy/grants                    live_ops
 *   POST /api/admin/economy/gift-campaigns[/{id}/cancel] live_ops
 *   /api/admin/users*                                 admin
 *
 * `minRole` on a route below is a UX mirror of that. It is NOT the enforcement
 * point: WEB-5 is explicitly UX-only, and the gateway refuses the request
 * regardless of what the SPA renders.
 *
 * The namespace LIST is a viewer read (GET /namespaces is viewer), and since
 * The EDITOR is `viewer` too: form, JSON and version history are all
 * viewer reads, and the editor renders itself read-only below `live_ops`, which
 * is the role its save, validate and create-version actions need. The schema page
 * is `viewer` to read and gates its own Edit button to `admin` (PUT /schema is
 * admin). Stricter than the gateway is safe; looser is not.
 */

declare module 'vue-router' {
  interface RouteMeta {
    /** Reachable without a session. */
    public?: boolean
    /** The lowest role that may open this route. */
    minRole?: StaffRole
    /**
     * Open to every signed-in session whatever its roles, which is the only way
     * a non-public route may omit `minRole`. The guard refuses a route that
     * declares neither.
     */
    anySession?: boolean
    /** The document title, and the menu label when `nav` is set. */
    title?: string
    /** Show in the shell's navigation. */
    nav?: boolean
    /** Show in the ⌘K palette even though it is not in a nav group. */
    palette?: boolean
    /** Which sidebar section the route belongs to. */
    navGroup?: NavGroup
    /** Position within the group; lower comes first. */
    navOrder?: number
    /** The route name this route hangs under in the breadcrumb. */
    crumbParent?: string
  }
}

export const routes: RouteRecordRaw[] = [
  { path: '/', redirect: HOME_PATH },
  {
    path: LOGIN_PATH,
    name: 'login',
    component: () => import('@/views/auth/LoginView.vue'),
    meta: { public: true, title: 'Sign in' },
  },
  {
    path: MFA_PATH,
    name: 'mfa',
    component: () => import('@/views/auth/MfaView.vue'),
    meta: { public: true, title: 'Second factor' },
  },
  {
    // Onboarding. Public, and the link's token rides in the fragment
    // (`…/admin/onboard#token=…`) rather than the path or query. The view reads
    // it from `location.hash` and immediately strips it with `replaceState`.
    path: ONBOARD_PATH,
    name: 'onboard',
    component: () => import('@/views/auth/OnboardView.vue'),
    meta: { public: true, title: 'Set up your account' },
  },
  {
    // TOTP enrollment. Public because no session exists yet: the ticket that
    // authorizes it lives in the session store's memory, never in the URL.
    path: ENROLL_PATH,
    name: 'mfa-enroll',
    component: () => import('@/views/auth/EnrollView.vue'),
    meta: { public: true, title: 'Set up two-factor authentication' },
  },
  {
    path: DENIED_PATH,
    name: 'denied',
    component: () => import('@/views/auth/DeniedView.vue'),
    // Public because a visitor who is refused here has nowhere else to be sent,
    // and because the guard must never be able to bounce off it in a loop.
    meta: { public: true, title: '403 Not available' },
  },
  {
    path: '/config',
    name: 'config-namespaces',
    component: () => import('@/views/config/NamespaceListView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Namespaces',
      nav: true,
      navGroup: 'live-ops',
      navOrder: 1,
    },
  },
  {
    path: '/config/packs',
    name: 'config-packs',
    component: () => import('@/views/config/PacksView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Packs',
      nav: true,
      navGroup: 'live-ops',
      navOrder: 2,
    },
  },
  {
    // Reached from the namespace list rather than from the navigation, so it
    // carries no `nav`. `viewer` because the form, the raw JSON and the version
    // history are all viewer reads; the editor's mutating controls (save,
    // validate, create version) are gated to `live_ops` inside the view
    //.
    path: '/config/namespaces/:namespace',
    name: 'config-namespace-editor',
    component: () => import('@/views/config/NamespaceEditorView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Namespace',
      crumbParent: 'config-namespaces',
    },
  },
  {
    // The schema page. `viewer` to read; its Edit button is gated to `admin`,
    // because replacing a schema is a PUT and the gateway's bar is admin. It
    // hangs off the list rather than the editor: the editor is the `:namespace`
    // path, and a parent crumb carrying a parameter this route does not supply
    // would link nowhere.
    path: '/config/namespaces/:name/schema',
    name: 'config-namespace-schema',
    component: () => import('@/views/config/NamespaceSchemaView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Schema',
      crumbParent: 'config-namespaces',
    },
  },
  {
    path: '/dashboard',
    name: 'dashboard-overview',
    component: () => import('@/views/dashboard/OverviewView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Overview',
      nav: true,
      navGroup: 'services',
      navOrder: 1,
    },
  },
  {
    path: '/dashboard/logs',
    name: 'dashboard-logs',
    component: () => import('@/views/dashboard/LogsView.vue'),
    meta: { minRole: 'viewer', title: 'Logs', nav: true, navGroup: 'services', navOrder: 2 },
  },
  {
    // Which release each running game server reports having installed. `viewer`
    // like the rest of the dashboard (gateway_dev's `/api/admin/dashboard/` row).
    path: '/dashboard/gameservers',
    name: 'dashboard-gameservers',
    component: () => import('@/views/dashboard/GameServersView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Game servers',
      nav: true,
      navGroup: 'services',
      navOrder: 3,
    },
  },
  {
    // Regions (design/40): this control plane's regions and nodes. `viewer`, like gateway_dev's
    // `GET /api/admin/fleet`; the admin actions on the page are gated by role inside it.
    path: '/dashboard/fleet',
    name: 'dashboard-fleet',
    component: () => import('@/views/dashboard/FleetView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Fleet',
      nav: true,
      navGroup: 'services',
      navOrder: 4,
    },
  },
  {
    // The merged audit (DSH-C11). `viewer` like the rest of the dashboard, which
    // is what /api/admin/dashboard/* is gated at in gateway_dev's route table.
    path: '/dashboard/audit',
    name: 'dashboard-audit',
    component: () => import('@/views/dashboard/AuditView.vue'),
    meta: { minRole: 'viewer', title: 'Audit', nav: true, navGroup: 'audit', navOrder: 1 },
  },
  {
    // Reached from an overview card rather than the menu; `crumbParent` walks
    // back to the overview and the dynamic segment supplies the title.
    path: '/dashboard/services/:name',
    name: 'dashboard-service-detail',
    component: () => import('@/views/dashboard/ServiceDetailView.vue'),
    meta: { minRole: 'viewer', title: 'Service', crumbParent: 'dashboard-overview' },
  },
  {
    // The release history, with the channel chosen by `?channel=`. `viewer`
    // because reading a channel's releases is a viewer read; the rollback and
    // promote controls it carries are gated to `admin` inside the view (both
    // POSTs are admin in gateway_dev's table).
    path: '/config/releases',
    name: 'config-releases',
    component: () => import('@/views/config/ReleaseHistoryView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Releases',
      nav: true,
      navGroup: 'live-ops',
      navOrder: 3,
    },
  },
  {
    // Review: the change proposals live_ops write and an admin decides (Config design
    // §5c). `viewer` because GET /proposals is a viewer read; the approve and reject
    // controls are gated to `admin` inside the view (both POSTs are admin at the
    // gateway), and withdraw to the proposal's own author.
    path: '/config/proposals',
    name: 'config-proposals',
    component: () => import('@/views/config/ProposalsView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Review',
      nav: true,
      navGroup: 'live-ops',
      navOrder: 3.5,
    },
  },
  {
    // The maintenance gate (02-ops-gates §7, OG-10). `viewer` to read the current
    // state; the page renders read-only below `live_ops`, which is what its PUT
    // needs. The gateway route behind it (`/api/admin/ops/...`) is gated at the
    // same bar, and `ops` re-checks the key it is called with, so this mirror is
    // the experience rather than the boundary.
    path: '/maintenance',
    name: 'liveops-maintenance',
    component: () => import('@/views/liveops/MaintenanceView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Maintenance',
      nav: true,
      navGroup: 'live-ops',
      navOrder: 4,
    },
  },
  {
    // The update gate (02-ops-gates OG-9), at the browser URL `/admin/liveops/update`:
    // the history base is `/admin/`, so the router path is the part after it.
    //
    // `viewer` to read the gates and the release each channel is serving; the page
    // renders read-only below `live_ops`, which is what its PUT needs. The gateway's
    // route behind it (`/api/admin/ops/update-gate`) holds the same bar, and `ops`
    // re-checks the key it is called with, so this mirror is the experience rather than
    // the boundary.
    path: '/liveops/update',
    name: 'liveops-update',
    component: () => import('@/views/liveops/UpdateGateView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Update gate',
      nav: true,
      navGroup: 'live-ops',
      navOrder: 5,
    },
  },
  {
    // The client update (design/23-update-gate.md UG-5): the per-platform minimum build and
    // what a blocked player sees, published as part of a release. Separate from the Ops
    // update gate above, which edits Ops' policy rather than the release's block.
    //
    // `viewer` to read it; the page is read-only below `live_ops`, and the minimums, the
    // first gate and rollback are `admin` acts, which the config routes behind it enforce.
    path: '/liveops/client-update',
    name: 'liveops-client-update',
    component: () => import('@/views/liveops/ClientUpdateView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Client update',
      nav: true,
      navGroup: 'live-ops',
      navOrder: 6,
    },
  },
  {
    // The experiments in the live release and their computed results (design/37 §11):
    // Session's viewer reads `GET /api/admin/session/experiments` and `.../{id}/results`.
    // The definitions are edited in Config, so neither page writes.
    path: '/liveops/experiments',
    name: 'liveops-experiments',
    component: () => import('@/views/liveops/ExperimentsView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Experiments',
      nav: true,
      navGroup: 'live-ops',
      navOrder: 7,
    },
  },
  {
    // Reached from a row of the list, so it carries no `nav`.
    path: '/liveops/experiments/:id',
    name: 'liveops-experiment-results',
    component: () => import('@/views/liveops/ExperimentResultsView.vue'),
    meta: { minRole: 'viewer', title: 'Experiment results', crumbParent: 'liveops-experiments' },
  },
  {
    // The release composer, reached from the namespace list's "Compose release"
    // button rather than the menu, so it carries no `nav`. `live_ops` because
    // publishing to dev or staging is a live_ops act; the page itself refuses
    // `live` to anyone below admin, whose POST the gateway also refuses.
    //
    // Declared BEFORE the release-diff route below: both are two-segment paths
    // under /config/releases, and `:releaseId` would otherwise swallow `compose`.
    path: '/config/releases/:channel/compose',
    name: 'config-release-compose',
    component: () => import('@/views/config/ReleaseComposeView.vue'),
    meta: {
      minRole: 'live_ops',
      title: 'Compose release',
      navGroup: 'live-ops',
      crumbParent: 'config-namespaces',
    },
  },
  {
    // Reached from an audit row's "View changes" link, so it carries no `nav`.
    // It hangs under the namespace list because a release is that list's content
    // frozen and shipped. `viewer` rather than the list's `live_ops`: reading a
    // release is a gateway-`viewer` operation (see the role table above), and the
    // page has no mutations on it.
    path: '/config/releases/:channel/:releaseId',
    name: 'config-release-diff',
    component: () => import('@/views/config/ReleaseDiffView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Release',
      navGroup: 'live-ops',
      crumbParent: 'config-namespaces',
    },
  },
  {
    // The player list and search (Session's GET /api/admin/session/players, a viewer
    // read). Reading a player is a viewer act; the Grant control on the detail page
    // is gated to `live_ops` inside the view, because its POST is.
    path: '/players',
    name: 'players-list',
    component: () => import('@/views/players/PlayersView.vue'),
    meta: { minRole: 'viewer', title: 'Players', nav: true, navGroup: 'players', navOrder: 1 },
  },
  {
    // The export and erasure queue (design/41): Session's GET /api/admin/session/data-requests,
    // a viewer read. Asking for an export or an erasure is on the player page and, like
    // retrying, cancelling and downloading on the request page, is gated to admin in the view.
    path: '/players/data-requests',
    name: 'data-requests',
    component: () => import('@/views/players/DataRequestsView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Data requests',
      nav: true,
      navGroup: 'players',
      navOrder: 2,
    },
  },
  {
    path: '/players/data-requests/:id',
    name: 'data-request-detail',
    component: () => import('@/views/players/DataRequestDetailView.vue'),
    meta: { minRole: 'viewer', title: 'Data request', crumbParent: 'data-requests' },
  },
  {
    // Reached from the list, a reconciliation row or a pasted link, so it carries no
    // `nav`. Session's detail and timeline and Economy's player and ledger reads are all
    // viewer; the Grant button is `live_ops`.
    path: '/players/:id',
    name: 'player-detail',
    component: () => import('@/views/players/PlayerDetailView.vue'),
    meta: { minRole: 'viewer', title: 'Player', crumbParent: 'players-list' },
  },
  {
    // Patch's rule-driven recording lists. A viewer read of /api/admin/patch/*; the
    // page's edits are the patch.curation draft, so saving needs live_ops (Config's bar
    // for a draft) and publishing is the release composer's own (live_ops for dev and
    // staging, admin for live). Those controls are gated in the view.
    path: '/content/recordings',
    name: 'content-recordings',
    component: () => import('@/views/content/CuratedRecordingsView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Curated recordings',
      nav: true,
      navGroup: 'content',
      navOrder: 1,
    },
  },
  {
    // The announcements composer. A viewer read of the `announcements` namespace's draft;
    // its edits are that draft, so saving needs live_ops (Config's bar for a draft) and
    // releasing is the release composer's own (live_ops for dev and staging, admin for
    // live). Those controls are gated in the view.
    path: '/content/announcements',
    name: 'content-announcements',
    component: () => import('@/views/content/AnnouncementsView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Announcements',
      nav: true,
      navGroup: 'content',
      navOrder: 2,
    },
  },
  {
    // Gift campaigns (Economy's /api/admin/economy/gift-campaigns): rewards sent to the
    // in-game gift box, to a list of players or to everyone. Reading is viewer; sending and
    // cancelling are live_ops, gated in the view.
    path: '/economy/gifts',
    name: 'economy-gifts',
    component: () => import('@/views/economy/GiftsView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Gifts',
      nav: true,
      navGroup: 'economy',
      navOrder: 0,
    },
  },
  {
    // Economy's GET /api/admin/economy/reconciliation, a viewer read that repairs nothing.
    path: '/economy/reconciliation',
    name: 'economy-reconciliation',
    component: () => import('@/views/economy/ReconciliationView.vue'),
    meta: {
      minRole: 'viewer',
      title: 'Reconciliation',
      nav: true,
      navGroup: 'economy',
      navOrder: 1,
    },
  },
  {
    // Staff user management. The router path is `/users`, not
    // `/admin/users`: this app's history base is `/admin/` (see `BASE` in
    // vite.config.ts), so `/users` is the browser URL `/admin/users` while the
    // API it calls lives at `/api/admin/users`. Writing `/admin/users` here
    // would nest the same prefix twice.
    //
    // `minRole: admin` mirrors gateway_dev's route table, where every
    // `/api/admin/users*` route requires `admin`; the guard turns a live_ops or
    // viewer URL into `/denied` and `navGroups` omits the item from their menu.
    path: '/users',
    name: 'admin-users',
    component: () => import('@/views/admin/UsersView.vue'),
    meta: {
      minRole: 'admin',
      title: 'Users',
      nav: true,
      navGroup: 'admin',
      navOrder: 1,
    },
  },
  {
    // The signed-in person's own account. No `minRole` and no `nav`:
    // every role reaches it (`anySession`, which the guard requires in place of a
    // role), it is not one of the sidebar groups, and the shell links it from its
    // footer while the palette picks it up via `meta.palette`.
    path: '/account',
    name: 'account',
    component: () => import('@/views/account/AccountView.vue'),
    meta: { title: 'Account', palette: true, anySession: true },
  },
  {
    // Minting an agent token for the person's own use: every role may (at its own
    // role or lower), so it is open to any session like /account and linked beside it.
    path: '/account/agent',
    name: 'connect-agent',
    component: () => import('@/views/account/ConnectAgentView.vue'),
    meta: { title: 'Connect an agent', palette: true, anySession: true },
  },
  {
    path: '/:pathMatch(.*)*',
    name: 'not-found',
    component: () => import('@/views/NotFoundView.vue'),
    meta: { public: true, title: 'Not found' },
  },
]

/**
 * The sandbox and the style guide, in mock mode only. The condition is the same
 * build-time constant `main.ts` uses to load the fixture API, so a production build
 * folds it to false and neither route nor either page's chunk is emitted. They sit
 * before the catch-all so the 404 does not claim them.
 *
 * Both are open to every role, so a viewer can see the read-only version of each
 * sample screen for themselves. The sandbox is in the menu in its own Developer
 * section, below Admin, so no one sees an Admin heading they cannot open; the style
 * guide is reached from a link inside the sandbox.
 */
if (import.meta.env.VITE_ENABLE_MOCK === '1') {
  routes.splice(routes.length - 1, 0, {
    path: '/styleguide',
    name: 'styleguide',
    component: () => import('@/views/dev/StyleguideView.vue'),
    meta: { minRole: 'viewer', title: 'Style guide' },
  })
  routes.splice(routes.length - 1, 0, {
    path: '/sandbox',
    name: 'sandbox',
    component: () => import('@/views/dev/SandboxView.vue'),
    meta: { minRole: 'viewer', title: 'Sandbox', nav: true, navGroup: 'dev', navOrder: 1 },
  })
}

export const router: Router = createIonicRouter({
  // '/admin/', from Vite's base. gateway_dev forwards the prefix unstripped,
  // so the app's history base is not '/'.
  history: createWebHistory(import.meta.env.BASE_URL),
  routes,
})

installGuards(router)

export default router
