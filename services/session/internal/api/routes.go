package api

import (
	"net/http"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/session/internal/auth"
)

// Group names the identity domain a route belongs to, which is what decides which
// verifier its guard uses. It is not derivable from the path: the two prefixes are a
// convention Gateway's route table also follows, but the binding that matters is the
// one in this table, because this is the process a request actually reaches.
type Group int

const (
	GroupPlayer Group = iota + 1 // Auth-issued tokens; `sub` is a player UUID
	GroupStaff                   // PHP Admin Auth-issued staff tokens, with roles
)

// String returns the group's name for logs and readiness messages.
func (g Group) String() string {
	switch g {
	case GroupPlayer:
		return "player"
	case GroupStaff:
		return "staff"
	default:
		return "unknown"
	}
}

// Route is one endpoint this service serves, together with the identity domain that may
// call it and — for staff routes — the least role that may.
//
// The path is the *external* path, prefix and all. Gateway forwards /api/player/session/*
// and /api/admin/session/* without stripping the prefix — the same convention Config's
// /api/admin/config/* routes follow — so a route registered here is the path a client
// actually requests, and the table below can be read against design/04-session-minimal.md
// §5 line for line.
type Route struct {
	Method  string
	Path    string
	Group   Group
	MinRole auth.Role // meaningful only for GroupStaff; player routes carry RoleNone
	// Class is the route's class in the ops gates' registry (02-ops-gates §9), stated
	// here so it cannot drift from the path. A service with a route outside the registry
	// refuses to start (R26).
	Class gatepolicy.Class
}

// The two external prefixes. Gateway forwards both without stripping them, so handlers
// are registered under the full path.
const (
	PlayerPrefix = "/api/player/session"
	StaffPrefix  = "/api/admin/session"
)

// Pattern returns the string to register with net/http.ServeMux: "<METHOD> <path>".
func (r Route) Pattern() string {
	return r.Method + " " + r.Path
}

