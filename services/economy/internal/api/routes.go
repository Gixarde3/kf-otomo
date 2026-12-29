package api

import (
	"net/http"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/servicekey"
)

// Group names who may call a route. It is the whole of the authorisation decision the server makes
// before a handler runs: a player route takes an Auth-issued player token, an internal route takes
// a D4 service key, a staff route takes admin-auth's staff token at a minimum role. It is not
// derivable from the path — the prefixes are a convention Gateway's route tables also follow, but
// the binding that matters is the one in this table, because this is the process a request
// actually reaches.
type Group int

const (
	GroupPlayer   Group = iota + 1 // Auth-issued player tokens; one player's own data only
	GroupInternal                  // a D4 service key; the game server's and the matchmaker's claim path
	GroupStaff                     // admin-auth staff tokens, at the route's minimum role
	// GroupWebhook takes no token at all: a store's or a payment processor's notification,
	// authenticated by the sender's own signature, which the handler verifies before it reads
	// anything (design/47). It is served on the public listener, reached through the gateway's
	// public /webhooks/economy/ rows.
	GroupWebhook
)

// String returns the group's name for logs.
func (g Group) String() string {
	switch g {
	case GroupPlayer:
		return "player"
	case GroupInternal:
		return "internal"
	case GroupStaff:
		return "staff"
	case GroupWebhook:
		return "webhook"
	default:
		return "unknown"
	}
}

// Route is one endpoint this service serves, together with the identity domain that may call it.
//
// The path is the *external* path, prefix and all: Gateway forwards /api/player/economy/* and
// Gateway_dev forwards /api/admin/economy/*, neither stripping the prefix (the same convention
// Session's and Config's routes follow), so a route registered here is the path a caller actually
// requests.
type Route struct {
	Method string
	Path   string
	Group  Group

	// Roles narrows an internal route to the service-key roles that may call it. Empty means
	// every role in servicekey.Roles, so a role added there would silently widen such a route;
	// every internal route below names its roles for that reason. T1 is the two sides kept apart:
	// the payout routes take RoleGameServer and the match-claim route RoleMatchmaker, so neither
	// caller can both author the record that authorises a payout and ask for it.
	Roles []servicekey.Role

	// MinRole is the least staff role a staff route admits. Ignored for the other groups.
	MinRole auth.Role
}

// Pattern returns the string to register with net/http.ServeMux: "<METHOD> <path>".
func (r Route) Pattern() string {
	return r.Method + " " + r.Path
}

// The external prefixes.
const (
	PlayerPrefix   = "/api/player/economy"
	InternalPrefix = "/internal/economy"
	AdminPrefix    = "/api/admin/economy"
	WebhookPrefix  = "/webhooks/economy"
)

