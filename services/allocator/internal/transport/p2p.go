package transport

import (
	"errors"
	"fmt"
	"regexp"
)

// P2PHost is the peer-hosted transport (design 31): one player's client is the match's
// authoritative host, and every other player reaches it through the Gameplay Proxy in relay
// mode. No client learns another's address, so it is proxied exactly like otomo-udp.
const P2PHost = "p2p_host"

// MaxRoomPlayers is the largest peer-hosted match: one host and up to seven clients. It is
// matchhandoff's MaxMembers (design 31 §10 Q7); the relay frames a slot in one byte but
// will not carry more than this.
const MaxRoomPlayers = 8

// roomIDPattern is the shape of a room id: "room-" and 32 lowercase hex digits, inside the
// game_server.server_id pattern. Registration refuses it, so a game server can never take a
// room's row over.
var roomIDPattern = regexp.MustCompile(`^room-[0-9a-f]{32}$`)

// IsRoomID reports whether id is shaped like a room id the Allocator mints.
func IsRoomID(id string) bool { return roomIDPattern.MatchString(id) }

// p2pModule is the p2p_host transport. Like otomo-udp its endpoint is the Gameplay Proxy's
// public address, which is deployment configuration; what it adds to the descriptor is the
// room the claim's srv names and the player the Allocator chose to host, so every player can
// tell its own role from the one descriptor they all receive.
type p2pModule struct {
	address string
	port    int
}

// NewP2PHost returns the p2p_host module for a relay listening at address:port. main
// registers it only when ALLOCATOR_P2P_ENABLED is true, so a deployment without a relay
// answers 400 unknown_transport for it, the existing refusal.
func NewP2PHost(address string, port int) Module { return p2pModule{address: address, port: port} }

// Name is the transport's wire name.
func (p2pModule) Name() string { return P2PHost }

// Proxied is true: the relay is between every client and the host.
func (p2pModule) Proxied() bool { return true }

// ValidateTarget refuses every registration: a room is created by the Allocator in the
// reservation transaction, never registered by a process.
func (p2pModule) ValidateTarget(*Target) []string {
	return []string{"a p2p_host room is created by the Allocator for a peer-hosted match and cannot be registered"}
}

// Describe answers with the relay's public endpoint, the room and its host.
//
// A room bound to a registered proxy lives on that proxy (design/39 §3.5): its endpoint is
// that proxy's, and every claim for the room names it.
func (m p2pModule) Describe(p Placement) (Descriptor, error) {
	endpoint := &Address{Address: m.address, Port: m.port}
	if p.Proxy != nil {
		endpoint = p.Proxy.endpoint()
	} else if m.address == "" || m.port == 0 {
		return Descriptor{}, errors.New("p2p_host is configured without a public address")
	}
	if !IsRoomID(p.ServerID) {
		return Descriptor{}, fmt.Errorf("p2p_host placement %q is not a room", p.ServerID)
	}
	if p.HostPlayerID == "" {
		return Descriptor{}, fmt.Errorf("p2p_host placement %q has no host", p.ServerID)
	}
	return Descriptor{
		Endpoint:     endpoint,
		Room:         p.ServerID,
		HostPlayerID: p.HostPlayerID,
	}, nil
}