// Routes returns this service's route table: design/04-session-minimal.md §5, in the
// document's order, as the single place where a path, its identity domain and its
// required role are stated.
//
// This branch registers the whole table with 501 placeholders behind it. Doing that now
// rather than as each handler lands is deliberate: the two-issuer boundary is part of
// the service's external contract, it is what SES-A1 and SES-G2 assert, and a route
// that exists but is unimplemented is a much smaller problem than a route that is
// implemented but reachable with the wrong domain's token.
//
// A fresh slice is returned per call so no caller can mutate the table for another.
func Routes() []Route {
	const (
		playerPrefix = PlayerPrefix
		staffPrefix  = StaffPrefix

		boot       = gatepolicy.ClassSessionBoot
		read       = gatepolicy.ClassSessionRead
		write      = gatepolicy.ClassSessionWrite
		matchStart = gatepolicy.ClassMatchStart
		adminRead  = gatepolicy.ClassAdminRead
		adminWrite = gatepolicy.ClassAdminWrite
	)

	return []Route{
		// Profiles. §5 marks PATCH /me as rate-limited (once per 24 h); the limit is a
		// handler property, so the route is registered like any other player route.
		{http.MethodPost, playerPrefix + "/me/init", GroupPlayer, auth.RoleNone, boot},
		{http.MethodGet, playerPrefix + "/me", GroupPlayer, auth.RoleNone, boot},
		{http.MethodPatch, playerPrefix + "/me", GroupPlayer, auth.RoleNone, boot},

		// Name availability: a read of the caller's own rename, under the same rules. It is
		// rate-limited in the handler (NameCheckLimit), and classed as a read so a window that
		// stops writes still lets a client validate a name.
		{http.MethodGet, playerPrefix + "/names/check", GroupPlayer, auth.RoleNone, read},

		// Presence.
		{http.MethodPost, playerPrefix + "/presence/heartbeat", GroupPlayer, auth.RoleNone, boot},

		// Friends and blocks. Accept and decline are addressed by the requesting
		// player's id rather than by a request row, because a pending friendship is
		// identified by the pair, not by an id of its own (§3.1's composite key).
		{http.MethodGet, playerPrefix + "/friends", GroupPlayer, auth.RoleNone, read},
		{http.MethodPost, playerPrefix + "/friends/requests", GroupPlayer, auth.RoleNone, write},
		{http.MethodPost, playerPrefix + "/friends/requests/{player_id}/accept", GroupPlayer, auth.RoleNone, write},
		{http.MethodPost, playerPrefix + "/friends/requests/{player_id}/decline", GroupPlayer, auth.RoleNone, write},
		{http.MethodDelete, playerPrefix + "/friends/{player_id}", GroupPlayer, auth.RoleNone, write},
		// Friend invitations: a code that makes its redeemer and owner friends at once. The
		// token is the subject on all three. GET makes the caller's code on the first read, but
		// it is a read of the caller's own state and idempotent, so it is classed like one;
		// a window that stops writes still lets a player see their code. The literal paths win
		// over /friends/{player_id} in the mux, which is DELETE-only, so there is no overlap.
		{http.MethodGet, playerPrefix + "/friends/invite", GroupPlayer, auth.RoleNone, read},
		{http.MethodPost, playerPrefix + "/friends/invite/rotate", GroupPlayer, auth.RoleNone, write},
		{http.MethodPost, playerPrefix + "/friends/invite/redeem", GroupPlayer, auth.RoleNone, write},
		{http.MethodGet, playerPrefix + "/blocks", GroupPlayer, auth.RoleNone, read},
		{http.MethodPost, playerPrefix + "/blocks/{player_id}", GroupPlayer, auth.RoleNone, write},
		{http.MethodDelete, playerPrefix + "/blocks/{player_id}", GroupPlayer, auth.RoleNone, write},

		// Follows: the asymmetric relation, additive to §5 and independent of friends.
		// One player follows another without consent, so there is no request to accept.
		// A follow is written by display name and discriminator — the tag the social
		// screen has, resolved by the same lookup POST /friends/requests uses — and
		// unfollowed by the player id that lookup and both lists answer with, the same
		// split friends already uses. No path carries the follower: the token is the
		// subject, and {player_id} is always the player acted on.
		{http.MethodPost, playerPrefix + "/follows", GroupPlayer, auth.RoleNone, write},
		{http.MethodDelete, playerPrefix + "/follows/{player_id}", GroupPlayer, auth.RoleNone, write},
		{http.MethodGet, playerPrefix + "/follows/followers", GroupPlayer, auth.RoleNone, read},
		{http.MethodGet, playerPrefix + "/follows/following", GroupPlayer, auth.RoleNone, read},
		{http.MethodGet, playerPrefix + "/follows/count", GroupPlayer, auth.RoleNone, read},

		// Parties. Kick and promote are leader-only per §5; that is a handler check
		// against the party's leader_id, not a role, because the caller is a player.
		{http.MethodPost, playerPrefix + "/party", GroupPlayer, auth.RoleNone, write},
		{http.MethodGet, playerPrefix + "/party", GroupPlayer, auth.RoleNone, read},
		{http.MethodPost, playerPrefix + "/party/invites", GroupPlayer, auth.RoleNone, write},
		{http.MethodPost, playerPrefix + "/party/invites/{invite_id}/accept", GroupPlayer, auth.RoleNone, write},
		{http.MethodPost, playerPrefix + "/party/invites/{invite_id}/decline", GroupPlayer, auth.RoleNone, write},
		{http.MethodPost, playerPrefix + "/party/leave", GroupPlayer, auth.RoleNone, write},
		{http.MethodPost, playerPrefix + "/party/kick/{player_id}", GroupPlayer, auth.RoleNone, write},
		{http.MethodPost, playerPrefix + "/party/promote/{player_id}", GroupPlayer, auth.RoleNone, write},

		// The lobby (design/14-launch-handoff.md §2.1, LB-2). Settings are a leader call
		// and carry the revision; ready is any member's.
		{http.MethodPatch, playerPrefix + "/party/settings", GroupPlayer, auth.RoleNone, write},
		{http.MethodPost, playerPrefix + "/party/ready", GroupPlayer, auth.RoleNone, write},

		// Launch (design/14-launch-handoff.md §2.1, §3, LB-3).
		{http.MethodPost, playerPrefix + "/party/launch", GroupPlayer, auth.RoleNone, matchStart},
		{http.MethodPost, playerPrefix + "/party/launch/ticket", GroupPlayer, auth.RoleNone, matchStart},

		// The player's loadout (LO-4). PUT carries the revision it last read in If-Match.
		{http.MethodGet, playerPrefix + "/loadout", GroupPlayer, auth.RoleNone, read},
		{http.MethodPut, playerPrefix + "/loadout", GroupPlayer, auth.RoleNone, write},
		// The loadouts of the caller's party, for a loadout screen that shows teammates'
		// picks. Members only: the party is the caller's own.
		{http.MethodGet, playerPrefix + "/party/loadouts", GroupPlayer, auth.RoleNone, read},

		// A player's display slots: the item shown in one place on their card. The set of
		// slots is data (session.rules: display.slots), so an undeclared name is refused; the
		// item is economy's, checked when the slot is set and never on a read. Every route acts
		// on the caller's own state — the token is the subject, and no path names a player —
		// and both writes are idempotent, so a retried tap is a 200.
		{http.MethodGet, playerPrefix + "/display", GroupPlayer, auth.RoleNone, read},
		{http.MethodPut, playerPrefix + "/display/{slot}", GroupPlayer, auth.RoleNone, write},
		{http.MethodDelete, playerPrefix + "/display/{slot}", GroupPlayer, auth.RoleNone, write},

		// Battle points and the tier they earn, per battle rule type. Read-only on the
		// player plane: a match awards points, so the writer is on the internal listener
		// (internal/api/rank_internal.go), and no player id appears in either path — the
		// token is the subject.
		{http.MethodGet, playerPrefix + "/rank", GroupPlayer, auth.RoleNone, read},
		{http.MethodGet, playerPrefix + "/rank/{rule_type}", GroupPlayer, auth.RoleNone, read},
		// The ranking board: one page of every listed player's points for one battle rule
		// type, plus the caller's own place on it. The answer names other players, which
		// the reads above never do — so it is the one player route that ranks players
		// against each other, and named_only (true here, false on the internal route)
		// decides whether a player who has not chosen a name is listed. The literal path
		// wins over /rank/{rule_type} in the mux, which is why "board" cannot be read as a
		// rule type here.
		{http.MethodGet, playerPrefix + "/rank/board", GroupPlayer, auth.RoleNone, read},

		// The player's age and consent state (design/41 §3): a read, and the game's own age
		// question writing it.
		{http.MethodGet, playerPrefix + "/me/age", GroupPlayer, auth.RoleNone, read},
		{http.MethodPut, playerPrefix + "/me/age", GroupPlayer, auth.RoleNone, write},

		// The player's own export and erasure requests (design/41 §4). Asking and cancelling
		// are writes; the list and the download are reads of the caller's own requests, which
		// the token names, so no path parameter reaches another player's.
		{http.MethodPost, playerPrefix + "/me/data-requests", GroupPlayer, auth.RoleNone, write},
		{http.MethodGet, playerPrefix + "/me/data-requests", GroupPlayer, auth.RoleNone, read},
		{http.MethodDelete, playerPrefix + "/me/data-requests/{request_id}", GroupPlayer, auth.RoleNone, write},
		{http.MethodGet, playerPrefix + "/me/data-requests/{request_id}/bundle", GroupPlayer, auth.RoleNone, read},
		// Experiments (design/37 §10). The caller's own variants, computed from the published
		// definitions, and the record that the caller saw one: the variant is Session's, not the
		// client's, and the write is idempotent per player, experiment and UTC day.
		{http.MethodGet, playerPrefix + "/experiments", GroupPlayer, auth.RoleNone, read},
		{http.MethodPost, playerPrefix + "/experiments/{experiment}/exposure", GroupPlayer, auth.RoleNone, write},

		// Event long-poll. §4: the handler holds the request up to 25 s, which is why
		// Gateway's read timeout on this path is 35 s.
		{http.MethodGet, playerPrefix + "/events", GroupPlayer, auth.RoleNone, read},

		// Staff lookup. Read-only, so viewer is the bar.
		{http.MethodGet, staffPrefix + "/players", GroupStaff, auth.RoleViewer, adminRead},
		{http.MethodGet, staffPrefix + "/players/{id}", GroupStaff, auth.RoleViewer, adminRead},
		{http.MethodGet, staffPrefix + "/players/{id}/timeline", GroupStaff, auth.RoleViewer, adminRead},

		// Force-disband changes other players' state, so it sits above viewer — the
		// same bar Config puts on the acts that alter what players receive. It is
		// audited (SES-A5), which is what makes a higher-than-viewer role meaningful
		// here rather than ceremony.
		{http.MethodPost, staffPrefix + "/parties/{party_id}/disband", GroupStaff, auth.RoleLiveOps, adminWrite},

		// Experiments as staff read them: the definitions in force and the computed results
		// (design/37 §11). Read-only, so viewer is the bar.
		{http.MethodGet, staffPrefix + "/experiments", GroupStaff, auth.RoleViewer, adminRead},
		{http.MethodGet, staffPrefix + "/experiments/{id}/results", GroupStaff, auth.RoleViewer, adminRead},

		// The audit log, read by staff and by Dashboard.
		{http.MethodGet, staffPrefix + "/audit", GroupStaff, auth.RoleViewer, adminRead},

		// Age and consent (design/41 §3). A correction changes what chat and the economy
		// allow the player, so it is live_ops and audited, like force-disband.
		{http.MethodPut, staffPrefix + "/players/{id}/age", GroupStaff, auth.RoleLiveOps, adminWrite},

		// Export and erasure (design/41 §4). The queue and one request's audit are reads;
		// asking for, cancelling, retrying and downloading are admin: an export hands over all
		// of a player's data, and an erasure cannot be undone.
		{http.MethodGet, staffPrefix + "/data-requests", GroupStaff, auth.RoleViewer, adminRead},
		{http.MethodGet, staffPrefix + "/data-requests/{request_id}", GroupStaff, auth.RoleViewer, adminRead},
		{http.MethodPost, staffPrefix + "/players/{id}/data-requests", GroupStaff, auth.RoleAdmin, adminWrite},
		{http.MethodGet, staffPrefix + "/data-requests/{request_id}/bundle", GroupStaff, auth.RoleAdmin, adminRead},
		{http.MethodPost, staffPrefix + "/data-requests/{request_id}/cancel", GroupStaff, auth.RoleAdmin, adminWrite},
		{http.MethodPost, staffPrefix + "/data-requests/{request_id}/retry", GroupStaff, auth.RoleAdmin, adminWrite},
	}
}
