# adminui

The Config and Dashboard WebUI: an Ionic + Vue single-page app served at `/admin/`.

It is the frontend for two backends that already exist as skeletons, `services/config`
(authoring: namespaces, drafts, versions, releases, audit) and `services/dashboard`
(observability: overview, time series, log tail, merged audit). It reaches them through
`gateway_dev`, the staff gateway, never through the player gateway.

## Why it is shaped this way

Three constraints drive almost every decision here, and none of them are obvious from the
file tree.

**The `/admin/` prefix is not stripped.** `gateway_dev`'s routes all leave `StripPrefix`
empty, so a request for `/admin/dashboard` reaches this container still carrying
`/admin/`. Vite's `base` is therefore `/admin/`, the router's history base is
`import.meta.env.BASE_URL`, nginx serves the app _at_ `/admin/`, and `env.json` lives at
`/admin/env.json`. Getting any of those four wrong produces a blank page on a deep link.

**Everything is same-origin.** The SPA and its API are both served through `gateway_dev`,
so the API base URL is the empty string in production and CORS is not on the critical
path. Local development uses Vite's `server.proxy` rather than cross-origin fetches, which
keeps it that way. `GATEWAY_DEV_CORS_ALLOWED_ORIGINS` is parsed by the gateway but read by
nothing, so a cross-origin design is not implementable today in any case.

**This app is product and game agnostic, and that is load bearing.** Nothing in the SPA
knows any game's master tables or schemas. A Config namespace is arbitrary JSON plus its
own JSON Schema; the editor is built from the schema, and the optional presentation
metadata is data a project authors, never code in this repo.

## Status

The shell, the build, the transport and the sign-in path. The routes, the app shell and
the fixture API exist; `src/api/client.ts` is the only place the SPA talks HTTP, and it
carries the COM-5 error shape, the in-memory bearer token and the single-flight refresh
after an expiry, all covered by unit tests. `src/stores/session.ts` holds the staff
session and registers that refresh with the client.

`src/auth/guard.ts` is the whole navigation policy, and there is no second copy of it: an
anonymous visitor is sent to `/login` carrying the path they asked for, a signed-in visitor
whose roles do not reach a route is sent to `/denied` rather than somewhere they will be
refused again, and the shell's navigation is derived from the same route table, so the menu
and the guard cannot disagree about who may see what.

Every screen is real. Sign-in, the second factor and `/denied` carry the reference id a failure
shows and the role ladder in `src/auth/roles.ts` that mirrors `gateway_dev`'s; the Config side is a
namespace list and a schema-driven editor with a raw-JSON tab and the 409 conflict dialog; the
Dashboard side is the overview, the log tail and the merged audit. Views live in `src/views/<area>/`
and the modules they share in `src/config/`. See `design/00-common-stack.md` WEB-1 to WEB-8 for the
deliverable set and this service's commit history for the order it landed in.

The editor's form renderer is hand-rolled over the schema subset the namespaces use
(`src/config/controls.ts`), with the layout coming from the schema plus the optional
`ui.presentation` envelope (`src/config/presentation.ts`). `design/02-config.md` names JSON Forms and
jsondiffpatch for CFG-D2 and CFG-D5, the deep module tickets: neither package is a dependency here,
and `src/config/diff.ts` records why this service diffs documents itself. An envelope can never make
a field unreachable: a field it names that the schema lacks is ignored, and a field the schema has
that it names nowhere is appended to a trailing group.

**Who can open what** is documented in [`ROUTE-MAP.md`](ROUTE-MAP.md): the menu sections, the
role-to-route matrix, and what a direct URL does for each kind of visitor. The router guard refuses a
page the role does not reach (the 403 page at `/denied`), the menu hides the same pages from the same
route table, and a test fails if the document and the table disagree.

Four things are worth knowing before reading the code:

- **`/admin/env.json` is loaded before the app mounts**, and a missing or malformed file
  renders a readable failure panel rather than a blank page. So does a missing or unrecognised
  `environment` (`dev`, `staging`, `live`): there is no default environment, and the shipped
  `public/env.json` carries none. A deployment gets its env.json rendered from the build profile
  (`deploy/docs/PROFILES.md`); only the Vite dev server and mock mode fall back to `dev`.
