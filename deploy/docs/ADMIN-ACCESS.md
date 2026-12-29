# Admin access

How to reach the staff plane (`/admin/` and `/admin-auth/*`) and sign in. Read
this with `README.md`'s "Root account" section; the tunnel it uses is
`deploy/scripts/tunnel.sh`.

The staff plane is served by `gateway_dev`, which `deploy/compose.yaml`
publishes on the host's **loopback interface only**
(`127.0.0.1:8090`). You cannot open `http://<host>:8090/` from your own machine.
Instead you forward that port over SSH and work at `http://localhost:8090/`.
This is deliberate (decision 2 in `compose.yaml`): exposing `gateway_dev` would
also expose the unauthenticated `/admin-auth/*` and `/admin/` prefixes.

## 1. Prerequisites

1. **SSH access to the host.** If you do not have it, ask whoever runs the
   deployment to add your SSH public key; nothing in this guide works without
   it.
2. **`ssh` on your machine**, and `nc` (or `ss`/`netstat`) for the port check.
3. **Chrome or Firefox.** **Safari is unsupported for the tunnel.** The refresh
   cookie is `Secure; SameSite=Strict; Path=/admin-auth/`
   (`design/06-auth-identity-contract.md` §13). Safari refuses to set a `Secure`
   cookie on `http://localhost`, so sign-in appears to succeed and then drops
   you straight back to the login page. Chrome and Firefox treat `localhost` as
   a secure context and accept it.
4. **An out-of-band channel** for sending invite links: a direct message, your
   password manager's sharing feature, or similar. Never a public channel.

## 2. Start the tunnel

1. From a checkout of this repository, with your SSH login on the host:

   ```sh
   OTOMO_SSH=you@play.example.com deploy/scripts/tunnel.sh
   ```

2. It prints `open http://localhost:8090/admin/ — Ctrl+C to close` and stays in
   the foreground. Keep that terminal open for as long as you are working.
3. If `8090` is already taken on your machine, choose another local port:

   ```sh
   OTOMO_SSH=you@play.example.com LOCAL_PORT=8091 deploy/scripts/tunnel.sh
   ```

   Then use `http://localhost:8091/` everywhere below. **Invite and reset links
   always say `localhost:8090`** (admin-auth builds them from
   `ADMIN_AUTH_PUBLIC_URL`): with another local port, change the port in the link
   before opening it. The part after `#token=` is what matters.
`deploy/scripts/tunnel.sh --help` shows both variables.

## 3. First sign-in ever (root)

Do this once, with the operator who has SSH to the host. Root is the
break-glass account; it is the only account that can grant the `admin` role.

1. On the host, over SSH, read the root password:

   ```sh
   sudo cat ~/otomo/deploy/secrets/admin_auth/root_password
   ```

   The file is `0600` and owned by the admin-auth container's uid (`65532`),
   which is why `sudo` is needed. Adjust the path to wherever the checkout is.
   The value never leaves the host except into the browser over the tunnel.
2. With the tunnel running, open <http://localhost:8090/admin/> and sign in as
   `root@otomo.internal` with that password.
3. Root has **no MFA**, by design (decision D5). Its only job is creating
   personal admin accounts (decision D3: only root may grant `admin`). Do not
   use it day to day and do not share its password.

## 4. Inviting someone

An invite creates the account at acceptance time; it is one-time and expires in
72 hours.

1. Sign in as root (or as an `admin`) and open the **Users** page.
2. Choose **Invite**, enter the person's email and name, and pick a role:
   `viewer`, `live_ops`, or `admin`. Only root can grant `admin`.
3. Copy the one-time link. It is shown **once**; if you lose it, revoke the
   invite and create a new one.
4. Send the link out-of-band. It looks like
   `http://localhost:8090/admin/onboard#token=…` and only works through a
   running tunnel. The token is in the URL fragment, so it is never sent to the
   server in a request path or logged by the gateway.

> Not built yet: see §0. Until the Users page lands, create and list invites
> with the API calls in "Doing it from the API".

