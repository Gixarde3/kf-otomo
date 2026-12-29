package matchhandoff

import (
	"encoding/json"
	"fmt"
	"regexp"
	"time"
)

// Limits. They are Otomo's, not a game's: a request that breaks one is refused whatever
// the game's own schema allows.
const (
	// MinMembers and MaxMembers bound a match, as doc 14 §4.2 bounds an allocation.
	MinMembers = 1
	MaxMembers = 8
	// MaxOpaqueBytes caps each opaque member of a placement (endpoint, meta). Session
	// stores and forwards them and reads neither, so it does not let them grow without
	// bound.
	MaxOpaqueBytes = 16 << 10
	// MaxLoadoutBytes caps one loadout snapshot's document, the same bound Session puts
	// on a loadout it stores.
	MaxLoadoutBytes = 64 << 10
)

// CredentialPlacementClaim is the Credential.Kind of the placement claim doc 22 §2.1
// describes: an Ed25519 JWT minted by the Allocator. A transport may define other kinds.
const CredentialPlacementClaim = "placement_claim"

// Capability is something a transport module may or may not do. Capabilities are
// declared, never assumed (doc 22 §3.2): a caller that needs one checks for it first.
type Capability string

const (
	CapJoinReports Capability = "join_reports" // tells Session when a client connects
	CapEndReports  Capability = "end_reports"  // tells Session when the match ends
	CapRevoke      Capability = "revoke"       // can remove one player at the wire
	CapMetrics     Capability = "metrics"
	CapRegions     Capability = "regions"
	// CapHostReports: a peer-hosted transport (design 31 §4) also reports when the host leg
	// is lost and the resume window starts, through HostReporter. Optional: Session never
	// waits for it, and no match state branches on it.
	CapHostReports Capability = "host_reports"
)

// Credential is what a client presents to join. Only the transport reads Value: Session
// stores it and hands it to the player, and the client passes it through. ExpiresAt is the
// moment after which the transport refuses it.
type Credential struct {
	Kind      string    `json:"kind"`
	Value     string    `json:"value"`
	ExpiresAt time.Time `json:"expires_at"`
}

// LoadoutSnapshot is one member's loadout as Session read it at launch: the schema
// version and revision it was saved at, and the document itself, untouched. The match
// runs on exactly this revision whatever the player saves afterwards.
type LoadoutSnapshot struct {
	SchemaVersion int             `json:"schema_version"`
	Revision      int             `json:"revision"`
	Document      json.RawMessage `json:"document"`
}

// Member is one player in a match.
type Member struct {
	PlayerID   string     `json:"player_id"`
	Credential Credential `json:"credential"`
	// Loadout is nil for a member with no loadout: the game has none, or the player has
	// not saved one (or it expired).
	Loadout *LoadoutSnapshot `json:"loadout,omitempty"`
}

// PlaceRequest is what Session sends a transport to place a match.
type PlaceRequest struct {
	MatchID string `json:"match_id"`
	PartyID string `json:"party_id,omitempty"`
	// Region is where the match should run; empty lets the transport choose.
	Region  string   `json:"region,omitempty"`
	Members []Member `json:"members"`
}

// Placement is a transport's answer: where the match is. Endpoint and Meta are opaque to
// Session (a JSON object each, which it validates only as such) and are interpreted by
// the transport's connector on the client.
type Placement struct {
	MatchID   string          `json:"match_id"`
	Transport string          `json:"transport"`
	Region    string          `json:"region,omitempty"`
	Endpoint  json.RawMessage `json:"endpoint"`
	Meta      json.RawMessage `json:"meta,omitempty"`
	// ExpiresAt is how long the placement is held for players to connect. A match that
	// nobody has joined by then ends with reason "expired" (doc 14 §9).
	ExpiresAt time.Time `json:"expires_at"`
}

// Descriptor is what one client receives (doc 22 §2.2): the placement plus that player's
// own credential. Session builds it; the client's connector reads it.
type Descriptor struct {
	Transport  string          `json:"transport"`
	Region     string          `json:"region,omitempty"`
	Endpoint   json.RawMessage `json:"endpoint"`
	Credential Credential      `json:"credential"`
	Meta       json.RawMessage `json:"meta,omitempty"`
}