- **The auth calls are coded against the proposal in `design/06-auth-identity-contract.md`,
  not against a service that exists.** PHP Admin Auth is out of this repository. If the
  real endpoints disagree, `src/api/auth.ts` changes and nothing else does.
- **Mock mode remembers a session across a page reload** (in `sessionStorage`), because
  without that a reload is indistinguishable from being signed out and the guard's restore
  path cannot be tested at all. The real server keeps the refresh token in an httpOnly
  cookie that a service worker cannot set; the note in `src/mocks/handlers.ts` explains the
  substitution.
- **The tests are Vitest unit and view tests, plus a Playwright suite (`tests/e2e`) that
  runs in CI** (the `adminui-e2e` job in `.github/workflows/ci.yml`) against the fixture API.
  It covers the update gate, maintenance and player grant flows with their preview,
  confirmation and audit entry; a keyboard-only run of the maintenance preview and the grant,
  with the dialogs' focus trap and Escape (`keyboard.spec.ts`); and labels and colour contrast
  on the M2 screens in light and dark (`accessibility.spec.ts`, using the in-page checker in
  `tests/e2e/a11y.ts`, which needs no extra dependency and proves itself against planted
  failures first).

## Running it

Requires Node 24 (`.nvmrc` pins it).

```
npm ci
npm run dev          # http://localhost:5173/admin/
npm run dev:mock     # the same, against the fixture API instead of a gateway
npm run build        # vite build, emitting dist/
npm run lint
npm run typecheck
npm run test         # Vitest
npm run e2e          # Playwright, against its own dev:mock on port 5199
```

`npx playwright install chromium` is needed once before the first `npm run e2e`; the
browsers are not a dependency and are not installed by `npm ci`.

Mock mode runs as `dev`, which asks for no typed confirmations. A spec about what LIVE asks for
calls `serveAsLive(page)` from `tests/e2e/fixtures.ts` before its first navigation: it answers
that page's `env.json` as `live`, so the production banner and the "Type production to confirm"
gates appear without editing `public/env.json`. Navigate inside the app after signing in where
a test depends on what it changed: a full page load restarts the fixture API.

`npm run dev` proxies `/api` and `/admin-auth` to `VITE_DEV_PROXY_TARGET`, defaulting to
`http://127.0.0.1:8090`, which is where `services/gateway_dev` listens in the manual test
setup (`services/gateway_dev/testdata/manual/TESTING.md`).

## More than one environment

One console can work in the live game (`production`) and in a test copy of it (`staging`)
that runs on another host. The gateway that serves the page relays `/env/<name>/...` to the
other environment's gateway (`services/gateway_dev`, `internal/envrelay`; the registry file is
`deploy/environments.example.yaml`). Each environment keeps its own staff accounts, so each
needs its own sign-in.

- **Choosing.** `?env=<name>` in the address names a relayed environment; no `env` is the
  environment that served the page. The choice is fixed for the life of a page: the dropdown
  in the header ("Working on") opens the other environment by address, so nothing the first
  one loaded (stores, caches, tokens held in memory, requests in flight) can leak into the
  second. The router keeps `?env=` on every in-app address, so a reload or a bookmark never
  lands in the wrong environment. Code: `src/shell/selection.ts`, `src/stores/environment.ts`.
- **Sessions.** Tokens stay in memory, as before. The API client holds one slot per
  environment and prefixes a relayed environment's calls with `/env/<name>`
  (`src/api/client.ts`). The refresh cookie is per environment
  (`__Host-otomo_refresh_<name>`, renamed by the relay), so each session survives the
  navigation that switches environment. The sign-in screen says which environment it is for.
- **The server decides what an environment is.** After sign-in the page asks
  `GET /api/admin/env` and compares the answer with what was chosen. A disagreement blocks the
  page with an alert and refuses every change (`EnvironmentGuard.vue`).
- **Banner.** A strip above everything, on the sign-in screens too: solid red with the word
  PRODUCTION, violet with the word STAGING, neutral for dev. The word, not the colour, says
  which. Plain-language names (the live game, the test copy of the game) are in
  `src/shell/environment.ts`, with a tooltip on the dropdown.
