// Package relaybot is the relay's test harness (design 31 §9, GP-5): a fake Allocator that
// mints real Ed25519 claims and serves the routes the relay calls, an in-process UDP
// impairment shim, and headless host and client bots that measure loss, latency and
// cross-room leaks. The proxy's end-to-end tests and cmd/relaybot both use it. Nothing here
// binds anything but 127.0.0.1.
package relaybot

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/ticket"
)

// Issuer and Audience the fake signs with; the proxy under test must be configured with them.
const (
	Issuer   = "https://allocator.otomo.internal"
	Audience = "otomo:gameserver"
)

// Room is one room the fake Allocator holds.
type Room struct {
	ID           string
	AllocationID string
	HostID       string
	ClientIDs    []string
}

// EndedCall is one POST /internal/rooms/{id}/ended the relay made.
type EndedCall struct {
	RoomID, Reason string
	At             time.Time
}

// FakeAllocator serves JWKS, the server directory with rooms, and the relay's report routes.
type FakeAllocator struct {
	Key    string // the proxy key it requires
	pub    ed25519.PublicKey
	priv   ed25519.PrivateKey
	kid    string
	srv    *http.Server
	ln     net.Listener
	Region string
	// ProxyID is the prx every claim from HostClaim and ClientClaim carries; empty: none.
	ProxyID string

	mu         sync.Mutex
	rooms      map[string]Room
	order      []string
	ended      []EndedCall
	events     []map[string]any
	heartbeats int
	lastHB     map[string]any
	gone       map[string]bool
}

// NewFakeAllocator listens on addr ("127.0.0.1:0" for any port) and serves until Close.
func NewFakeAllocator(addr, key string) (*FakeAllocator, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	fa := &FakeAllocator{Key: key, pub: pub, priv: priv, kid: ticket.Thumbprint(pub), ln: ln,
		rooms: map[string]Room{}, gone: map[string]bool{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(ticket.JWKS(pub))
	})
	mux.HandleFunc("GET /internal/servers", fa.auth(fa.servers))
	mux.HandleFunc("POST /internal/rooms/heartbeat", fa.auth(fa.heartbeat))
	mux.HandleFunc("POST /internal/rooms/events", fa.auth(fa.eventsRoute))
	mux.HandleFunc("POST /internal/rooms/{room_id}/ended", fa.auth(fa.endedRoute))
	fa.srv = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = fa.srv.Serve(ln) }()
	return fa, nil
}

// URL is the fake's base URL.
func (fa *FakeAllocator) URL() string { return "http://" + fa.ln.Addr().String() }

// Close stops the server.
func (fa *FakeAllocator) Close() { _ = fa.srv.Close() }

func (fa *FakeAllocator) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+fa.Key {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

// NewID returns a random lowercase UUID v4.
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// AddRoom creates a room for players (1 host + players-1 clients) and lists it.
func (fa *FakeAllocator) AddRoom(players int) Room {
	rm := NewRoom(players)
	fa.ListRoom(rm)
	return rm
}

// NewRoom makes a room for players (1 host + players-1 clients) without listing it, so a
// test can mint its claims before the directory shows it.
func NewRoom(players int) Room {
	var b [16]byte
	_, _ = rand.Read(b[:])
	rm := Room{ID: "room-" + hex.EncodeToString(b[:]), AllocationID: NewID(), HostID: NewID()}
	for i := 1; i < players; i++ {
		rm.ClientIDs = append(rm.ClientIDs, NewID())
	}
	return rm
}

// ListRoom adds rm to the directory, as the Allocator does when it creates the match.
func (fa *FakeAllocator) ListRoom(rm Room) {
	fa.mu.Lock()
	fa.rooms[rm.ID] = rm
	fa.order = append(fa.order, rm.ID)
	fa.mu.Unlock()
}

// EndRoom removes a room from the directory and makes the next heartbeat list it as ended,
// as the real Allocator does after a release or expiry.
func (fa *FakeAllocator) EndRoom(id string) {
	fa.mu.Lock()
	delete(fa.rooms, id)
	fa.gone[id] = true
	fa.mu.Unlock()
}

// Ended returns the end reports received so far.
func (fa *FakeAllocator) Ended() []EndedCall {
	fa.mu.Lock()
	defer fa.mu.Unlock()
	return append([]EndedCall(nil), fa.ended...)
}

// Events returns the event types received so far, in order.
func (fa *FakeAllocator) Events() []string {
	fa.mu.Lock()
	defer fa.mu.Unlock()
	var out []string
	for _, e := range fa.events {
		out = append(out, fmt.Sprint(e["type"]))
	}
	return out
}

// Heartbeats returns how many heartbeats arrived and the last body.
func (fa *FakeAllocator) Heartbeats() (int, map[string]any) {
	fa.mu.Lock()
	defer fa.mu.Unlock()
	return fa.heartbeats, fa.lastHB
}

// ClaimOptions shape one minted claim.
type ClaimOptions struct {
	Subject, Alloc, Srv string
	HostKey             ed25519.PublicKey // non-nil: a host claim bound to it
	Region              string
	Proxy               string        // the prx claim; empty: none
	TTL                 time.Duration // default 60 s
	JTI                 string        // default random
	Role                string        // override (forged claims)
	JKT                 string        // override (forged claims)
}

// Mint signs a claim with the fake's key.
func (fa *FakeAllocator) Mint(o ClaimOptions) string {
	if o.TTL == 0 {
		o.TTL = time.Minute
	}
	if o.JTI == "" {
		var b [16]byte
		_, _ = rand.Read(b[:])
		o.JTI = base64.RawURLEncoding.EncodeToString(b[:])
	}
	now := time.Now()
	c := ticket.Claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: Issuer, Audience: jwt.ClaimStrings{Audience}, Subject: o.Subject,
			ExpiresAt: jwt.NewNumericDate(now.Add(o.TTL)), IssuedAt: jwt.NewNumericDate(now), ID: o.JTI,
		},
		Alloc: o.Alloc, Srv: o.Srv, Region: o.Region, Role: o.Role, Proxy: o.Proxy,
	}
	if o.HostKey != nil {
		c.Role = ticket.RoleHost
		c.Cnf = &ticket.Confirmation{JKT: ticket.Thumbprint(o.HostKey)}
	}
	if o.JKT != "" {
		c.Cnf = &ticket.Confirmation{JKT: o.JKT}
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, c)
	tok.Header["kid"] = fa.kid
	s, err := tok.SignedString(fa.priv)
	if err != nil {
		panic(err)
	}
	return s
}

