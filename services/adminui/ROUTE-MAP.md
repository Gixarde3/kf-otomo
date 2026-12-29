# Admin UI route map

Who can open which page, what the menu shows each role, and what a direct URL does.
The route table in `src/router/index.ts` is the single source; this file is its
documentation, and `tests/unit/route-map.spec.ts` fails if the matrix below
disagrees with the table.

## How access is decided

There are three layers, and only the last is a security boundary.

1. **The router guard** (`src/auth/guard.ts`). Every page except the public ones needs a
   session, and every page needs a role that reaches its `meta.minRole`. A visitor who
   fails the check never loads the page: they land on the 403 page at `/denied`, so a
   direct URL cannot render an empty or half-built page. This is the only place a page is
   refused for its role. The check **fails closed**: a route with no `minRole` is open
   only when it says `meta.anySession`; one with neither is refused to everyone.
2. **The menu** (`src/router/nav.ts`). It is derived from the same route table, with the
   same role check, so it shows exactly the pages the guard would admit and nothing else.
   A section with no visible page is not rendered.
3. **The gateway** (`services/gateway_dev/internal/router/dev.go`). It re-checks the
   token on every API call, whatever the SPA decided. `minRole` here is a mirror of the
   gateway's bar for the page's own API calls and is there for the experience, not for
   safety: stricter than the gateway is safe, looser is not.

### Roles

