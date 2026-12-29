package server

import (
	"net/http"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/session/internal/api"
	"github.com/otomo-live/otomo/services/session/internal/servicekey"
)

// internalRoute is one route on SESSION_INTERNAL_ADDR: its pattern, the one caller role
// admitted on it, and the handler behind it. It is the internal listener's counterpart of
// api.Routes — the path and the key it needs are stated in the same row, and the guard is
// applied from that row rather than written beside it, so a route cannot be registered
// without a role or a role without its guard.
//
// The table lives here and not in api because a row names a servicekey.Role, and
// servicekey imports api for the COM-5 error shape: naming the role in api would make the
// two packages import each other.
type internalRoute struct {
	Pattern string
	// Roles are the callers admitted. It is a list rather than one role because a read can
	// have two readers with the same right and different keys — a party's roster is read by
	// the Matchmaker that fills a match from it and by chat that decides a party channel's
	// audience — and ServeMux refuses the same pattern twice.
	Roles   []servicekey.Role
	Handler func(*api.Handlers, http.ResponseWriter, *http.Request)
	// Class is internal on every row (02-ops-gates §9): a service-key route is never
	// gated, so a window cannot strand a match the Allocator is ending. CheckClasses
	// refuses any other.
	Class gatepolicy.Class
}

// internalRoutes returns the internal listener's table: the Allocator's end-of-match
// callback (design/14-launch-handoff.md §4.4), the Matchmaker's routes (03 §7.3,
// design/19 MS-1…MS-3) and the battle-point award that follows a match. Each caller has its
// own key. No row admits a role that could both author a fact and collect on it, and the one
// row with two readers is a read both of them may make.
//
// A fresh slice is returned per call, like api.Routes, so no caller can change the table
// for another.
func internalRoutes() []internalRoute {
	return []internalRoute{
		// LB-4: the Allocator telling Session a match is over. Its own key, and the only
		// route on the listener the Matchmaker's key cannot reach.
		{Pattern: api.AllocationEndedPattern, Roles: []servicekey.Role{servicekey.RoleAllocator},
			Handler: (*api.Handlers).AllocationEnded,
			Class:   gatepolicy.ClassInternal},

		// MS-1: a party as the Matchmaker reads it (leader, members with presence, state,
		// settings, revision, match id).
		{Pattern: api.PartyReadPattern, Roles: []servicekey.Role{servicekey.RoleMatchmaker},
			Handler: (*api.Handlers).MatchmakerParty,
			Class:   gatepolicy.ClassInternal},
		// The roster a match is filled from: leader, member player ids, size, revision. Two
		// readers: the Matchmaker, which turns a queue entry into players, and chat, which
		// decides whether a player may read or send in that party's channel. They are reads
		// with the same right, so one row names both; the party read above, the state change
		// below and the events are still the Matchmaker's alone.
		{Pattern: api.PartyRosterPattern, Roles: []servicekey.Role{servicekey.RoleMatchmaker, servicekey.RoleChat},
			Handler: (*api.Handlers).PartyRoster,
			Class:   gatepolicy.ClassInternal},
		// MS-3: forming -> queued -> matched -> forming, conditional on the state read.
		{Pattern: api.PartyStatePattern, Roles: []servicekey.Role{servicekey.RoleMatchmaker},
			Handler: (*api.Handlers).PartyState,
			Class:   gatepolicy.ClassInternal},
		// MS-2: one match event for one player, through the same producer as every other
		// event.
		{Pattern: api.MatchEventPattern, Roles: []servicekey.Role{servicekey.RoleMatchmaker},
			Handler: (*api.Handlers).MatchEvent,
			Class:   gatepolicy.ClassInternal},

		// Battle points for one player, from a match that has ended. The Matchmaker's key,
		// because the Matchmaker is what knows a match ended and which match it was: a
		// second key for the same caller would grant nothing and cost another secret. The
		// award is idempotent by the key in the body, so a retried result cannot pay twice.
		{Pattern: api.RankAwardPattern, Roles: []servicekey.Role{servicekey.RoleMatchmaker},
			Handler: (*api.Handlers).AwardRankPoints,
			Class:   gatepolicy.ClassInternal},

		// The board those points are ranked on: one page of every listed player's points.
		// The Matchmaker's key again, and no new one: the caller is the game server that
		// awards the points and whose ranking screen reads them, which is the same
		// credential. It is a read, so no route here removes or grants anything.
		{Pattern: api.RankBoardPattern, Roles: []servicekey.Role{servicekey.RoleMatchmaker},
			Handler: (*api.Handlers).RankBoard,
			Class:   gatepolicy.ClassInternal},

		// One named player's standing in every rule type, for a game server drawing another
		// player's profile card. The Matchmaker's key again, and a read only.
		{Pattern: api.RankPlayerPattern, Roles: []servicekey.Role{servicekey.RoleMatchmaker},
			Handler: (*api.Handlers).RankPlayer,
			Class:   gatepolicy.ClassInternal},

		// One player's name#discriminator and ext fields, for a game server drawing another
		// player's profile card. The Matchmaker's key, the ext writer's: the caller that
		// writes a player's ext is the one that reads it back. A read only. The economy reads
		// it too, with its own key, for the status alone: 200 means the player exists, 404
		// player_not_found that they do not.
		{Pattern: api.PlayerProfilePattern, Roles: []servicekey.Role{servicekey.RoleMatchmaker, servicekey.RoleEconomy},
			Handler: (*api.Handlers).PlayerProfile,
			Class:   gatepolicy.ClassInternal},

		// One player's saved loadout, and up to 100 at once, for a game server drawing a
		// profile card or forming a team in its own lobby. The Matchmaker's key and not the
		// economy's: the economy reads a player's profile only to learn the player exists,
		// and chat reads only a party's roster; neither has a use for equipment. The
		// Matchmaker is the game-server-facing caller that already reads a player's profile
		// and standing here. Reads only; an expired loadout reads as absent and is not
		// deleted.
		{Pattern: api.PlayerLoadoutPattern, Roles: []servicekey.Role{servicekey.RoleMatchmaker},
			Handler: (*api.Handlers).PlayerLoadout,
			Class:   gatepolicy.ClassInternal},
		{Pattern: api.PlayerLoadoutsPattern, Roles: []servicekey.Role{servicekey.RoleMatchmaker},
			Handler: (*api.Handlers).PlayerLoadouts,
			Class:   gatepolicy.ClassInternal},

		// The instance-declared extension fields of one player (design/28-extensions.md),
		// written on that player's behalf. The same key and the same reason: the Matchmaker
		// is the caller that knows a match ended, and a game-specific fact about the player
		// is exactly what an `ext` field is for. Idempotent by the key in the body too, so a
		// retried roster writes each player's fields once. No player route writes ext: a
		// player-writable bag of opaque state needs an anti-abuse story of its own.
		{Pattern: api.ExtWritePattern, Roles: []servicekey.Role{servicekey.RoleMatchmaker},
			Handler: (*api.Handlers).WritePlayerExt,
			Class:   gatepolicy.ClassInternal},

		// A player's age and consent state (design/41 §3). Chat and the economy read it to
		// decide their own limits for a minor; a game server (the Matchmaker's key, the
		// game-server credential here) reads it and writes it, which is how a game whose age
		// check or guardian consent happens on its own servers records the result.
		{Pattern: api.PlayerAgePattern, Roles: []servicekey.Role{servicekey.RoleChat, servicekey.RoleEconomy, servicekey.RoleMatchmaker},
			Handler: (*api.Handlers).PlayerAge,
			Class:   gatepolicy.ClassInternal},
		{Pattern: api.PlayerAgeSetPattern, Roles: []servicekey.Role{servicekey.RoleMatchmaker},
			Handler: (*api.Handlers).SetPlayerAge,
			Class:   gatepolicy.ClassInternal},

		// One player's experiment assignments (design/37 §10.3), for the economy's prices and
		// rewards. The economy's key; a read only.
		{Pattern: api.PlayerExperimentsPattern, Roles: []servicekey.Role{servicekey.RoleEconomy},
			Handler: (*api.Handlers).PlayerExperiments,
			Class:   gatepolicy.ClassInternal},
	}
}