// DescriptorFor is the descriptor for the player holding credential c.
func (p Placement) DescriptorFor(c Credential) Descriptor {
	return Descriptor{
		Transport:  p.Transport,
		Region:     p.Region,
		Endpoint:   p.Endpoint,
		Credential: c,
		Meta:       p.Meta,
	}
}

// Admission is what a Gate returns for a client it admits: who, into which match, and the
// loadout snapshot the match holds for them. A game server reads its loadouts from here.
type Admission struct {
	MatchID  string
	PlayerID string
	Loadout  *LoadoutSnapshot
}

// Health is a transport's report of itself.
type Health struct {
	OK       bool
	Regions  []string
	Capacity int // matches it can still place
}

var transportName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

// Validate checks the request is well formed. It reads no loadout and no credential: it
// checks that they are present and shaped as the contract says.
func (r PlaceRequest) Validate() error {
	if r.MatchID == "" {
		return invalidf("match_id is required")
	}
	if n := len(r.Members); n < MinMembers || n > MaxMembers {
		return invalidf("a match has %d to %d members, got %d", MinMembers, MaxMembers, n)
	}
	seen := make(map[string]bool, len(r.Members))
	for i, m := range r.Members {
		if m.PlayerID == "" {
			return invalidf("members[%d].player_id is required", i)
		}
		if seen[m.PlayerID] {
			return invalidf("members[%d]: player %s is listed twice", i, m.PlayerID)
		}
		seen[m.PlayerID] = true
		if err := m.Credential.validate(); err != nil {
			return invalidf("members[%d].credential: %v", i, err)
		}
		if m.Loadout != nil {
			if err := m.Loadout.validate(); err != nil {
				return invalidf("members[%d].loadout: %v", i, err)
			}
		}
	}
	return nil
}

func (c Credential) validate() error {
	switch {
	case c.Kind == "":
		return fmt.Errorf("kind is required")
	case c.Value == "":
		return fmt.Errorf("value is required")
	case c.ExpiresAt.IsZero():
		return fmt.Errorf("expires_at is required")
	}
	return nil
}

func (l LoadoutSnapshot) validate() error {
	if l.SchemaVersion < 1 {
		return fmt.Errorf("schema_version must be at least 1")
	}
	if l.Revision < 1 {
		return fmt.Errorf("revision must be at least 1")
	}
	if len(l.Document) > MaxLoadoutBytes {
		return fmt.Errorf("document is larger than %d bytes", MaxLoadoutBytes)
	}
	return requireObject(l.Document, "document")
}

// Validate checks the placement is well formed: a named transport, an endpoint and a
// meta that are JSON objects of a sensible size, and an expiry. It never reads inside the
// endpoint or meta.
func (p Placement) Validate() error {
	if p.MatchID == "" {
		return invalidf("match_id is required")
	}
	if !transportName.MatchString(p.Transport) {
		return invalidf("transport %q is not a name: lower-case letters, digits, '.', '_' or '-', at most 63 characters", p.Transport)
	}
	if len(p.Endpoint) > MaxOpaqueBytes || len(p.Meta) > MaxOpaqueBytes {
		return invalidf("endpoint and meta are each limited to %d bytes", MaxOpaqueBytes)
	}
	if err := requireObject(p.Endpoint, "endpoint"); err != nil {
		return invalidf("%v", err)
	}
	if len(p.Meta) > 0 {
		if err := requireObject(p.Meta, "meta"); err != nil {
			return invalidf("%v", err)
		}
	}
	if p.ExpiresAt.IsZero() {
		return invalidf("expires_at is required")
	}
	return nil
}

// requireObject reports an error unless raw is one JSON object.
func requireObject(raw json.RawMessage, name string) error {
	var v map[string]json.RawMessage
	if err := json.Unmarshal(raw, &v); err != nil || v == nil {
		return fmt.Errorf("%s must be a JSON object", name)
	}
	return nil
}
