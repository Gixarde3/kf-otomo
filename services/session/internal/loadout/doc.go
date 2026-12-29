// Package loadout is Session's player loadout: the document a player equips before a
// match (Loadouts and gameplay handoff).
//
// The split of work, which this package keeps:
//
//   - Config holds the rules: the blank form a game's loadout must follow, one JSON Schema
//     per schema version (rules.go). Developers edit it; no player ever reads Config.
//   - Patch is how Session gets those rules (source.go), as it does for session.rules, and
//     how a client gets the blank form.
//   - Session holds each player's completed form. It validates a submission against the
//     rules for the version it names and stores it (store, loadoutcache), but knows no
//     game's item names or stat keys.
//
// Validator is the check. If the rules cannot be read it refuses the save with
// ErrRulesUnavailable, which tells the player to try again; the client keeps their edit.
//
// schema/loadout.v1.schema.json, with the examples in testdata/, is a reference version 1
// schema: the starting point a game can copy into its Config document and tighten.
package loadout