// Routes returns this service's route table as the single place where a path and its identity
// domain are stated.
//
// The player surface is what a game client needs to show a wallet, an inventory, a shop, a gacha,
// its missions and the rewards still owed to it. The internal surface is what a game server reports
// and asks for. The staff surface is deliberately small: read a player, read the journal, grant by
// hand with a reason — the two questions an operator asks during an incident ("what does this
// player have" and "did the money move") and the one action they need.
func Routes() []Route {
	return []Route{
		// --- the player's own state (design/24 §2.3, EC-B5…EC-B7) ---
		{Method: http.MethodGet, Path: PlayerPrefix + "/wallet", Group: GroupPlayer},
		{Method: http.MethodGet, Path: PlayerPrefix + "/inventory", Group: GroupPlayer},
		{Method: http.MethodGet, Path: PlayerPrefix + "/shop", Group: GroupPlayer},
		{Method: http.MethodPost, Path: PlayerPrefix + "/shop/purchase", Group: GroupPlayer},
		{Method: http.MethodGet, Path: PlayerPrefix + "/gacha/pools", Group: GroupPlayer},
		{Method: http.MethodPost, Path: PlayerPrefix + "/gacha/roll", Group: GroupPlayer},
		{Method: http.MethodGet, Path: PlayerPrefix + "/tasks", Group: GroupPlayer},
		{Method: http.MethodPost, Path: PlayerPrefix + "/tasks/claim", Group: GroupPlayer},
		// A peer-hosted match's reports (p2p-wire §4.4): stored, then settled by the developer's
		// economy.trust p2p_host policy after the match ends. Nothing on this route pays directly.
		{Method: http.MethodPost, Path: PlayerPrefix + "/match-reports", Group: GroupPlayer},
		// The player's own unclaimed rewards. A client cannot render a box it cannot list,
		// and this read is what makes the feature reachable from the client at all.
		{Method: http.MethodGet, Path: PlayerPrefix + "/entitlements", Group: GroupPlayer},
		// The gift box: the caller's unopened gifts (entitlements of a kind that declares
		// player_claim), after delivering any open gift campaign they have not received, and the
		// open that pays one. The open finds the row among the caller's own only.
		{Method: http.MethodGet, Path: PlayerPrefix + "/gifts", Group: GroupPlayer},
		{Method: http.MethodPost, Path: PlayerPrefix + "/gifts/{id}/open", Group: GroupPlayer},
		// Instanced items (design/33): the rules a copy is rolled and upgraded by, disclosed as a
		// pool's weights are, and the two things a player does to a copy they hold. Both writes
		// find the copy among the caller's own rows only.
		{Method: http.MethodGet, Path: PlayerPrefix + "/instances/rules", Group: GroupPlayer},
		{Method: http.MethodPost, Path: PlayerPrefix + "/instances/upgrade", Group: GroupPlayer},
		{Method: http.MethodPost, Path: PlayerPrefix + "/instances/dismantle", Group: GroupPlayer},
		// Store purchases and web payments (design/47): what can be bought and where, the check a
		// game makes before it opens a store's purchase sheet, the submission of a store transaction
		// (verified with the store, recorded once per store transaction, granted through the
		// ledger), the caller's own purchases, and a web checkout with its status.
		{Method: http.MethodGet, Path: PlayerPrefix + "/store/products", Group: GroupPlayer},
		{Method: http.MethodPost, Path: PlayerPrefix + "/purchases/check", Group: GroupPlayer},
		{Method: http.MethodPost, Path: PlayerPrefix + "/purchases/verify", Group: GroupPlayer},
		{Method: http.MethodGet, Path: PlayerPrefix + "/purchases", Group: GroupPlayer},
		{Method: http.MethodGet, Path: PlayerPrefix + "/purchases/{id}", Group: GroupPlayer},
		{Method: http.MethodPost, Path: PlayerPrefix + "/checkouts", Group: GroupPlayer},
		{Method: http.MethodGet, Path: PlayerPrefix + "/checkouts/{id}", Group: GroupPlayer},

		// --- webhooks: stores and payment processors, verified by their own signatures ---
		{Method: http.MethodPost, Path: WebhookPrefix + "/apple", Group: GroupWebhook},
		{Method: http.MethodPost, Path: WebhookPrefix + "/google", Group: GroupWebhook},
		{Method: http.MethodPost, Path: WebhookPrefix + "/payments/{driver}", Group: GroupWebhook},

		// --- internal: payouts, claims and progress ---
		//
		// A configured reward class paid to a player under a caller-chosen key.
		{Method: http.MethodPost, Path: InternalPrefix + "/grants", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},
		// A finished match reported once, keyed by the match id: the reward route for reward classes
		// (design 32 R0). Paid only against a match the platform observed, within economy.trust.
		{Method: http.MethodPost, Path: InternalPrefix + "/match-reports", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},
		// The catalogue, for a caller that must know what an item is before it acts on an id:
		// one entry's facts, and — with ?player_id= — whether that player holds it. Session's
		// key alone may call it, because Session is the only caller that needs a catalogue
		// without the power to move anything; a game server knows its own catalogue.
		{Method: http.MethodGet, Path: InternalPrefix + "/items/{id}", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleSession}},
		// Session's experiment metrics job (design/37 §11.2): per player window, the money paid
		// into the economy and the matches finished. Sums and counts only, and Session's key only.
		{Method: http.MethodPost, Path: InternalPrefix + "/experiment-facts", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleSession}},
		// The match reward: keyed by the match id and paid only against a match the platform
		// observed (T1, T2).
		{Method: http.MethodPost, Path: InternalPrefix + "/loot", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},
		// A counter advanced by a game fact, keyed so a retried report counts once. It grants
		// nothing by itself: what a counter is worth is a track's step, claimed on the player
		// plane, which is what stops a game server paying a player through the back door.
		{Method: http.MethodPost, Path: InternalPrefix + "/progress", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},
		// The present value of a counter that is set rather than added to: a current run length, which the
		// game server knows the moment a match ends and which falls to zero on a loss. Same key
		// discipline, same power (it grants nothing), and the answer carries the high-water mark a
		// gauge step is measured against.
		{Method: http.MethodPost, Path: InternalPrefix + "/progress/gauge", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},
		// A declared fact reported with its typed fields. The successor to /progress and the same
		// refusal shape: it moves a number, never a balance, and a track's step is still what pays.
		{Method: http.MethodPost, Path: InternalPrefix + "/facts", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},
		// The platform's own record that a match happened: the write side of T1. Only the
		// matchmaker's key may call it, which is what keeps a game server from inventing the match
		// it is about to be paid for.
		{Method: http.MethodPost, Path: InternalPrefix + "/matches", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleMatchmaker}},
		// A consume: items and money out, and optionally the attrs of one item changed, in one
		// keyed transaction. This is an upgrade: spend the duplicate copies and the currency,
		// raise the level, all or nothing.
		{Method: http.MethodPost, Path: InternalPrefix + "/consume", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},
		// The attrs of one possession: the keys a patch names are set, the others stay. It moves
		// nothing, so it is for state a game owns outright (an item's next-available time).
		{Method: http.MethodPost, Path: InternalPrefix + "/items/attrs", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},
		// One value of one possession, moved by one: a level or a counter, with an optional
		// ceiling, in a single keyed statement.
		{Method: http.MethodPost, Path: InternalPrefix + "/items/advance", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},
		// A reward owed to a player, recorded now and claimable once — not before its
		// available_at. Creating and reading are the caller's two halves: a game server records
		// a crate, a compensation or an event mail, and reads back what it recorded. The kind is
		// what the record is; the rule names the class that pays, so the caller names no amount.
		{Method: http.MethodPost, Path: InternalPrefix + "/entitlements", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},
		{Method: http.MethodGet, Path: InternalPrefix + "/entitlements", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},
		// The claim: pays the row's reward class through the ledger, once. The id is the path
		// parameter because it is the thing being claimed, and the body carries the player
		// because the caller is a service, not the player.
		{Method: http.MethodPost, Path: InternalPrefix + "/entitlements/{id}/claim", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},
		// What an early claim of that row would cost now, so a game can show the price.
		{Method: http.MethodGet, Path: InternalPrefix + "/entitlements/{id}/early_claim", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},

		// One boolean about one possession: does this player hold this item? Chat asks it for
		// every message that carries an attachment, so an item granted or consumed a moment ago
		// is usable or not usable now rather than at the last cache refresh. Read only, and the
		// answer is a body rather than a status: `owned: false` is a 200, because a player who
		// holds nothing is a player, not a missing route. A game server asks the same question
		// before it lets a player equip something into a match, rather than trusting the client.
		{Method: http.MethodGet, Path: InternalPrefix + "/players/{player_id}/items/{item_id}", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleChat, servicekey.RoleGameServer}},
		// The held items of a peer-hosted match's players, for its signed roster (p2p-wire §3.4).
		// After the id of an instanced item come that player's copies, one descriptor string each.
		{Method: http.MethodPost, Path: InternalPrefix + "/players/owned", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleMatchmaker}},
		// One player's held items under an id prefix and every copy of the instanced ones with
		// its attrs: what a dedicated game server reads when a player joins, so that it applies a
		// copy's rolled attributes from the economy's row and not from what a client claims.
		{Method: http.MethodGet, Path: InternalPrefix + "/players/{player_id}/instances", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleGameServer}},

		// A player's data as a subject (design/41): everything the economy holds about one player,
		// exported, or erased by the rule in internal/store/subject.go. Session's key alone: Session
		// runs the privacy requests, and no other caller has a reason to read or remove a player
		// wholesale.
		{Method: http.MethodGet, Path: InternalPrefix + "/subjects/{player_id}", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleSession}},
		{Method: http.MethodDelete, Path: InternalPrefix + "/subjects/{player_id}", Group: GroupInternal, Roles: []servicekey.Role{servicekey.RoleSession}},

		// --- staff: look, and grant by hand ---
		{Method: http.MethodGet, Path: AdminPrefix + "/players/{id}", Group: GroupStaff, MinRole: auth.RoleViewer},
		{Method: http.MethodGet, Path: AdminPrefix + "/players/{id}/ledger", Group: GroupStaff, MinRole: auth.RoleViewer},
		// The rewards owed to one player, with what an early claim would cost now: the third
		// question of an incident ("what is this player still owed").
		{Method: http.MethodGet, Path: AdminPrefix + "/players/{id}/entitlements", Group: GroupStaff, MinRole: auth.RoleViewer},
		{Method: http.MethodGet, Path: AdminPrefix + "/reconciliation", Group: GroupStaff, MinRole: auth.RoleViewer},
		// A hand-made grant is a live_ops act and needs a reason, because it is the one way value
		// enters the economy without a game fact behind it.
		{Method: http.MethodPost, Path: AdminPrefix + "/grants", Group: GroupStaff, MinRole: auth.RoleLiveOps},
		// Gift campaigns: a reward class sent as a gift to one player, a list, or everyone who
		// comes back while it is open (a maintenance compensation). Reading is viewer; sending and
		// cancelling move value and are live_ops with a reason, like a hand-made grant.
		{Method: http.MethodGet, Path: AdminPrefix + "/gift-options", Group: GroupStaff, MinRole: auth.RoleViewer},
		{Method: http.MethodGet, Path: AdminPrefix + "/gift-campaigns", Group: GroupStaff, MinRole: auth.RoleViewer},
		{Method: http.MethodGet, Path: AdminPrefix + "/gift-campaigns/{id}", Group: GroupStaff, MinRole: auth.RoleViewer},
		{Method: http.MethodPost, Path: AdminPrefix + "/gift-campaigns", Group: GroupStaff, MinRole: auth.RoleLiveOps},
		{Method: http.MethodPost, Path: AdminPrefix + "/gift-campaigns/{id}/cancel", Group: GroupStaff, MinRole: auth.RoleLiveOps},
		// A player's store and web purchases with their history (design/47), and the two hand
		// corrections: reverse a grant, and grant again. Both are live_ops with a reason, like a
		// hand-made grant, and neither moves money at the store.
		{Method: http.MethodGet, Path: AdminPrefix + "/players/{id}/purchases", Group: GroupStaff, MinRole: auth.RoleViewer},
		{Method: http.MethodPost, Path: AdminPrefix + "/purchases/{id}/refund", Group: GroupStaff, MinRole: auth.RoleLiveOps},
		{Method: http.MethodPost, Path: AdminPrefix + "/purchases/{id}/regrant", Group: GroupStaff, MinRole: auth.RoleLiveOps},

		// --- staff: hooks and replay (design/44) ---
		//
		// The hook bindings in force with each one's kill switch, and the audit of their runs.
		{Method: http.MethodGet, Path: AdminPrefix + "/hooks", Group: GroupStaff, MinRole: auth.RoleViewer},
		{Method: http.MethodGet, Path: AdminPrefix + "/hooks/runs", Group: GroupStaff, MinRole: auth.RoleViewer},
		// The kill switch: stops calling one studio hook without a release. It changes what a
		// payout path does, so it is a live_ops act with a reason, like a hand-made grant.
		{Method: http.MethodPut, Path: AdminPrefix + "/hooks/{name}/switch", Group: GroupStaff, MinRole: auth.RoleLiveOps},
		// What a draft of the rules and hooks would have moved over the recorded window, against what
		// the running rules move. Read-only: it writes nothing and calls no hook. The summary is the
		// same answer without per-record detail, so it names no player.
		{Method: http.MethodPost, Path: AdminPrefix + "/replay", Group: GroupStaff, MinRole: auth.RoleViewer},
		{Method: http.MethodPost, Path: AdminPrefix + "/replay/summary", Group: GroupStaff, MinRole: auth.RoleViewer},
	}
}
