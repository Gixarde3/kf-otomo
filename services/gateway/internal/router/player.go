package router

import "github.com/otomo-live/otomo/services/gatepolicy"

// The route classes of this table (02-ops-gates §9), as the plain strings Route holds.
const (
	classPatchRead         = string(gatepolicy.ClassPatchRead)
	classAuthLogin         = string(gatepolicy.ClassAuthLogin)
	classAuthRefresh       = string(gatepolicy.ClassAuthRefresh)
	classSessionBoot       = string(gatepolicy.ClassSessionBoot)
	classSessionRead       = string(gatepolicy.ClassSessionRead)
	classSessionWrite      = string(gatepolicy.ClassSessionWrite)
	classMatchStart        = string(gatepolicy.ClassMatchStart)
	classEconomyRead       = string(gatepolicy.ClassEconomyRead)
	classEconomyWrite      = string(gatepolicy.ClassEconomyWrite)
	classTelemetryWrite    = string(gatepolicy.ClassTelemetryWrite)
	classDiagnosticsUpload = string(gatepolicy.ClassDiagnosticsUpload)
	classInternal          = string(gatepolicy.ClassInternal)
)

// webhookBodyCap is the body cap of a store's or payment processor's notification: an App Store
// notification carries two signed values with their certificate chains, and the economy reads at
// most 256 KiB of one.
const webhookBodyCap = 256 << 10

// webhook is one row of the economy's webhook surface (design/47): a store's or a payment
// processor's server calling this deployment. Public, because no sender holds a token this
// platform issues; the economy verifies each delivery's own signature (the App Store's certificate
// chain, the Pub/Sub push's OIDC token, the processor's HMAC) before it reads anything. Class
// internal, because the sender is a server and not a client: the update gate would refuse it for
// carrying no client version, and a maintenance window gains nothing by refusing it, since every
// sender retries a refused delivery anyway. Exact paths, one method; the general rate limit
// applies per sender address.
func webhook(path string) Route {
	return Route{Method: "POST", Pattern: "/webhooks/economy" + path, Upstream: "economy", Group: GroupPublic,
		MaxBody: webhookBodyCap, Class: classInternal}
}

// chat is one row of the chat service's player surface (team chat, /api/player/chat/v1/...). The
// classes are Session's: a read is a session.read and a send or a typing update a session.write,
// so a read-only window still lets a party read its channel and a write window stops sending.
// Chat verifies the player token itself (COM-4); this row is the network boundary.
func chat(method, path, class string) Route {
	return Route{Method: method, Pattern: "/api/player/chat/v1" + path, Upstream: "chat", Group: GroupPlayer, Class: class}
}

// session is one row of Session's player surface.
func session(method, path, class string) Route {
	return Route{Method: method, Pattern: "/api/player/session" + path, Upstream: "session", Group: GroupPlayer, Class: class}
}

// auth is one row of Auth's public surface. SetForwarded: Auth charges its
// account-creation quota and keys its login audit on the client address (01-auth R25),
// so it must receive the address this gateway resolved (the edge's, from the trusted
// edge; the peer's otherwise), never one the client wrote into its own request.
func auth(method, path, class string) Route {
	return Route{Method: method, Pattern: path, Upstream: "auth", Group: GroupPublic, SetForwarded: true, Class: class}
}

// providerBodyCap is the body cap of a Steam or Google sign-in or link: a ticket of the
// longest accepted form plus its JSON, the same 8 KiB Auth applies.
const providerBodyCap = 8 << 10

func withMaxBody(r Route, n int64) Route {
	r.MaxBody = n
	return r
}