## 5. Accepting an invite

1. Start the tunnel (§2) — the link points at `localhost`, so it does nothing
   without it.
2. Open the invite link in Chrome or Firefox.
3. Set a password. The policy is at least 12 characters, not a common password,
   and not your email address or its local part.
4. You are signed in immediately after redeeming the link.
5. An `admin` account is required to enroll TOTP (authenticator app: scan the QR
   code or type the secret), and you save the 10 recovery codes that are shown.

> Not built yet: see §0. The SPA has no `/admin/onboard` route yet, and TOTP
> enrollment/recovery codes have no endpoint, so as of this build a redeemed
> invite signs the person in with a password only.

## 6. Everyday sign-in

1. Start the tunnel and open <http://localhost:8090/admin/>.
2. Enter your email and password. If you have a confirmed authenticator, enter
   the current 6-digit code when asked.
3. **Recovery code:** if you have lost the authenticator, choose the recovery
   option at the MFA prompt and enter one of your saved codes. Each code works
   once.
4. **Password reset:** ask an admin to issue one from the Users page (**Reset**).
   A reset link has the same shape, the same 72-hour expiry, and the same
   tunnel requirement as an invite; opening it lets you set a new password and
   signs you in.

## 7. Troubleshooting

| Symptom | Cause and fix |
|---|---|
| `tunnel: localhost:8090 is already in use.` | Another process (often a previous tunnel) holds the port. Close it, or run with `LOCAL_PORT=8091`. |
| Browser shows "connection refused" or cannot reach `localhost:8090`. | The tunnel is not running, or `gateway_dev` is down on the host. Check the host with `docker compose ps` and make sure `gateway_dev` is up. |
| Signed out immediately after signing in, or the session does not survive a reload. | You are using Safari, or you opened `http://<host>:8090` instead of `http://localhost:8090`. Use Chrome/Firefox and `localhost` (see §1). |
| Invite or reset link says the link is invalid/expired. | The 72-hour window passed, it was already used, or it was revoked. Ask an admin to issue a new one. |
| Lost the authenticator, and no recovery code left. | Use a recovery code if you still have one. There is **no** self-service or admin MFA-reset endpoint in this build, so with no code the account cannot recover its second factor through the UI. This is a known gap (§0). |
| `Permission denied (publickey)` from the tunnel script. | Your SSH key is not installed for the target account, or `OTOMO_SSH` names the wrong user/host. Ask the host operator. |
| The maintenance screen shows an error, and the browser's network tab shows `401` or `503` on `/api/admin/ops/maintenance`. | `401` is a missing or expired staff token: sign in again. `503` is the deployment's ops admin key set: `GATEWAY_DEV_OPS_ADMIN_KEY_PATHS` (on `gateway_dev`) or `OPS_ADMIN_KEY_PATHS` (on `ops`) is unset or names a key file that is not there. Generate them with `deploy/scripts/generate-secrets.sh`, then restart both services. `check-compose.sh` fails on a half-wired set. |

## 8. Rotating the root password

The root password is read from a file; rotation writes a new value and updates
the stored hash in one step. Run it on the host, as root:

```sh
sudo ~/otomo/deploy/scripts/rotate-root-password.sh
```

It keeps the old value in `root_password.previous` while
`admin-auth bootstrap-root -rotate` runs, and restores it if that fails.
`-rotate` also revokes every live root session, so anyone signed in as root is
signed out. The new password is read the same way as before (§3).

## 9. Operating more than one environment

**Deprecated.** Console federation replaces this relay (docs/guide/federate-deployments.md has the
migration). It keeps working, unchanged, for the deprecation window in
docs/reference/compatibility.md, and gateway_dev logs a warning while it is configured.

The live game (production) and the test copy of it (staging) are separate stacks on separate
hosts, each with its own gateway_dev, admin-auth and staff accounts. The production
gateway_dev can relay the admin console to staging, so one console, one tunnel to production
and one browser tab operate both. Staff **sign in once per environment**: the two never share
an account, a password, a token or a session.

