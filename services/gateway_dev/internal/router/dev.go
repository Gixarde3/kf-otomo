package router

import "github.com/otomo-live/otomo/services/gatepolicy"

// The two route classes of this table (02-ops-gates §9). Neither is ever gated: a
// maintenance window never closes the staff plane (R23, R31).
const (
	classAdminRead  = string(gatepolicy.ClassAdminRead)
	classAdminWrite = string(gatepolicy.ClassAdminWrite)
)

// BuildRoutes returns the route table for the admin and dev gateway
// (techspec §5.2, admin half).
//
// This is the only table, and there is no flag that selects another. The player
// routes live in services/gateway, which is a separate binary, so no environment
// variable on this container can widen what it serves. Every protected route here
// is GroupStaff: verified against admin-auth's JWKS and admin-auth's issuer and
// audience, never against the player Auth service.
//
// GroupPlayer still exists as a constant and no route uses it. That is
// deliberate rather than leftover: middleware_test.go's cross-domain cases
// (TestPlayerTokenOnStaffRouteIsRejected, TestSharedKeyCrossDomainIsRejectedOnIssuer)
// build their own two-domain registries to prove a player token cannot be
// accepted here, and they need the constant to write that claim down.
//
// Every row has a class (R26). A row that takes any method is admin.write, because it
// carries the upstream's writes; the admin UI's static files are the one read. Neither
// class is ever gated, so the split is for the dashboard, not for a window.
//
// Role bars are the coarse edge check; every upstream re-checks per route.
// /api/admin/config/ is gated at viewer because Config's own table is the finer
// one (reads are viewer, writes live_ops or admin), and a stricter edge would
// make every read 403 for a viewer before Config ever saw it. The Config
// routes the edge does hold higher is the live publish, which is the boundary
// between rehearsal and what players receive.
func BuildRoutes() []Route {
	return []Route{
		// admin-auth rate-limits and logs per client, so it must not trust a
		// client-built X-Forwarded-For chain.
		{Method: "*", Pattern: "/admin-auth/", Upstream: "adminauth", Group: GroupPublic, SetForwarded: true, ForwardCookies: true, Class: classAdminWrite},
		{Method: "*", Pattern: "/admin/", Upstream: "adminui", Group: GroupPublic, Class: classAdminRead},
		{Method: "*", Pattern: "/api/admin/config/", Upstream: "config", Group: GroupStaff, MinRole: RoleViewer, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/config/channels/live/releases", Upstream: "config", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		// The release form's suggested version and message (a read, viewer): Config computes it
		// from the draft set and the channel head. It has its own row so the policy table states
		// it; it would ride the prefix at the same bar.
		{Method: "GET", Pattern: "/api/admin/config/releases/suggest", Upstream: "config", Group: GroupStaff, MinRole: RoleViewer, Class: classAdminWrite},
		// Archiving a Config namespace (there is no delete) changes what a release may contain,
		// so it is admin in Config's own table; the edge holds it at the same bar for the same
		// reason as the live publish. The wildcard rows are more specific than the prefix above.
		{Method: "POST", Pattern: "/api/admin/config/namespaces/{ns}/archive", Upstream: "config", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/config/namespaces/{ns}/unarchive", Upstream: "config", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		// Row icons for the table editor (design/17 GWD-7): Config serves a stored PNG or
		// WebP by its hash, sniffed and nosniff, to any staff role. Its own row so the
		// policy table states it is a viewer read; it would ride the prefix at the same bar.
		{Method: "GET", Pattern: "/api/admin/config/images/{sha256}", Upstream: "config", Group: GroupStaff, MinRole: RoleViewer, Class: classAdminRead},
		// Asset upload: more specific than the /api/admin/config/ prefix, so
		// ServeMux resolves it first. live_ops matches Config's own bar for an
		// upload. Upload clears both deadlines because 512 MiB cannot fit in the
		// server-wide read or write timeout. /packs is the deprecated name for the
		// same upload and keeps the same row for the deprecation window.
		{Method: "POST", Pattern: "/api/admin/config/assets", Upstream: "config", Group: GroupStaff, MinRole: RoleLiveOps, MaxBody: 512 << 20, Upload: true, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/config/packs", Upstream: "config", Group: GroupStaff, MinRole: RoleLiveOps, MaxBody: 512 << 20, Upload: true, Class: classAdminWrite},
		// Chunked, resumable uploads (Config design §4c): an asset larger than one request
		// arrives as chunks of at most CONFIG_UPLOAD_CHUNK_MAX_BYTES (64 MiB). The chunk route
		// carries bytes, so it has its own body cap and clears the deadlines like the upload
		// above; opening, reading, completing and aborting a session are small JSON calls at
		// the same live_ops bar.
		{Method: "POST", Pattern: "/api/admin/config/assets/uploads", Upstream: "config", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		{Method: "PUT", Pattern: "/api/admin/config/assets/uploads/{id}", Upstream: "config", Group: GroupStaff, MinRole: RoleLiveOps, MaxBody: 64 << 20, Upload: true, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/config/assets/uploads/{id}/complete", Upstream: "config", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		// Change proposals (Config design §5c): live_ops propose and withdraw, an admin
		// decides. Config's own table says the same; the edge holds the bars so a
		// viewer or live_ops token is refused before it reaches Config. The proposal
		// reads (GET list and GET one) are viewer and ride the /api/admin/config/ prefix.
		{Method: "POST", Pattern: "/api/admin/config/proposals", Upstream: "config", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/config/proposals/{id}/withdraw", Upstream: "config", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/config/proposals/{id}/approve", Upstream: "config", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/config/proposals/{id}/reject", Upstream: "config", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		{Method: "*", Pattern: "/api/admin/dashboard/logs/tail", Upstream: "dashboard", Group: GroupStaff, MinRole: RoleViewer, Stream: true, Class: classAdminWrite},
		{Method: "*", Pattern: "/api/admin/dashboard/", Upstream: "dashboard", Group: GroupStaff, MinRole: RoleViewer, Class: classAdminWrite},
		// The ops admin API (02-ops-gates OG-2, OG-10). ops serves it on its
		// internal listener (:8081), beside the snapshot, and admits a service
		// key per staff role rather than a token (decision G7 moves it to staff
		// JWTs later). The browser never holds that key, so these routes set
		// UpstreamKeySet: the edge verifies the token and the role as it does for
		// every other admin route, then presents the key for the role the token
		// proved. Reads are viewer; the write is live_ops, the same bar as the
		// screen and as ops's own table.
		{Method: "*", Pattern: "/api/admin/ops/", Upstream: "ops", Group: GroupStaff, MinRole: RoleViewer, UpstreamKeySet: KeySetOpsAdmin, Class: classAdminWrite},
		{Method: "PUT", Pattern: "/api/admin/ops/maintenance", Upstream: "ops", Group: GroupStaff, MinRole: RoleLiveOps, UpstreamKeySet: KeySetOpsAdmin, Class: classAdminWrite},
		// The update gate (02-ops-gates OG-9). Its own row for the same reason as the
		// maintenance write: the prefix above is the viewer read, and a save raises
		// the bar to live_ops here rather than in the screen, whose gate is the
		// experience and not the boundary.
		{Method: "PUT", Pattern: "/api/admin/ops/update-gate", Upstream: "ops", Group: GroupStaff, MinRole: RoleLiveOps, UpstreamKeySet: KeySetOpsAdmin, Class: classAdminWrite},
		{Method: "*", Pattern: "/api/admin/session/", Upstream: "session", Group: GroupStaff, MinRole: RoleViewer, Class: classAdminWrite},
		// A player's export and erasure (design/41): asking for one, downloading an export,
		// cancelling and retrying are admin in Session's table, and the edge holds them at the
		// same bar, as it does the live publish. The queue and one request's audit ride the
		// prefix above at viewer. The age correction is live_ops in Session's table.
		{Method: "POST", Pattern: "/api/admin/session/players/{id}/data-requests", Upstream: "session", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		{Method: "GET", Pattern: "/api/admin/session/data-requests/{request_id}/bundle", Upstream: "session", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/session/data-requests/{request_id}/cancel", Upstream: "session", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/session/data-requests/{request_id}/retry", Upstream: "session", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		{Method: "PUT", Pattern: "/api/admin/session/players/{id}/age", Upstream: "session", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		// The economy's staff surface: read a player, read their journal, run reconciliation, and
		// grant by hand. The literal grants path is more specific than the wildcard, so ServeMux
		// resolves a hand-made grant against RoleLiveOps while the reads stay at RoleViewer — the
		// same two-entry shape config's live publish uses.
		{Method: "POST", Pattern: "/api/admin/economy/grants", Upstream: "economy", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		{Method: "*", Pattern: "/api/admin/economy/", Upstream: "economy", Group: GroupStaff, MinRole: RoleViewer, Class: classAdminWrite},
		// A store purchase reversed or granted again by hand (design/47): live_ops at the edge as in
		// the economy's table, like the hand-made grant. Reading a player's purchases rides the
		// prefix at viewer.
		{Method: "POST", Pattern: "/api/admin/economy/purchases/{id}/refund", Upstream: "economy", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/economy/purchases/{id}/regrant", Upstream: "economy", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		// A gift campaign sent or cancelled: value to one player, a list, or everyone, so live_ops at
		// the edge as in the economy's table. Reading campaigns and the gift options rides the prefix.
		{Method: "POST", Pattern: "/api/admin/economy/gift-campaigns", Upstream: "economy", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/economy/gift-campaigns/{id}/cancel", Upstream: "economy", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		// Telemetry and crash reporting (design/36), an optional service. Reads are viewer, and so is the
		// prefix; triage (resolve, ignore, reopen a crash group) changes what the whole team sees as open,
		// so it is live_ops, the same two-entry shape as the economy's hand-made grant. The telemetry
		// service re-checks the token and the role per route. Everything these routes return that came
		// from a client is text a UI must render as text (the service marks it text_encoding "plain").
		{Method: "*", Pattern: "/api/admin/telemetry/", Upstream: "telemetry", Group: GroupStaff, MinRole: RoleViewer, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/telemetry/crashes/{id}/resolve", Upstream: "telemetry", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/telemetry/crashes/{id}/ignore", Upstream: "telemetry", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/telemetry/crashes/{id}/reopen", Upstream: "telemetry", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		// Regions (design/40), served by the optional fleet service. The view is a viewer read; everything
		// under it is admin: adding a region and minting an enrolment token decide which hosts may join this
		// control plane's regional link, and removing a region stops its gameplay. The fleet service
		// re-checks the token and the role, and refuses service accounts as the scope gate does here.
		{Method: "GET", Pattern: "/api/admin/fleet", Upstream: "fleet", Group: GroupStaff, MinRole: RoleViewer, Class: classAdminRead},
		{Method: "*", Pattern: "/api/admin/fleet/", Upstream: "fleet", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		// The AI egress service (design/45), an optional service. Status, usage and drafts are open to
		// every staff role (a draft's cost is held by the caller's role budget, in the service); the
		// kill switch and its release are admin, the same two-entry shape as above. The service
		// re-checks the token and the role per route.
		{Method: "*", Pattern: "/api/admin/ai/", Upstream: "ai_egress", Group: GroupStaff, MinRole: RoleViewer, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/ai/kill", Upstream: "ai_egress", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/ai/resume", Upstream: "ai_egress", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		// Patch's staff surface for rule-driven curated lists: rule status, a preview
		// that evaluates and stores nothing, and the recordings browse the rule editor
		// suggests tags and metadata keys from. Patch re-verifies the token and the
		// role; rule edits are Config's draft/version/publish flow, not a route here.
		{Method: "*", Pattern: "/api/admin/patch/", Upstream: "patch", Group: GroupStaff, MinRole: RoleViewer, Class: classAdminWrite},
		// The recording moderation queue (reads ride the prefix above at viewer). Decisions
		// (hide, unhide, unpublish, approve, dismiss) are live_ops and so is downloading a
		// recording's bytes to inspect them; deleting one is admin. Patch holds the same bars and
		// writes the deciding account to the moderation history.
		{Method: "GET", Pattern: "/api/admin/patch/moderation/{id}/blob", Upstream: "patch", Group: GroupStaff, MinRole: RoleLiveOps, Stream: true, Class: classAdminWrite},
		{Method: "POST", Pattern: "/api/admin/patch/moderation/{id}/{action}", Upstream: "patch", Group: GroupStaff, MinRole: RoleLiveOps, Class: classAdminWrite},
		{Method: "DELETE", Pattern: "/api/admin/patch/moderation/{id}", Upstream: "patch", Group: GroupStaff, MinRole: RoleAdmin, Class: classAdminWrite},
		// Staff account management, served by admin-auth. The collection root is
		// registered as well as the subtree. With the subtree alone, ServeMux
		// answers /api/admin/users itself with a 307 to /api/admin/users/, and it
		// does so before any auth runs: an anonymous caller would get a redirect
		// confirming the route exists instead of a 401, and every real call to
		// the collection would pay an extra round trip. Like /admin-auth/, these
		// set SetForwarded because admin-auth rate-limits per client.
		{Method: "*", Pattern: "/api/admin/users", Upstream: "adminauth", Group: GroupStaff, MinRole: RoleAdmin, SetForwarded: true, ForwardCookies: true, Class: classAdminWrite},
		{Method: "*", Pattern: "/api/admin/users/", Upstream: "adminauth", Group: GroupStaff, MinRole: RoleAdmin, SetForwarded: true, ForwardCookies: true, Class: classAdminWrite},
		// Agent hand-off tokens, served by admin-auth: mint (browser session plus a TOTP
		// step-up), list and revoke. Every staff role may hold one at its own role, so the
		// edge bar is viewer; admin-auth refuses a CLI token on the mint and judges the
		// role a mint may carry. The collection root and the subtree are both registered
		// for the same reason as /api/admin/users, and cookies are forwarded like on
		// every admin-auth route.
		{Method: "*", Pattern: "/api/admin/auth/cli-tokens", Upstream: "adminauth", Group: GroupStaff, MinRole: RoleViewer, SetForwarded: true, ForwardCookies: true, Class: classAdminWrite},
		{Method: "*", Pattern: "/api/admin/auth/cli-tokens/", Upstream: "adminauth", Group: GroupStaff, MinRole: RoleViewer, SetForwarded: true, ForwardCookies: true, Class: classAdminWrite},
		// Service accounts, served by admin-auth: persistent scoped credentials for agents.
		// Creating, changing and rotating one needs an admin browser session and a TOTP
		// step-up, which admin-auth judges; the edge bar is admin. The exchange route
		// (POST /admin-auth/service-token) is under /admin-auth/ above, public and held to
		// the login rate limit. A service-account token never reaches these rows: the
		// scope gate (authn/scope.go) refuses everything under /api/admin/auth/ to it.
		{Method: "*", Pattern: "/api/admin/auth/service-accounts", Upstream: "adminauth", Group: GroupStaff, MinRole: RoleAdmin, SetForwarded: true, ForwardCookies: true, Class: classAdminWrite},
		{Method: "*", Pattern: "/api/admin/auth/service-accounts/", Upstream: "adminauth", Group: GroupStaff, MinRole: RoleAdmin, SetForwarded: true, ForwardCookies: true, Class: classAdminWrite},
	}
}

// Self-description routes: answered by this gateway itself, not proxied. They exist so
// the admin UI can ask a server which environment it is (the UI trusts this answer, not
// the registry it picked the environment from) and which other environments this
// gateway can relay to. Both are viewer: any signed-in staff member may read them.
const (
	// SelfEnvPattern answers {name, kind, label} from this process's build profile.
	SelfEnvPattern = "/api/admin/env"
	// SelfEnvironmentsPattern lists the environments this gateway can relay to, with a
	// cached reachability probe, from GATEWAY_DEV_ENVIRONMENTS_FILE.
	SelfEnvironmentsPattern = "/api/admin/environments"
)

// UpstreamSelf marks a route this gateway serves itself.
const UpstreamSelf = "self"

// LocalRoutes returns the routes this gateway answers itself. They are kept apart from
// BuildRoutes because they have no upstream: the proxy registry has nothing to resolve
// "self" to, and the start-up checks that every route names one must not be loosened for
// them.
func LocalRoutes() []Route {
	return []Route{
		{Method: "GET", Pattern: SelfEnvPattern, Upstream: UpstreamSelf, Group: GroupStaff, MinRole: RoleViewer, Class: classAdminRead},
		{Method: "GET", Pattern: SelfEnvironmentsPattern, Upstream: UpstreamSelf, Group: GroupStaff, MinRole: RoleViewer, Class: classAdminRead},
	}
}

// The environment relay (services/gateway_dev/internal/envrelay). These two patterns
// forward, with the path prefix removed, to the remote gateway_dev named by {env} in
// GATEWAY_DEV_ENVIRONMENTS_FILE. The relay verifies no token itself: a remote
// environment has its own staff accounts and its own signing keys, so the remote
// gateway_dev, and the services behind it, apply the role table above exactly as they
// would to a request made to them directly.
const (
	RelayAdminAuthPattern = "/env/{env}/admin-auth/"
	RelayAdminAPIPattern  = "/env/{env}/api/admin/"
)

// RelayRoutes returns the relay's two registrations. Group is Public because this
// process does not authenticate the caller on them; MinRole stays 0 for the same reason.
// What a caller may do on the far side is decided there, by the row of BuildRoutes (or
// LocalRoutes) the stripped path matches.
func RelayRoutes() []Route {
	return []Route{
		{Method: "*", Pattern: RelayAdminAuthPattern, Upstream: "env:{env}", Group: GroupPublic, SetForwarded: true, ForwardCookies: true, Class: classAdminWrite},
		{Method: "*", Pattern: RelayAdminAPIPattern, Upstream: "env:{env}", Group: GroupPublic, Class: classAdminWrite},
	}
}