- **Changes.** Every call that changes something passes `src/shell/mutationGate.ts`. It is
  refused until the environment has been verified, and in production (or an environment that
  would not say what it is) it waits for the word `production` in a dialog that names the
  environment and the request (`EnvironmentConfirmHost.vue`). A POST that only asks a question
  says `mutates: false`. Screens that already ask for a word of their own (maintenance, the
  update gate, grants, disbanding a party) take the same word and call `preapproveNextChange`
  so it is typed once. Success toasts name the environment.
- **Unreachable.** If the relay cannot reach an environment (usually the tunnel is down) the
  page says "unreachable since HH:MM", with a retry; the header, and so the other environment,
  stays usable.
- **Mock mode** (`npm run dev:mock`) simulates `staging` (answers, as itself) and `lab`
  (never answers) next to the local environment: `src/mocks/environments.ts`. Set
  `"environment": "live"` in `public/env.json` to see the production confirmations.

## Change proposals (Review)

`/config/proposals` lists the proposals live_ops write and an admin decides (Config design
§5c). Any role can read it; Approve and Reject are admin's, Withdraw is the author's, and
approving on `live` asks for the word typed. The nav shows the pending count on the item.

Which channels route live_ops through approval is the service's `CONFIG_APPROVAL_CHANNELS`.
The console learns it from `approval_channels` in the `GET /proposals` answer, so it needs
no route, no `env.json` field and no rebuild: on a listed channel a live_ops session's
composer reads "Propose change" and sends the same body to `POST /proposals`. If the list
cannot be read the composer behaves as before and Config still refuses what it must.

In the sandbox (`npm run dev:mock`) `staging` is the approval channel and two proposals are
seeded: sign in as `liveops@example.com`, compose a staging release and propose it, then
sign in as `admin@example.com`, open Review and approve it.

## Release flow and screenshots

The release composer prefills its message and the oldest allowed game version from
`GET /api/admin/config/releases/suggest?channel=` (Config computes it from the diff between the
selection and the channel head; the sandbox has a twin in `src/mocks/releaseSuggest.ts`). Both fields stay
editable and carry a Suggested mark and a reset; publishing goes through a review step; after a publish
the page offers Undo (admin) and Copy release notes. Background and the research behind it:
`docs/ux/release-flow-research.md`.

`npm run ux:shots -- --out <dir>` takes screenshots of the SPA in mock mode with headless Edge (or Chrome
via `UX_BROWSER`); it needs a browser on the machine, downloads none and is not part of `npm test`. The
visual audit and its findings are in `docs/ux/audit.md`.

## Image

`dockerfile` builds `dist/` on `node:24-bookworm-slim` and serves it from
`nginxinc/nginx-unprivileged:1.29-alpine`: the non-root variant, which is why it listens on
**8080**, the same container port `ci/services/Jenkinsfile` maps `${PORT}:8080` to for every
service, so this one needs no port parameter of its own. There is no Node in the final
image.

```
docker build -t otomo-adminui:staging services/adminui
docker run --rm -p 5010:8080 otomo-adminui:staging  # http://localhost:5010/admin/
```

`nginx.conf` is a server block, not a whole config. It is dropped into
`/etc/nginx/conf.d/` so the base image's own non-root settings (its user, its pid file
under `/tmp`) survive, and the base image's `default.conf` is deleted in the same step,
because it listens on 8080 as well and which of the two nginx treats as the default server
would otherwise decide whether a request reaches this app or the welcome page.

Three things in it follow from `gateway_dev` not stripping the `/admin/` prefix
(`internal/router/dev.go` sets no `StripPrefix`, and `internal/proxy/proxy.go` only
rewrites a non-empty one), so the app really is served _at_ `/admin/`, exactly matching
Vite's `base`:

- WEB-6's literal `try_files $uri /index.html` is written as `/admin/index.html`; at the
  origin root that fallback would not resolve;
- `/admin/assets/` is cached for a year and marked `immutable` (every filename in it is
  content-hashed), while `/admin/index.html` and `/admin/env.json` are `no-cache`: their
  names never change, and a cached `env.json` is how a deployment's override gets ignored;
- the origin root answers 404 rather than serving the app, so the bundle is reachable at
  exactly one URL.

A deployment may replace `/usr/share/nginx/html/admin/env.json` to point the same image at
a different API, which is what makes one image serve dev, staging and live (WEB-2).

**What has been run.** There is no Docker on the machine this service was written on, so the
image was built and run on a second one (Docker 29.8.1, 2026-09-22). Everything above was
checked there:

- `docker build` succeeds. The image is built from `nginxinc/nginx-unprivileged`, declares
  `User=101` and the base image's `docker-entrypoint.sh`, and contains no Node:
  `command -v node` in the runtime image finds nothing;
- the container runs as uid 101, and `/etc/nginx/conf.d` holds `adminui.conf` alone, so the
  base image's `default.conf` is not a second server block answering 8080;
- `/admin/` is 200 with `no-cache`, a deep link (`/admin/dashboard`, `/admin/config/namespaces`)
  is 200 with `index.html` and that same `no-cache`, `/admin` redirects, and the origin root
  is 404;
- `/admin/env.json` is 200 with `no-cache` and the shipped body (no `environment`; a deployment mounts its rendered one), the hashed assets are
  200 with exactly one `Cache-Control: public, max-age=31536000, immutable`, and a missing
  path under `/admin/assets/` is 404 rather than a fallback;
- a JS asset comes back gzipped, the `Server` header carries no version, and `SIGTERM` exits 0.

The same checks were then run with the container as the `adminui` upstream of a real
`gateway_dev`: the bundle, `env.json` and both cache headers survive the proxy hop, a staff
route with no token returns the COM-5 `missing_token` envelope with a request id, and a
`Set-Cookie` from an `/admin-auth/` upstream arrives intact with `HttpOnly`, `Secure`,
`SameSite=Strict` and `Path` unchanged (the cookie is now `__Host-otomo_refresh`, `Path=/`;
see doc 06 §13.2). That last one is the assumption the refresh design in
`src/api/client.ts` rests on.

The run also turned up one thing worth knowing, with no change needed. **A bare `/admin` never
reaches nginx in production.** `nginx.conf`'s `return 301 /admin/` is absolute and names
nginx's own listen port, so a direct request gets `Location: http://<host>:8080/admin/`, which
would be the wrong scheme and port behind the gateway. The browser never sees it: the
gateway's own `ServeMux` answers the prefix redirect first, with a relative `Location:
/admin/`. The directive is therefore a correct guard for anyone reaching the container
directly, and dead code in the deployed topology.

## Security headers

`security-headers.conf` is included at the server block and again in every location that sets an
`add_header` of its own, because nginx drops inherited headers in exactly that case; the policy test
in `tests/unit/nginx-headers.spec.ts` fails if a future location forgets it. Every header is sent
with `always`, so 404s and redirects carry them too.

The Content-Security-Policy is `default-src 'self'` with `script-src 'self'` and no `'unsafe-eval'`,
which is why local schema validation uses an interpreter rather than a compiler (see
`src/config/validation.ts`). `style-src` additionally allows `'unsafe-inline'`: Ionic and CodeMirror
inject `<style>` elements at runtime, inline styles cannot run code, and `script-src` stays strict.
`img-src` allows `data:` for the TOTP enrollment QR code, which is a PNG data URL, and for Ionic's
inline-SVG icons. `connect-src` is `'self'` because the API is same-origin through `gateway_dev`; a
deployment that sets `env.json`'s `apiBaseUrl` to another origin must add that origin to
`connect-src`. The snippet also sets `X-Frame-Options: DENY` and `frame-ancestors 'none'`,
`X-Content-Type-Options: nosniff`, and `Referrer-Policy: same-origin`.

Check them on a running container (or through `gateway_dev`) with:

```
curl -I http://localhost:5010/admin/
curl -I http://localhost:5010/admin/assets/<hashed-asset>.js
```

## Notes for the reader

**`release` is overloaded.** A Config release is an immutable built artefact of a
namespace. Patch also has a release concept. They are different things sharing a word;
this app only ever means the Config one.

**Role gating in the SPA is UX only.** `meta.minRole` on a route hides a control a role
cannot use. It is not an authorization check and must never be treated as one: the gateway
refuses the request regardless of what the browser renders.

**A 401 and a 403 mean different things.** `missing_token`, `invalid_signature`,
`expired`, `aud_mismatch`, `iss_mismatch` and `invalid_token` are 401 and mean the token is
unusable, so replacing it may help. `insufficient_role` is 403 and means the token is fine
and under-privileged, so refreshing it is pointless. The two must not be handled the same
way.
