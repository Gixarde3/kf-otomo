// Package matchhandoff is the contract between Session, the Allocator and a transport for
// putting a party into a match (HO-1). The prose is design/27-match-handoff-
// contract.md; this package is the same contract as types, typed errors, a state machine,
// a JSON Schema and a fake transport.
//
// It builds on design/14-launch-handoff.md (the launch sequence and the join ticket) and
// design/22-transport-and-capability-modules.md (the connection descriptor and the
// transport module). Nothing here knows a game: the loadout is a JSON document Session
// passes through untouched, the endpoint and meta are opaque, and the credential is a
// string only the transport understands.
//
// The shape of the contract:
//
//   - Session sends a PlaceRequest: the match, its members, a credential minted for each
//     member and a loadout snapshot for each member that has one.
//   - A Module (the transport) answers with a Placement: where the match is, as an opaque
//     endpoint and meta, and until when the placement is held. Session turns it into one
//     Descriptor per player, which is what the client receives.
//   - A Gate (the transport, or the game server behind it) admits a client that presents
//     its credential, or refuses it with a typed error.
//   - An Issuer mints a fresh credential for a player while the match is live.
//
// Every refusal is an *Error with a Code, and each Code says what state it leaves the
// match in (see Code.MatchState), so a caller never has to guess.
package matchhandoff