### How it fits together

```
browser --ssh tunnel--> NAS 127.0.0.1:18090 -> gateway_dev (production)
                                                   |  /env/staging/...  (token passed through)
                                  NAS 127.0.0.1:18091 --autossh--> school VM 127.0.0.1:8090
                                                                   gateway_dev (staging)
```

The NAS reaches the VM over the existing autossh tunnel; the VM never reaches the NAS. The
tunnel gets one more forward, next to the Jenkins (5008) and registry (15000) ones:
`NAS 127.0.0.1:18091 -> VM 127.0.0.1:8090` (`-L 127.0.0.1:18091:127.0.0.1:8090`).

### Reaching the forward from the container

The forward listens on the NAS host's loopback, and gateway_dev runs in a container (in the
`otomo-prod` incus container, on the `otomo-net` bridge, whose subnet `172.31.251.0/24` is
fixed in `compose.yaml`). A container cannot see its host's loopback, so one of these has to
carry the forward to an address the container can reach. From least to most exposed:

1. **A listener on the otomo-net bridge's gateway address, `172.31.251.128:18091`
   (recommended).** Only containers on `otomo-net` (and the machine that owns the bridge) can
   reach it; nothing on the LAN can. In the registry: `upstream: http://172.31.251.128:18091` with
   `allow_non_loopback: true`. With gateway_dev inside the `otomo-prod` incus container and the
   forward on the NAS host, the host-to-container hop is an incus proxy device that listens
   inside the container on that address and connects to the host's `127.0.0.1:18091`:
   `incus config device add otomo-prod staging-fwd proxy bind=instance listen=tcp:172.31.251.128:18091 connect=tcp:127.0.0.1:18091`.
   The address only exists once `docker compose up` has created `otomo-net`, so add the device
   after the stack is up, and bring it up again after a reboot in that order.
2. **`extra_hosts: ["host.docker.internal:host-gateway"]` on gateway_dev.** The name then
   resolves to the _default_ bridge's gateway (usually `172.17.0.1`), not otomo-net's, so the
   forward must listen there, which every container on the default bridge can then reach. In the
   registry: `upstream: http://host.docker.internal:18091` (no `allow_non_loopback` needed).
3. **`network_mode: host` on gateway_dev, upstream `http://127.0.0.1:18091`.** The widest, and
   it also removes the compose service names (`admin-auth`, `config`, ...) that gateway_dev
   uses, so it is not usable here.

None of this has been exercised on a real two-host setup yet. Check option 1 from the
gateway_dev container's network with `curl -si http://172.31.251.128:18091/api/admin/env`: a `401`
JSON answer is the remote gateway_dev saying it needs a token.

### Turning it on

1. Add the forward to the autossh tunnel and confirm
   `curl -si http://127.0.0.1:18091/api/admin/env` on the NAS host answers `401`.
2. Copy `deploy/environments.example.yaml` to `deploy/environments/environments.yaml` (it is
   git-ignored; the directory is mounted read-only into gateway_dev) and set `upstream:` to the
   address from the previous section. `name` must equal the remote's own environment name
   (`staging`), because the admin console compares them.
3. Set `GATEWAY_DEV_ENVIRONMENTS_FILE=/etc/otomo/environments/environments.yaml` in
   `deploy/.env` and `docker compose up -d gateway_dev`. A mistake in the file stops gateway_dev
   with a message naming it (`docker compose logs gateway_dev`); fix it and start again.
4. Open the console. A **Working on** dropdown appears in the strip at the top: the live game
   (red strip, the word PRODUCTION) and the test copy of the game (violet strip, the word
   STAGING). Leaving `GATEWAY_DEV_ENVIRONMENTS_FILE` unset keeps the single-environment
   console, with no dropdown, exactly as before.

The staging stack needs nothing new: it sets `GATEWAY_DEV_ENVIRONMENT` from its profile like
every stack and answers `GET /api/admin/env` itself.

### How staff use it