// HostClaim mints the room host's claim bound to pub.
func (fa *FakeAllocator) HostClaim(rm Room, pub ed25519.PublicKey) string {
	return fa.Mint(ClaimOptions{Subject: rm.HostID, Alloc: rm.AllocationID, Srv: rm.ID, HostKey: pub, Region: fa.Region, Proxy: fa.ProxyID})
}

// ClientClaim mints one client's claim.
func (fa *FakeAllocator) ClientClaim(rm Room, player string) string {
	return fa.Mint(ClaimOptions{Subject: player, Alloc: rm.AllocationID, Srv: rm.ID, Region: fa.Region, Proxy: fa.ProxyID})
}

func (fa *FakeAllocator) servers(w http.ResponseWriter, _ *http.Request) {
	fa.mu.Lock()
	type roomInfo struct {
		AllocationID string `json:"allocation_id"`
		HostPlayerID string `json:"host_player_id"`
		MaxSlots     int    `json:"max_slots"`
	}
	type entry struct {
		ServerID     string    `json:"server_id"`
		InternalAddr string    `json:"internal_addr"`
		State        string    `json:"state"`
		Transport    string    `json:"transport"`
		Room         *roomInfo `json:"room,omitempty"`
	}
	out := []entry{}
	for _, id := range fa.order {
		rm, ok := fa.rooms[id]
		if !ok {
			continue
		}
		out = append(out, entry{ServerID: rm.ID, InternalAddr: "relay", State: "reserved", Transport: "p2p_host",
			Room: &roomInfo{AllocationID: rm.AllocationID, HostPlayerID: rm.HostID, MaxSlots: len(rm.ClientIDs)}})
	}
	fa.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"servers": out})
}

func (fa *FakeAllocator) heartbeat(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	fa.mu.Lock()
	fa.heartbeats++
	fa.lastHB = body
	ended := []string{}
	if rooms, ok := body["rooms"].([]any); ok {
		for _, x := range rooms {
			if m, ok := x.(map[string]any); ok {
				if id, _ := m["room_id"].(string); fa.gone[id] {
					ended = append(ended, id)
				}
			}
		}
	}
	fa.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]any{"ended": ended})
}

func (fa *FakeAllocator) endedRoute(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	id := r.PathValue("room_id")
	fa.mu.Lock()
	fa.ended = append(fa.ended, EndedCall{RoomID: id, Reason: body.Reason, At: time.Now()})
	delete(fa.rooms, id)
	fa.gone[id] = true
	fa.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (fa *FakeAllocator) eventsRoute(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Events []map[string]any `json:"events"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	fa.mu.Lock()
	fa.events = append(fa.events, body.Events...)
	fa.mu.Unlock()
	w.WriteHeader(http.StatusAccepted)
}

// HasEvent reports whether an event of type typ arrived.
func (fa *FakeAllocator) HasEvent(typ string) bool {
	for _, e := range fa.Events() {
		if strings.EqualFold(e, typ) {
			return true
		}
	}
	return false
}