`viewer` < `live_ops` < `admin`, ordinal, judged by the highest role on the token
(`src/auth/roles.ts`, mirroring the gateway's `roleRank`). A role this build does not
recognise ranks 0 and opens nothing that names a role.

### Menu sections

In the order they are rendered. They follow what an operator is doing rather than which
service owns the page.

| Section   | For                                                                                       |
| --------- | ----------------------------------------------------------------------------------------- |
| Live ops  | Changing the live game: config, packs, releases, the maintenance gate and the update gate |
| Content   | What players are shown: announcements, and the recording lists the platform computes      |
| Players   | Looking after players: find one, read their account, wallet and ledger, grant a reward    |
| Economy   | The economy as a whole: gifts and mass grants, and the reconciliation report              |
| Services  | Platform health: the overview, service detail and logs                                    |
| Audit     | The merged record of who did what                                                         |
| Admin     | Staff accounts. About the people running the console, so only an admin sees it            |
| Developer | Development tooling: the sandbox. Mock mode only, so it never appears in a deployment     |

## Role-to-route matrix

`✓` means the role is admitted by the guard. `Menu` is the section the page is listed
under, or `-` when it is reached from another page and is not in the menu.

<!-- route-matrix:start -->

| Path                                   | Page               | Min role | Menu     | viewer | live_ops | admin |
| -------------------------------------- | ------------------ | -------- | -------- | ------ | -------- | ----- |
| `/config`                              | Namespaces         | viewer   | Live ops | ✓      | ✓        | ✓     |
| `/config/packs`                        | Packs              | viewer   | Live ops | ✓      | ✓        | ✓     |
| `/config/releases`                     | Releases           | viewer   | Live ops | ✓      | ✓        | ✓     |
| `/config/proposals`                    | Review             | viewer   | Live ops | ✓      | ✓        | ✓     |
| `/config/namespaces/:namespace`        | Namespace          | viewer   | -        | ✓      | ✓        | ✓     |
| `/config/namespaces/:name/schema`      | Schema             | viewer   | -        | ✓      | ✓        | ✓     |
| `/config/releases/:channel/compose`    | Compose release    | live_ops | -        | -      | ✓        | ✓     |
| `/config/releases/:channel/:releaseId` | Release            | viewer   | -        | ✓      | ✓        | ✓     |
| `/dashboard`                           | Overview           | viewer   | Services | ✓      | ✓        | ✓     |
| `/dashboard/logs`                      | Logs               | viewer   | Services | ✓      | ✓        | ✓     |
| `/dashboard/gameservers`               | Game servers       | viewer   | Services | ✓      | ✓        | ✓     |
| `/dashboard/fleet`                     | Fleet              | viewer   | Services | ✓      | ✓        | ✓     |
| `/dashboard/services/:name`            | Service            | viewer   | -        | ✓      | ✓        | ✓     |
| `/dashboard/audit`                     | Audit              | viewer   | Audit    | ✓      | ✓        | ✓     |
| `/liveops/update`                      | Update gate        | viewer   | Live ops | ✓      | ✓        | ✓     |
| `/liveops/client-update`               | Client update      | viewer   | Live ops | ✓      | ✓        | ✓     |
| `/liveops/experiments`                 | Experiments        | viewer   | Live ops | ✓      | ✓        | ✓     |
| `/liveops/experiments/:id`             | Experiment results | viewer   | -        | ✓      | ✓        | ✓     |
| `/maintenance`                         | Maintenance        | viewer   | Live ops | ✓      | ✓        | ✓     |
| `/content/recordings`                  | Curated recordings | viewer   | Content  | ✓      | ✓        | ✓     |
| `/content/announcements`               | Announcements      | viewer   | Content  | ✓      | ✓        | ✓     |
| `/players`                             | Players            | viewer   | Players  | ✓      | ✓        | ✓     |
| `/players/:id`                         | Player             | viewer   | -        | ✓      | ✓        | ✓     |
| `/players/data-requests`               | Data requests      | viewer   | Players  | ✓      | ✓        | ✓     |
| `/players/data-requests/:id`           | Data request       | viewer   | -        | ✓      | ✓        | ✓     |
| `/economy/gifts`                       | Gifts              | viewer   | Economy  | ✓      | ✓        | ✓     |
| `/economy/reconciliation`              | Reconciliation     | viewer   | Economy  | ✓      | ✓        | ✓     |
| `/users`                               | Users              | admin    | Admin    | -      | -        | ✓     |
| `/account`                             | Account            | any      | -        | ✓      | ✓        | ✓     |
| `/account/agent`                       | Connect an agent   | any      | -        | ✓      | ✓        | ✓     |

<!-- route-matrix:end -->

`/account` is open to every signed-in session, including one whose roles this build cannot
rank, because a person must always be able to manage their own account. It is linked from
the sidebar footer and the command palette rather than the menu. `/account/agent` (Connect an
agent) is open the same way and linked beside it: any role may mint an agent token at its own
role or lower, and admin-auth enforces that bar.

### Controls inside a page

The route decides whether you can open a page. A few pages carry controls with a higher
bar than the page, because the API call behind them has one. These are gated in the view,
and the menu does not change for them.

| Page               | Control                                                            | Needs      |
| ------------------ | ------------------------------------------------------------------ | ---------- |
| Maintenance        | Save                                                               | `live_ops` |
| Maintenance        | Keep a write class open during a window                            | `admin`    |
| Update gate        | Add, edit, remove, save                                            | `live_ops` |
| Client update      | Publish wording, links and button                                  | `live_ops` |
| Client update      | Publish minimums or latest version, first gate, remove, roll back  | `admin`    |
| Namespace          | Save draft, validate, create version                               | `live_ops` |
| Schema             | Edit                                                               | `admin`    |
| Releases           | Promote, roll back                                                 | `admin`    |
| Compose release    | Composing for `live`                                               | `admin`    |
| Compose release    | Propose change (instead of Publish, on a channel needing approval) | `live_ops` |
| Review             | Withdraw your own proposal                                         | `live_ops` |
| Review             | Approve, reject                                                    | `admin`    |
| Player             | Grant reward                                                       | `live_ops` |
| Player             | Disband party                                                      | `live_ops` |
| Players            | Disband party (row action, shown only for a player in a party)     | `live_ops` |
| Curated recordings | Add, edit, remove, enable, save draft, create version              | `live_ops` |
| Curated recordings | Publish to live (via the release composer)                         | `admin`    |
| Announcements      | Add, edit, remove, publish, unpublish, save draft, create version  | `live_ops` |
| Announcements      | Release to live (via the release composer)                         | `admin`    |

## Public pages

No session needed. A signed-in visitor on the sign-in, onboarding or enrollment screens is
sent onwards.

| Path            | Page                             |
| --------------- | -------------------------------- |
| `/login`        | Sign in                          |
| `/login/mfa`    | Second factor                    |
| `/login/enroll` | Set up two-factor authentication |
| `/onboard`      | Set up your account              |
| `/denied`       | 403 Not available                |
| any other path  | Not found (404)                  |

## What a direct URL does

| Visitor                         | Asks for                   | Result                                                            |
| ------------------------------- | -------------------------- | ----------------------------------------------------------------- |
| Not signed in                   | any guarded page           | `/login?returnTo=<the page>`, which returns there after sign-in   |
| Signed in, role too low         | a page above their role    | `/denied?area=<the page>`, the 403 page. The page is never loaded |
| Signed in, no recognisable role | any page that names a role | the same 403 page                                                 |
| Anyone                          | a path that does not exist | the 404 page                                                      |

The 403 page names the refused path and the roles on the session and nothing else: no
counts, names or anything read from the API. A path that exists but is refused is
distinguishable from one that does not exist; that is deliberate, because a 403 that
looked like a 404 would hide a missing role from the person who needs to ask for it.

## When the API refuses a page the guard let through

The SPA's role table mirrors the gateway's and can drift from it. When it does, a page
loads and its API call comes back `insufficient_role`. Every data page shows its state
through `ViewState` (`src/components/ui/ViewState.vue`), in a fixed order, and renders
its content only when none of the earlier states applies:

| Order | State     | Shown                                                        | Notes                                                                 |
| ----- | --------- | ------------------------------------------------------------ | --------------------------------------------------------------------- |
| 1     | Loading   | a spinner and what is being loaded                           | never the content, never a placeholder shaped like it                 |
| 2     | Forbidden | "You do not have access to this"                             | fixed wording, no retry, nothing from the response but the request id |
| 3     | Failure   | the failure summary and a retry                              | the server's own detail is shown here, but never for a refusal        |
| 4     | Empty     | an empty message, for a successful answer with nothing in it | an unauthorised role never reaches this state                         |
| 5     | Content   | the page                                                     |                                                                       |

A 403 is therefore never rendered as an empty list, and a view that is reloading does not
keep showing its previous answer.

## Development-only pages

Two more pages exist when the app runs in mock mode (`npm run dev:mock`) and nowhere
else. They are not in the matrix above, which describes the production route table, and
a production build contains neither the routes nor the pages.

| Path          | Page                                                          | Min role | Menu                               |
| ------------- | ------------------------------------------------------------- | -------- | ---------------------------------- |
| `/sandbox`    | Sample screens built from the shared components, on fake data | viewer   | Developer, below Admin             |
| `/styleguide` | Every shared component in each state                          | viewer   | reached from a link in the sandbox |

Both are open to every role. That is deliberate: a viewer signs in to see the read-only
version of each sample screen as a viewer sees it. The sandbox has its own Developer
section, rather than sitting under Admin, so a viewer is not shown an Admin heading.

A role above viewer also gets a "Preview as" picker in the sandbox, offering the roles at
or below its own. It changes what the sample screens draw and nothing else, not the menu
and not the guard, and it never offers a role above the session's. `sandbox-route.spec.ts`
pins the role bar and the menu entry and checks both routes are absent when mock mode is
off.

## Players and Economy pages

The Players and Economy sections have their pages (`/players`, `/players/:id`, `/economy/gifts`
and `/economy/reconciliation`). What each one reads, and the gateway route behind it:

| Page            | API                                                                                    | Gateway bar |
| --------------- | -------------------------------------------------------------------------------------- | ----------- |
| Players         | `GET /api/admin/session/players` (list, search, page by `next_cursor`)                 | `viewer`    |
| Player          | `GET /api/admin/session/players/{id}` and `.../timeline`                               | `viewer`    |
| Disband party   | `POST /api/admin/session/parties/{id}/disband` (reason of 8+ characters, member count) | `live_ops`  |
| Player economy  | `GET /api/admin/economy/players/{id}`, `.../ledger` and `.../entitlements`             | `viewer`    |
| Grant reward    | `POST /api/admin/economy/grants` (no amount; a reason and a key are required)          | `live_ops`  |
| Purchases       | `GET /api/admin/economy/players/{id}/purchases` (store purchases, events, debts)       | `viewer`    |
| Refund, regrant | `POST /api/admin/economy/purchases/{id}/refund` and `.../regrant` (a reason)           | `live_ops`  |
| Gifts           | `GET /api/admin/economy/gift-campaigns`, `.../{id}` and `GET .../gift-options`         | `viewer`    |
| Send a gift     | `POST /api/admin/economy/gift-campaigns` (a class, never an amount; a reason, a key)   | `live_ops`  |
| Cancel a gift   | `POST /api/admin/economy/gift-campaigns/{id}/cancel` (a reason)                        | `live_ops`  |
| Reconciliation  | `GET /api/admin/economy/reconciliation`                                                | `viewer`    |
| Data requests   | `GET /api/admin/session/data-requests` and `.../{id}` (the queue, one request's steps) | `viewer`    |
| Export, erase   | `POST /api/admin/session/players/{id}/data-requests` (kind, reason of 8+ characters)   | `admin`     |
| Request acts    | `POST .../data-requests/{id}/retry`, `.../cancel`, `GET .../{id}/bundle`               | `admin`     |

The reconciliation report names ledger accounts and not players, so its rows do not link
to a player page; see the note on the page.

Disband party works from a player, on the player page and from a row of the list. The
dialog reads the party fresh when it opens, so the members shown and the count sent are what
the operator reviewed; Session refuses with `stale_party` if the party changed since, and the
dialog then reloads it and asks again rather than disbanding one nobody looked at. A reason of
at least eight characters is required (it is the audit record), the button names the action and
the number of players, and on LIVE the word `live` is typed. A player in no party has nothing to
disband, and an offline player is still in their party until it is disbanded. After it lands
the dialog shows the audit entry Session wrote and links to the audit log under the `session`
source. The row menu offers Open to everyone and Disband party only to `live_ops`. A match that
is already running is not cancelled, and Session records no current match for a player yet, so
the page has no match link.

Export and erasure (design/41) are on the player page's Player data panel, admin only. Session
records the request and then asks every service that holds the player's data in turn; the
dialog only records it and links to the request page. An erasure cannot be undone, so its dialog
says so and asks for the player's Name#tag to be typed (and on LIVE the environment word) before
the button is enabled. The Data requests page is the queue, players' own requests included (an
erasure a player asked for waits out a cool-down and shows when it is due); a request's page
lists each service's step with what it deleted, anonymised or kept, and offers Retry (failed),
Cancel (nothing has acted on it yet) and Download (a finished export) to an admin. The age and
consent correction (`PUT .../players/{id}/age`) has no screen yet: Session has no staff read of
the state to show beside it.

Grant reward is a form, then a review, then a result. The review restates the player, the
reward class, the reason and the wallet as it stands, and is where the confirmation is: a
button that names the action, and on LIVE the word `live` typed. The result shows the wallet
before and after, both as Economy reported them (the browser adds nothing up), and the ledger
entry the grant wrote, which is the audit record for a staff grant: it carries the reason and
`staff:<account>` as its reference, taken from the verified token. The wallet view also shows
the newest ledger entries, so a grant is visible there after one refresh. There is no amount and
no revoke: a grant names a configured reward class, and there is no route that takes a hand-made
grant back. A revoke would need a new Economy route, not a change to this page.

The Purchases tab lists the player's store purchases, newest first: state, product, store,
transaction id, price as the store reported it, what it granted, the reversal of a refunded or
revoked one (what was taken back, what could not be, and any debt), the review flag, and the
purchase's events, which are its audit trail. What the player owes across reversed purchases
is shown above the list. Refund (on a granted purchase) and Regrant (on a held, refunded or
revoked one) are drawn only for `live_ops` and up; below that the tab says why once. Both ask
for a reason, which Economy writes on the purchase's event with the staff account, and on LIVE
the word `live` typed. Neither moves money at the store: a refund here reverses the grant by
the purchase's refund policy, and the store's own refund is made in the store's console, which
the dialog says. A second press, or a purchase already in the asked-for state, answers
`changed: false` and the dialog says there was nothing to do.

## Announcements

`/content/announcements` composes the rows of the `announcements` namespace: a title and a
body per language, a published flag, an optional start and end, and an order. The page edits
the namespace's **draft**, not a store of its own, so the Config flow still owns everything
that matters: the draft is saved as a change set (with the namespace editor's merge editor on
a conflict), a version is cut with the same dialog, and the version ships through the release
composer, which carries the type-to-confirm gate for LIVE. An announcement therefore rolls back
with the release it shipped in, and its audit is Config's.

Publish and Unpublish on a row mark it published, or back to a draft, in the draft. Nothing
reaches players until the draft is saved, versioned and released, and the page says so beside
the buttons. The preview reads the draft with the rule a game applies (published, inside its
window, in the player's language or English, lowest order first), at a time you pick, and says
why a row is not shown. The body is plain text, as the namespace's schema stores it; the form
refuses text that looks like markup rather than showing players the tags. The schema is the
preset in `src/config/presets/announcements.ts` and `docs/reference/namespace-presets.md`, which
this page does not change.

## Curated recordings

`/content/recordings` is the one page of the Content section. A rule says which recordings
belong in a list (a lookback window, filters on tags and on the recordings' metadata, an
optional number to rank by, a size) and how often to recompute it; Patch evaluates every
enabled rule and serves the result at `?list=<name>`. The feature is opt-in: the
`patch.curation` namespace is seeded empty, and the page says so until a rule exists.

| What                   | API                                                                        | Gateway bar |
| ---------------------- | -------------------------------------------------------------------------- | ----------- |
| Live rule status       | `GET /api/admin/patch/curation`                                            | `viewer`    |
| Preview a rule         | `POST /api/admin/patch/curation/preview` (evaluates, stores nothing)       | `viewer`    |
| Tags and metadata seen | `GET /api/admin/patch/recordings/keys`, `GET /api/admin/patch/recordings`  | `viewer`    |
| Save the rules         | the `patch.curation` draft, `PATCH /api/admin/config/namespaces/.../draft` | `viewer`    |
| Version and publish    | the existing version dialog and release composer (type-to-confirm on live) | see above   |

The page has no write path of its own: rules are edited in the draft, saved as a change set
with the namespace editor's merge handling, versioned with its dialog, and published by the
release composer. Tags and metadata paths are free text; what Patch has seen is only offered
as suggestions.

## Adding a page

1. Add the route to `src/router/index.ts` with `minRole` (or `anySession` if it truly is
   for everyone), `title`, and, for a menu item, `nav: true`, `navGroup` and `navOrder`.
2. Add its row to the matrix above. `tests/unit/route-map.spec.ts` fails until the row
   matches, and `tests/unit/role-matrix.spec.ts` fails until the page is in its expected
   table.
3. Make sure the gateway route behind it is at least as strict as `minRole`.