// BuildRoutes returns this service's route table (techspec §5.2, player half).
//
// The admin and dev half is services/gateway_dev, which is a separate binary, so
// no environment variable on this container can widen what it serves. GroupStaff
// appears on the dev and staging manifests only, because those carry unshipped
// builds.
//
// Every row has a class, and this table is where the gateway learns it: nothing a
// client sends moves a request between classes (02-ops-gates R28). That is why Session
// and Auth are written out here row by row rather than forwarded as one prefix, because
// one prefix cannot hold a read and a write. The prefix rows stay for what is not listed,
// so an upstream still answers its own 404 and 405. They take a class that fails closed:
// a route added upstream and not here is gated like a write.
func BuildRoutes() []Route {
	return []Route{
		// A player signs in with these two, so a blocked build mints neither an account
		// nor a token. The prototype login exists only with AUTH_ENV=dev.
		auth("POST", "/auth/anonymous", classAuthLogin),
		auth("POST", "/auth/prototype", classAuthLogin),
		// Erasure changes a player's state, so it closes with the service. Everything
		// else under /auth/ keeps a signed-in player signed in or lets them end a session,
		// which is what auth.refresh is exempt for (R22): refresh, logout and revoking a
		// session a player no longer trusts.
		auth("DELETE", "/auth/account", classSessionWrite),
		// Steam sign-in and account linking (design/21 §10). Sign-in is an auth.login,
		// like the device login. The identities routes are public here like every /auth/
		// row (techspec §9) and, like /auth/sessions and /auth/account, Auth verifies the
		// player token itself with this gateway's parser options. Link is an auth.login,
		// because it presents a credential and adds a way in; unlink is a session.write,
		// like erasure. The provider rows carry a ticket, so their body cap is 8 KiB, not
		// the default 1 MiB.
		withMaxBody(auth("POST", "/auth/steam", classAuthLogin), providerBodyCap),
		auth("GET", "/auth/identities", classAuthRefresh),
		withMaxBody(auth("POST", "/auth/identities/steam", classAuthLogin), providerBodyCap),
		// Google, and every generic OAuth 2.0 / OIDC provider (Discord and others) under
		// one wildcard: the same classes, caps and bucket as Steam. Which provider names
		// are live is Auth's configuration, so adding one never changes this table.
		withMaxBody(auth("POST", "/auth/google", classAuthLogin), providerBodyCap),
		withMaxBody(auth("POST", "/auth/identities/google", classAuthLogin), providerBodyCap),
		withMaxBody(auth("POST", "/auth/oauth/{provider}", classAuthLogin), providerBodyCap),
		withMaxBody(auth("POST", "/auth/identities/oauth/{provider}", classAuthLogin), providerBodyCap),
		// Sign in with Apple: an identity token in the body, so the same classes and cap.
		withMaxBody(auth("POST", "/auth/apple", classAuthLogin), providerBodyCap),
		withMaxBody(auth("POST", "/auth/identities/apple", classAuthLogin), providerBodyCap),
		// The sign-in methods this deployment offers: a read before signing in, so it stays
		// open in a window that blocks logins and the client can still draw its screen.
		auth("GET", "/auth/providers", classAuthRefresh),
		auth("DELETE", "/auth/identities/{method}", classSessionWrite),
		auth("*", "/auth/", classAuthRefresh),

		// The Allocator's placement-claim keys (public halves only), for a p2p_host host checking
		// its peers' tickets and every player checking the match's signed roster
		// (docs/p2p-wire-contract.md §3.4, §5). Public: a host is a player client, and the JWKS is
		// what a verifier needs before it can trust anything. Exact path, so nothing else on the
		// Allocator is reachable; deliberately not under /.well-known/, which the gateway never
		// serves (no service's signing keys are proxied by convention).
		{Method: "GET", Pattern: "/p2p/v1/placement-keys", Upstream: "allocator", Group: GroupPublic, Class: classPatchRead},
		{Method: "GET", Pattern: "/patch/v1/live/manifest", Upstream: "patch", Group: GroupPublic, Class: classPatchRead},
		// The launcher document (02-ops-gates R50): the update gate on its own,
		// with the manifest's audiences, public for live and staff for dev and staging.
		{Method: "GET", Pattern: "/patch/v1/live/client", Upstream: "patch", Group: GroupPublic, Class: classPatchRead},
		// Blobs are content-addressed and immutable, so they are public for
		// every channel: the hash of a restricted-channel blob is unguessable,
		// which is the M1 trade-off recorded in design/03 PAT-B6. Stream because a
		// large .pck download over a slow link can outlive the write timeout.
		{Method: "GET", Pattern: "/patch/v1/blob/", Upstream: "patch", Group: GroupPublic, Stream: true, Class: classPatchRead},
		{Method: "GET", Pattern: "/patch/v1/dev/manifest", Upstream: "patch", Group: GroupStaff, Class: classPatchRead},
		{Method: "GET", Pattern: "/patch/v1/staging/manifest", Upstream: "patch", Group: GroupStaff, Class: classPatchRead},
		{Method: "GET", Pattern: "/patch/v1/dev/client", Upstream: "patch", Group: GroupStaff, Class: classPatchRead},
		{Method: "GET", Pattern: "/patch/v1/staging/client", Upstream: "patch", Group: GroupStaff, Class: classPatchRead},
		// Recorded content: the caller's own recordings. Player group, because the list and the
		// download are a player's own data — Patch verifies the token a second time and answers
		// from its `sub`, so no path parameter here can name another player's recording. The
		// download streams for the same reason a release blob does. Both rows carry patch.read:
		// a recording is content the service reads and serves, not a player write.
		{Method: "GET", Pattern: "/patch/v1/recordings", Upstream: "patch", Group: GroupPlayer, Class: classPatchRead},
		{Method: "GET", Pattern: "/patch/v1/recordings/", Upstream: "patch", Group: GroupPlayer, Stream: true, Class: classPatchRead},
		// A player's own recordings, the writes: the host uploads its match's replay (the id is
		// the match id), asks for it to be reviewed for the public lists, and reports one it can
		// see. Patch verifies the token again and asks the Allocator whether the caller hosted the
		// match; nothing here names a player. They are player writes, so they close with the
		// service in a hard window (session.write; the registry has no class of its own for
		// them). The upload clears the deadlines and carries a body cap above Patch's own
		// (PATCH_PLAYER_RECORDING_MAX_BYTES, 8 MiB by default), which stays the real limit.
		{Method: "PUT", Pattern: "/patch/v1/recordings/{id}", Upstream: "patch", Group: GroupPlayer, MaxBody: 16 << 20, Upload: true, Class: classSessionWrite},
		{Method: "PUT", Pattern: "/patch/v1/recordings/{id}/visibility", Upstream: "patch", Group: GroupPlayer, Class: classSessionWrite},
		{Method: "POST", Pattern: "/patch/v1/recordings/{id}/report", Upstream: "patch", Group: GroupPlayer, Class: classSessionWrite},

		// Session's table (services/session/internal/api/routes.go), in its order.
		session("POST", "/me/init", classSessionBoot),
		session("GET", "/me", classSessionBoot),
		session("PATCH", "/me", classSessionBoot),
		// Age and consent, and the player's own export and erasure requests (design/41). The
		// reads are named so the catch-all does not class them as writes; asking for, and
		// cancelling, a request and setting the age state are writes.
		session("GET", "/me/age", classSessionRead),
		session("PUT", "/me/age", classSessionWrite),
		session("GET", "/me/data-requests", classSessionRead),
		session("POST", "/me/data-requests", classSessionWrite),
		session("DELETE", "/me/data-requests/{request_id}", classSessionWrite),
		session("GET", "/me/data-requests/{request_id}/bundle", classSessionRead),
		// Name availability is a read of the caller's own rename; Session rate-limits it.
		session("GET", "/names/check", classSessionRead),
		session("POST", "/presence/heartbeat", classSessionBoot),
		session("GET", "/friends", classSessionRead),
		// Follow is the asymmetric relation beside friendship: the lists and the count are
		// reads, follow and unfollow are writes and stay on the prefix catch-all.
		session("GET", "/follows/followers", classSessionRead),
		session("GET", "/follows/following", classSessionRead),
		session("GET", "/follows/count", classSessionRead),
		// Friend invitations: reading the caller's own code is a read, rotating and redeeming
		// are writes. The GET is named so the catch-all does not class it as a write.
		session("GET", "/friends/invite", classSessionRead),
		session("POST", "/friends/invite/rotate", classSessionWrite),
		session("POST", "/friends/invite/redeem", classSessionWrite),
		session("POST", "/friends/requests", classSessionWrite),
		session("POST", "/friends/requests/{player_id}/accept", classSessionWrite),
		session("POST", "/friends/requests/{player_id}/decline", classSessionWrite),
		session("DELETE", "/friends/{player_id}", classSessionWrite),
		session("GET", "/blocks", classSessionRead),
		session("POST", "/blocks/{player_id}", classSessionWrite),
		session("DELETE", "/blocks/{player_id}", classSessionWrite),
		session("POST", "/party", classSessionWrite),
		session("GET", "/party", classSessionRead),
		session("POST", "/party/invites", classSessionWrite),
		session("POST", "/party/invites/{invite_id}/accept", classSessionWrite),
		session("POST", "/party/invites/{invite_id}/decline", classSessionWrite),
		session("POST", "/party/leave", classSessionWrite),
		session("POST", "/party/kick/{player_id}", classSessionWrite),
		session("POST", "/party/promote/{player_id}", classSessionWrite),
		session("PATCH", "/party/settings", classSessionWrite),
		session("POST", "/party/ready", classSessionWrite),
		session("POST", "/party/launch", classMatchStart),
		session("POST", "/party/launch/ticket", classMatchStart),
		session("GET", "/loadout", classSessionRead),
		session("PUT", "/loadout", classSessionWrite),
		session("GET", "/party/loadouts", classSessionRead),
		// Display slots: the map is a read, pointing a slot at an item and clearing one are
		// writes. The GET is named here rather than left to the prefix catch-all, which classes
		// everything beneath it as a write — a read refused during a write-only window is the
		// failure TestUpstreamsClassAlike exists to catch.
		session("GET", "/display", classSessionRead),
		session("PUT", "/display/{slot}", classSessionWrite),
		session("DELETE", "/display/{slot}", classSessionWrite),
		session("GET", "/rank", classSessionRead),
		session("GET", "/rank/{rule_type}", classSessionRead),
		// The ranking board: a read of other players' points for one rule type, additive to
		// Session's table and a read there, so it is a read here. The literal path is more
		// specific than /rank/{rule_type} in the mux, which is why "board" cannot be read as
		// a rule type through this table either.
		session("GET", "/rank/board", classSessionRead),
		// Experiments (design/37 §10): the caller's variants are a read, recording that the
		// caller saw one is a write.
		session("GET", "/experiments", classSessionRead),
		session("POST", "/experiments/{experiment}/exposure", classSessionWrite),
		{Method: "*", Pattern: "/api/player/session/events", Upstream: "session", Group: GroupPlayer, Stream: true, Class: classSessionRead},
		session("*", "/", classSessionWrite),

		// Team chat. The messages GET is the long poll (wait up to 25 s), so it is a streaming
		// route like /events: the write deadline is cleared per request and a held connection is
		// not cut off by GATEWAY_WRITE_TIMEOUT. The rest of the table is the other two routes of
		// chat's player API, and the prefix row keeps what is not listed on a class that fails
		// closed (a route added upstream and not here is gated like a write).
		{Method: "GET", Pattern: "/api/player/chat/v1/channels/{kind}/{scope}/messages", Upstream: "chat", Group: GroupPlayer, Stream: true, Class: classSessionRead},
		chat("POST", "/channels/{kind}/{scope}/messages", classSessionWrite),
		chat("POST", "/channels/{kind}/{scope}/typing", classSessionWrite),
		chat("GET", "/settings", classSessionRead),
		chat("PUT", "/settings", classSessionWrite),
		{Method: "*", Pattern: "/api/player/chat/", Upstream: "chat", Group: GroupPlayer, Class: classSessionWrite},

		// The matchmaker's player surface (design/19 MM-5, MG-1): POST queues a party,
		// GET reads where it stands, DELETE cancels it. Both the exact path and its subtree, because
		// the path is one resource whose methods are the operations, and the subtree is where what
		// follows it (a fresh credential, MM-5) will live. Matchmaker verifies the player token
		// itself (COM-4): this route protects the network, that check protects the queue. Queueing,
		// reading the queue and leaving it are all what 02-ops-gates calls starting a match, so both
		// rows carry match.start: a maintenance window that stops new matches stops these too.
		{Method: "*", Pattern: "/api/player/match", Upstream: "matchmaker", Group: GroupPlayer, Class: classMatchStart},
		{Method: "*", Pattern: "/api/player/match/", Upstream: "matchmaker", Group: GroupPlayer, Class: classMatchStart},
		// Region-aware matchmaking (design/43): the latency-probe targets, and the caller's
		// measured latencies. Exact rows with one method each, on the player issuer and the match
		// bucket like the rest of the matchmaker's surface; a report body is a few regions, so the
		// cap is 4 KiB rather than the default 1 MiB.
		{Method: "GET", Pattern: "/api/player/match/regions", Upstream: "matchmaker", Group: GroupPlayer, Class: classMatchStart},
		{Method: "PUT", Pattern: "/api/player/match/latencies", Upstream: "matchmaker", Group: GroupPlayer, MaxBody: 4 << 10, Class: classMatchStart},

		// The economy's player surface: wallet, inventory, shop, gacha and tasks. Every one of them
		// is the caller's own data, keyed by the player id inside the verified token, so there is
		// no path parameter here that could reach another player's value. Economy verifies the
		// token again (COM-4): Gateway's check protects the network, economy's protects the money.
		// A read is a GET and anything else spends or moves something, so the method decides.
		{Method: "GET", Pattern: "/api/player/economy/", Upstream: "economy", Group: GroupPlayer, Class: classEconomyRead},
		{Method: "*", Pattern: "/api/player/economy/", Upstream: "economy", Group: GroupPlayer, Class: classEconomyWrite},
		webhook("/apple"),
		webhook("/google"),
		webhook("/payments/{driver}"),

		// Telemetry and crash reporting (design/36), an optional service (compose profile `telemetry`).
		// Exact paths and one method each, so nothing else under /api/player/telemetry/ is reachable and
		// the gateway answers its own 404 for it; there is no prefix row. The player group: the service
		// verifies the token again and files everything under an HMAC of its subject. The body caps are
		// the edge's own, a little above the service's (64 KiB batch; 64 KiB report + 256 KiB log), so a
		// client that ignores the service's limit is cut off here before the bytes are forwarded. When the
		// service is not running the upstream does not resolve or refuses the connection, and the gateway
		// answers 404 not_available (internal/proxy, optionalUpstreams) so the SDK stops retrying; a 502 is
		// a telemetry that is running and failing. The SDK sends nothing until a game turns consent on, so
		// a host that left telemetry off sees no traffic.
		{Method: "POST", Pattern: "/api/player/telemetry/batch", Upstream: "telemetry", Group: GroupPlayer, MaxBody: 128 << 10, Class: classTelemetryWrite},
		{Method: "POST", Pattern: "/api/player/telemetry/crash", Upstream: "telemetry", Group: GroupPlayer, MaxBody: 512 << 10, Class: classDiagnosticsUpload},
	}
}
