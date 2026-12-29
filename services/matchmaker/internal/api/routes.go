package api

import (
	"net/http"

	"github.com/otomo-live/otomo/services/matchmaker/internal/servicekey"
)

// Route is one endpoint this service serves, together with the service-key roles that may
// call it.
//
// The path is the *internal* path, prefix and all: nothing outside otomo-net reaches this
// listener, and no gateway forwards to it, so a route registered here is the path a caller
// actually requests.
type Route struct {
	Method string
	Path   string

	// Roles narrows the route to the service-key roles that may call it. Empty means every
	// role in servicekey.Roles, so a role added there would silently widen such a route;
	// every route below names its roles for that reason. The two sides of a match are kept
	// apart: the Allocator registers a match and only a game server's end makes it claimable, so
	// neither caller can both author the roster a payout is built from and declare the match it
	// is paid for over (decision T1).
	Roles []servicekey.Role
}

// Pattern returns the string to register with net/http.ServeMux: "<METHOD> <path>".
func (r Route) Pattern() string {
	return r.Method + " " + r.Path
}

// InternalPrefix is the prefix every internal route shares. The internal listener is the only
// one with routes: the public listener serves nothing until the player API.
const InternalPrefix = "/internal/matchmaker"

// Routes returns the internal listener's route table as the single place where a path and the
// callers it admits are stated. The server builds its router from this table and refuses to
// start with a route that has no handler, so a path here is served or the process does not run.
func Routes() []Route {
	return []Route{
		// The Allocator registers the match it placed, with the roster it was given. The match
		// id is the Allocator's: it hands the same id to the game server, and a second identity
		// for one match would make the claim below unverifiable.
		{
			Method: http.MethodPost,
			Path:   InternalPrefix + "/matches",
			Roles:  []servicekey.Role{servicekey.RoleAllocator},
		},
		// One path, two callers, told apart by the key and never by the body. A game server
		// reports that the match it ran has ended, which is what makes the platform's match claim
		// due; it may not register a match, and any player list it sends is ignored, because the
		// claim is built from the roster registered above. The Allocator's outbox reports that it
		// ended the allocation a formed match ran on (03-matchmaker §7.5), which frees the match's
		// parties and makes no claim due.
		{
			Method: http.MethodPost,
			Path:   InternalPrefix + "/matches/{id}/ended",
			Roles:  []servicekey.Role{servicekey.RoleAllocator, servicekey.RoleGameServer},
		},
		// Who was in a formed match, which is the only question a chat channel asks to decide
		// whether a player may read or write it. The rows are this service's (formation writes
		// them), which is why the read is here and not in Session: a party's match id is cleared
		// when the match ends, while the roster of the match that just ran has to survive it.
		//
		// Chat's role only, and read only: the caller that needs a channel's audience is not the
		// caller that places or ends the match, so it cannot widen the roster it reads.
		{
			Method: http.MethodGet,
			Path:   InternalPrefix + "/matches/{id}/players",
			Roles:  []servicekey.Role{servicekey.RoleChat, servicekey.RolePatch},
		},
		// A player's export and erasure (design/41-player-data-rights.md): Session's privacy
		// worker, and nobody else. No other caller has a reason to read every match a player was
		// in, and none may remove a player from a roster.
		{
			Method: http.MethodGet,
			Path:   InternalPrefix + "/subjects/{player_id}",
			Roles:  []servicekey.Role{servicekey.RoleSession},
		},
		{
			Method: http.MethodDelete,
			Path:   InternalPrefix + "/subjects/{player_id}",
			Roles:  []servicekey.Role{servicekey.RoleSession},
		},
	}
}