- Open the console (`http://localhost:8090/admin/`) and pick an environment in the dropdown.
  Choosing another environment opens it at `/admin/dashboard?env=staging`; no `env` in the
  address is the environment that served the page. Bookmarks keep working, and a reload stays in
  the environment it was in.
- Each environment asks for its own sign-in ("Sign in to Test copy of the game"). A person with
  an account in only one of them uses only that one. Both sessions can stay signed in at once.
- The page asks the environment which one it is, and compares that with what was chosen. If the
  two disagree it blocks the page and refuses every change, and tells you to ask whoever looks
  after the servers to check the list.
- **Every change in the live game asks you to type `production`**, in a dialog that names the
  environment and what is about to be sent. Changes in the test copy do not. Success messages
  say which environment took the change.
- If the test copy cannot be reached (usually the tunnel is down) the page says "unreachable
  since HH:MM", with a Try again button; the live game keeps working.

### Troubleshooting

| Symptom                                                                     | Cause and fix                                                                                                                                                                                                                                                                                  |
| --------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| gateway_dev will not start: `GATEWAY_DEV_ENVIRONMENTS_FILE: environments file ...` | The registry file is wrong; the message names the entry and the rule. The common ones: an upstream on a host that is not loopback or `host.docker.internal` without `allow_non_loopback: true`; a name that is not lowercase letters, digits and `-`; `GATEWAY_DEV_ENVIRONMENT` unset. |
| No dropdown.                                                                | `GATEWAY_DEV_ENVIRONMENTS_FILE` is unset or empty, or the console has not signed in yet (the list is read after sign-in).                                                                                                                                                                      |
| "... is unreachable since ...".                                             | The relay could not reach the remote gateway_dev: the autossh forward is down, the incus proxy device is not running, or the VM stack is. Check `curl -si http://127.0.0.1:18091/api/admin/env` on the NAS host, then the container hop above.                                                  |
| `unknown_environment` / 404 on `/env/staging/...`.                          | The name in the address is not in the registry, or the registry is not loaded (the variable is unset).                                                                                                                                                                                         |
| "This page is not showing what you chose".                                  | The environment that answered says it is a different one (a registry entry pointing at the wrong stack, or `name`/`kind` not matching the remote's profile). Fix the registry.                                                                                                                  |
| Signed out of one environment but not the other.                            | Expected: each has its own refresh cookie (`__Host-otomo_refresh_staging` for the relayed one) and its own accounts.                                                                                                                                                                           |
| `508 relay_loop`.                                                           | An entry's upstream resolves back to this gateway_dev. Point it at the other host.                                                                                                                                                                                                             |
| `502 env_response_too_large` / `504 env_timeout`.                           | Raise `max_response_bytes` or `timeout` for that entry, or look at why the remote is slow.                                                                                                                                                                                                     |

## Maintenance state

`GET` and `PUT http://localhost:8090/api/admin/ops/maintenance` carry the same
record the **Live ops → Maintenance** page edits. A `viewer` may read it; only
`live_ops` and `admin` may write. `ops` itself authenticates by key rather than
by token, so `gateway_dev` replaces your token with the key for your own role
before forwarding: a `503` here means the deployment's key set is missing, not
that your role is too low (that is a `403`).

## Doing it from the API (until the UI exists)

With the tunnel running and a bearer token from signing in, the user-management
API is reachable at `http://localhost:8090/api/admin/users*`. For example, to
invite an admin (root only) and get the one-time link:

```sh
curl -sS -X POST http://localhost:8090/api/admin/users \
  -H "Authorization: Bearer $STAFF_TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"email":"new.admin@example.com","name":"New Admin","role":"admin"}'
```

The response carries `invite_url`, which is the `…/admin/onboard#token=…` link
to send. To redeem an invite or reset without the SPA, POST the token and new
password to the public endpoint:

```sh
curl -sS -X POST http://localhost:8090/admin-auth/onboard \
  -H 'Content-Type: application/json' \
  -d '{"token":"<token from the fragment>","password":"<your new password>"}'
```
