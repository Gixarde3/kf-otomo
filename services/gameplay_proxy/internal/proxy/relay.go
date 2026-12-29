// Relay mode: peer-hosted rooms (design 31 §3; docs/p2p-wire-contract.md).
//
// A room is one host leg and up to seven client legs, all on the proxy's one public socket.
// A client leg carries raw game datagrams, exactly like a dedicated session; the host leg
// multiplexes every client with a 2-byte header toward the host and a 10-byte header (with
// the leg's 64-bit token) from it. Relay legs need no upstream socket and no goroutine: the
// read loop forwards them inline.
//
// The relay never parses, rewrites or logs a payload, never tells a host a client's address
// or a client the host's, and never queues: a datagram over any budget is dropped and
// counted. One mutex guards every room and leg; the read loop holds it only to decide, and
// writes after releasing it.
package proxy

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/directory"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/metrics"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/report"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/ticket"
)

// Relay-wide bounds that are not configuration.
const (
	maxSlotsPerRoom   = 7
	maxPendingHosts   = 256
	pendingHostTTL    = 10 * time.Second
	tombstoneTTL      = 2 * time.Minute
	maxProbeSources   = 4096
	relayTick         = 250 * time.Millisecond
	reasonRoomEnded   = "ended"
	reasonHostLost    = "host_lost"
	reasonGone        = "gone"
	reasonUnattached  = "unattached"
	eventHostReady    = "host_ready"
	eventHostResumed  = "host_resumed"
	eventHostLost     = "host_lost"
	eventJoined       = "joined"
	eventLeft         = "left"
	dropOversize      = "oversize"
	dropBadToken      = "bad_token"
	dropShort         = "short"
	dropNoSlot        = "no_slot"
	dropUnknownType   = "unknown_type"
	dropHostAbsent    = "host_absent"
	dropClientBudget  = "client_budget"
	dropHostBudget    = "host_budget"
	dropRoomBudget    = "room_budget"
	dropWriteError    = "write_error"
	roomWaiting       = roomState(0)
	roomAttached      = roomState(1)
	roomGrace         = roomState(2)
	roomClosed        = roomState(3)
	defaultMaxDatagra = 1410
)

type roomState int

// RelayReporter is where the relay reports. *report.Client implements it.
type RelayReporter interface {
	Event(report.Event)
	Ended(roomID, reason string)
}

// RelayConfig is relay mode's tunables (config.Relay plus the shared client idle timeout).
type RelayConfig struct {
	MaxRooms       int
	Region         string
	ClientPPS      int
	ClientBPS      int
	HostPPSPerSlot int
	HostBPSPerSlot int
	RoomPPS        int
	RoomBPS        int
	MaxDatagram    int
	HostIdle       time.Duration
	Grace          time.Duration
	AttachTimeout  time.Duration
	ClientIdle     time.Duration
	ProbePerIP     int
	ProbeTotal     int
	Metrics        *metrics.RelayMetrics
	Reporter       RelayReporter
}

// bucket is a token bucket with a burst of twice its rate.
type bucket struct {
	rate, tokens float64
	last         int64
}

func newBucket(rate float64, now time.Time) bucket {
	return bucket{rate: rate, tokens: 2 * rate, last: now.UnixNano()}
}

// allow takes n tokens if there are that many.
func (b *bucket) allow(now time.Time, n float64) bool {
	t := now.UnixNano()
	if t > b.last {
		b.tokens += float64(t-b.last) / 1e9 * b.rate
		if limit := 2 * b.rate; b.tokens > limit {
			b.tokens = limit
		}
		b.last = t
	}
	if b.tokens < n {
		return false
	}
	b.tokens -= n
	return true
}

type room struct {
	id, allocationID, hostPlayerID string
	maxSlots                       int
	state                          roomState
	jkt                            string
	host                           *leg
	slots                          []*leg // index 1..maxSlots
	pps, bps                       bucket
	created                        time.Time
	dirGen                         uint64
	graceSince                     time.Time
	lastNonce                      [NonceLen]byte
	everAttached                   bool
}

func (rm *room) clients() int {
	n := 0
	for _, l := range rm.slots[1:] {
		if l != nil {
			n++
		}
	}
	return n
}

type leg struct {
	addr     netip.AddrPort
	room     *room
	isHost   bool
	slot     byte
	playerID string
	uuid     [16]byte
	token    uint64
	ticket   string
	pps, bps bucket
	first    time.Time
	last     time.Time
	up, down int64
}

type pendingHost struct {
	nonce   [NonceLen]byte
	roomID  string
	claims  *ticket.Claims
	pub     ed25519.PublicKey
	expires time.Time
}

// outbound is one datagram to send after the lock is released.
type outbound struct {
	to  netip.AddrPort
	msg []byte
}

// Relay is relay mode's state. It is built by New when Config.Relay is set.
type Relay struct {
	cfg RelayConfig
	p   *Proxy
	m   *metrics.RelayMetrics
	rep RelayReporter

	mu         sync.Mutex
	rooms      map[string]*room
	tombstones map[string]time.Time
	legs       map[netip.AddrPort]*leg
	pending    map[netip.AddrPort]*pendingHost
	probeIP    map[netip.Addr]*bucket
	probeAll   bucket

	// scratch is the read loop's frame buffer; only the read loop touches it.
	scratch []byte
}

func newRelay(cfg RelayConfig, p *Proxy) *Relay {
	if cfg.MaxDatagram <= 0 {
		cfg.MaxDatagram = defaultMaxDatagra
	}
	if cfg.ClientIdle <= 0 {
		cfg.ClientIdle = 30 * time.Second
	}
	return &Relay{
		cfg:        cfg,
		p:          p,
		m:          cfg.Metrics,
		rep:        cfg.Reporter,
		rooms:      make(map[string]*room),
		tombstones: make(map[string]time.Time),
		legs:       make(map[netip.AddrPort]*leg),
		pending:    make(map[netip.AddrPort]*pendingHost),
		probeIP:    make(map[netip.Addr]*bucket),
		probeAll:   newBucket(float64(cfg.ProbeTotal), p.now()),
		scratch:    make([]byte, 0, 65536),
	}
}

func (r *Relay) event(e report.Event) {
	if r.rep != nil {
		r.rep.Event(e)
	}
}

func (r *Relay) send(out []outbound) {
	for _, o := range out {
		if _, err := r.p.conn.WriteToUDPAddrPort(o.msg, o.to); err != nil {
			r.m.Dropped(dropWriteError)
		}
	}
}

// ctl builds a proxy → host control frame.
func ctl(typ, slot byte, payload ...byte) []byte {
	return append([]byte{typ, slot}, payload...)
}

// handleLeg forwards a datagram from a relay leg and reports whether from is one.
func (r *Relay) handleLeg(from netip.AddrPort, pkt []byte) bool {
	r.mu.Lock()
	l := r.legs[from]
	if l == nil {
		r.mu.Unlock()
		return false
	}
	now := r.p.now()
	var out []outbound
	var to netip.AddrPort
	var data []byte
	var dir string
	if l.isHost {
		to, data, out = r.fromHostLocked(l, pkt, now)
		dir = metrics.DirectionToClient
	} else {
		to, data, out = r.fromClientLocked(l, pkt, now)
		dir = metrics.DirectionToHost
	}
	r.mu.Unlock()

	if data != nil {
		if _, err := r.p.conn.WriteToUDPAddrPort(data, to); err != nil {
			r.m.Dropped(dropWriteError)
		} else if dir == metrics.DirectionToHost {
			r.m.Relayed(dir, len(data)-HostHeaderOut)
		} else {
			r.m.Relayed(dir, len(data))
		}
	}
	r.send(out)
	return true
}

// fromHostLocked handles one host-leg datagram.
func (r *Relay) fromHostLocked(l *leg, pkt []byte, now time.Time) (netip.AddrPort, []byte, []outbound) {
	rm := l.room
	if len(pkt) > r.cfg.MaxDatagram {
		r.m.Dropped(dropOversize)
		return netip.AddrPort{}, nil, nil
	}
	typ, slot, tok, payload, ok := DecodeHostFrame(pkt)
	if !ok {
		r.m.Dropped(dropShort)
		return netip.AddrPort{}, nil, nil
	}
	if tok != l.token {
		r.m.Dropped(dropBadToken)
		return netip.AddrPort{}, nil, nil
	}
	l.last = now
	var out []outbound
	if rm.state == roomGrace {
		// The host came back on its own leg before grace ran out: no handshake needed,
		// its address and token still prove it.
		out = r.attachLocked(rm, now, true)
	}
	switch typ {
	case FrameData:
		if int(slot) < 1 || int(slot) > rm.maxSlots || rm.slots[slot] == nil {
			r.m.Dropped(dropNoSlot)
			return netip.AddrPort{}, nil, out
		}
		if !l.pps.allow(now, 1) || !l.bps.allow(now, float64(len(payload))) {
			r.m.Dropped(dropHostBudget)
			return netip.AddrPort{}, nil, out
		}
		if !rm.pps.allow(now, 1) || !rm.bps.allow(now, float64(len(payload))) {
			r.m.Dropped(dropRoomBudget)
			return netip.AddrPort{}, nil, out
		}
		c := rm.slots[slot]
		c.down += int64(len(payload))
		return c.addr, payload, out
	case FrameKeepalive:
		return l.addr, ctl(FrameKeepalive, 0), out
	case FrameKick:
		if int(slot) < 1 || int(slot) > rm.maxSlots || rm.slots[slot] == nil {
			r.m.Dropped(dropNoSlot)
			return netip.AddrPort{}, nil, out
		}
		r.p.log.Info("relay kick", slog.String("room", rm.id), slog.String("player", rm.slots[slot].playerID))
		return netip.AddrPort{}, nil, append(out, r.removeClientLocked(rm, int(slot), LeaveKicked, now)...)
	case FrameEnd:
		reason := reasonRoomEnded
		if len(payload) > 0 && payload[0] != EndOK {
			reason = reasonHostLost
		}
		ack := outbound{to: l.addr, msg: ctl(FrameEnd, 0)}
		r.closeRoomLocked(rm, reason, true, now)
		return netip.AddrPort{}, nil, append(out, ack)
	default:
		r.m.Dropped(dropUnknownType)
		return netip.AddrPort{}, nil, out
	}
}

// fromClientLocked handles one client-leg datagram.
func (r *Relay) fromClientLocked(l *leg, pkt []byte, now time.Time) (netip.AddrPort, []byte, []outbound) {
	if raw, ok := DecodeHandshake(pkt); ok && raw == l.ticket {
		l.last = now
		return l.addr, replyOK, nil
	}
	if len(pkt) > MaxClientBytes {
		r.m.Dropped(dropOversize)
		return netip.AddrPort{}, nil, nil
	}
	l.last = now
	rm := l.room
	if rm.state != roomAttached || rm.host == nil {
		r.m.Dropped(dropHostAbsent)
		return netip.AddrPort{}, nil, nil
	}
	if !l.pps.allow(now, 1) || !l.bps.allow(now, float64(len(pkt))) {
		r.m.Dropped(dropClientBudget)
		return netip.AddrPort{}, nil, nil
	}
	if !rm.pps.allow(now, 1) || !rm.bps.allow(now, float64(len(pkt))) {
		r.m.Dropped(dropRoomBudget)
		return netip.AddrPort{}, nil, nil
	}
	l.up += int64(len(pkt))
	r.scratch = append(r.scratch[:0], FrameData, l.slot)
	r.scratch = append(r.scratch, pkt...)
	return rm.host.addr, r.scratch, nil
}

// roomLocked returns the room for a directory entry, creating it within the room cap. It
// answers nil and the refusal reason when the room is closed or the relay is full.
func (r *Relay) roomLocked(srv directory.Server, now time.Time) (*room, byte) {
	if rm := r.rooms[srv.ServerID]; rm != nil {
		return rm, 0
	}
	if _, dead := r.tombstones[srv.ServerID]; dead {
		return nil, ReasonRoomFull
	}
	if len(r.rooms) >= r.cfg.MaxRooms {
		return nil, ReasonRoomFull
	}
	slots := srv.Room.MaxSlots
	if slots < 1 {
		slots = 1
	}
	if slots > maxSlotsPerRoom {
		slots = maxSlotsPerRoom
	}
	rm := &room{
		id: srv.ServerID, allocationID: srv.Room.AllocationID, hostPlayerID: strings.ToLower(srv.Room.HostPlayerID),
		maxSlots: slots, slots: make([]*leg, slots+1), created: now, dirGen: r.p.dir.Generation(),
		pps: newBucket(float64(r.cfg.RoomPPS), now), bps: newBucket(float64(r.cfg.RoomBPS), now),
	}
	r.rooms[rm.id] = rm
	r.m.SetRooms(len(r.rooms))
	return rm, 0
}

// lookupRoom resolves a claim's srv to a room entry. A miss is decided on a listing
// fetched after it: the Allocator lists a room from the moment the match is created, and
// the host's claim can arrive well inside a second of a client's handshake having just
// refreshed the directory, so a rate-limited miss must wait for the fetch rather than
// refuse the host with OTNO 4, which the host treats as final.
func (r *Relay) lookupRoom(ctx context.Context, srv string) (directory.Server, bool) {
	s, ok := r.p.dir.LookupFresh(ctx, srv, immediateRefresh)
	return s, ok && s.IsRoom()
}

func (r *Relay) regionOK(c *ticket.Claims) bool { return regionOK(r.cfg.Region, c) }

// regionOK reports whether a claim may be used at a proxy in region want (PROXY_REGION).
// It is the check for every claim, a dedicated server's as well as a room's: a ticket the
// Allocator minted for one region is refused by a proxy in another. An empty want (no
// PROXY_REGION) or a claim with no region (one minted before claims carried it) skips the
// check; the Allocator stamps ALLOCATOR_REGION, "default" unless set, into every claim.
func regionOK(want string, c *ticket.Claims) bool {
	return want == "" || c.Region == "" || c.Region == want
}

// hostHello handles OTH1. It runs off the read loop because verifying the claim may fetch
// the JWKS and finding the room may refresh the directory.
func (r *Relay) hostHello(ctx context.Context, from netip.AddrPort, raw string, pub ed25519.PublicKey) {
	refuse := func(reason byte, result string) {
		r.m.Handshake(metrics.KindHost, result)
		r.p.reply(from, replyRefused(reason))
	}
	claims, err := r.p.auth.Verify(ctx, raw)
	if err != nil {
		if errors.Is(err, ticket.ErrExpired) {
			refuse(reasonExpired, metrics.ResultExpired)
		} else {
			refuse(reasonInvalid, metrics.ResultInvalid)
		}
		return
	}
	if !claims.IsHost() || claims.HostJKT() != ticket.Thumbprint(pub) || !r.regionOK(claims) {
		refuse(reasonInvalid, metrics.ResultInvalid)
		return
	}
	srv, ok := r.lookupRoom(ctx, claims.Srv)
	if !ok {
		refuse(reasonUnknownServer, metrics.ResultUnknownServer)
		return
	}
	if !strings.EqualFold(claims.Subject, srv.Room.HostPlayerID) || !strings.EqualFold(claims.Alloc, srv.Room.AllocationID) {
		refuse(reasonInvalid, metrics.ResultInvalid)
		return
	}

	now := r.p.now()
	r.mu.Lock()
	rm, why := r.roomLocked(srv, now)
	switch {
	case rm == nil:
		r.mu.Unlock()
		refuse(why, metrics.ResultRoomFull)
		return
	case rm.state == roomClosed || (rm.jkt != "" && rm.jkt != claims.HostJKT()):
		r.mu.Unlock()
		refuse(ReasonRoomFull, metrics.ResultRoomFull)
		return
	}
	if r.p.replay.check(claims.ID, from, now) == replayReused {
		r.mu.Unlock()
		refuse(reasonReused, metrics.ResultReused)
		return
	}
	ph := r.pending[from]
	if ph == nil || ph.claims.ID != claims.ID || !now.Before(ph.expires) {
		if ph == nil && len(r.pending) >= maxPendingHosts {
			r.mu.Unlock()
			r.m.Handshake(metrics.KindHost, metrics.ResultBusy)
			return
		}
		ph = &pendingHost{roomID: rm.id, claims: claims, pub: pub, expires: now.Add(pendingHostTTL)}
		if _, err := rand.Read(ph.nonce[:]); err != nil {
			r.mu.Unlock()
			return
		}
		r.pending[from] = ph
	}
	nonce := ph.nonce
	r.mu.Unlock()
	r.p.reply(from, EncodeChallenge(nonce))
}

// hostProof handles OTHP inline: no I/O, one signature check, and only for an address that
// has a pending challenge (which exists only after a validly signed host claim).
func (r *Relay) hostProof(from netip.AddrPort, pkt []byte) {
	nonce, sig, ok := DecodeProof(pkt)
	if !ok {
		return
	}
	now := r.p.now()
	r.mu.Lock()
	// A retransmitted proof after attach gets the same OTHK again.
	if l := r.legs[from]; l != nil && l.isHost && l.room.lastNonce == nonce {
		msg := EncodeHostOK(l.token, l.room.maxSlots)
		r.mu.Unlock()
		r.p.reply(from, msg)
		return
	}
	ph := r.pending[from]
	if ph == nil || ph.nonce != nonce || !now.Before(ph.expires) {
		r.mu.Unlock()
		return
	}
	delete(r.pending, from)
	refuse := func(reason byte, result string) {
		r.mu.Unlock()
		r.m.Handshake(metrics.KindHost, result)
		r.p.reply(from, replyRefused(reason))
	}
	rm := r.rooms[ph.roomID]
	if rm == nil || rm.state == roomClosed {
		refuse(ReasonRoomFull, metrics.ResultRoomFull)
		return
	}
	pubJKT := ph.claims.HostJKT()
	if !ed25519.Verify(ph.pub, ProofMessage(nonce, ph.roomID), sig) {
		refuse(reasonInvalid, metrics.ResultBadProof)
		return
	}
	if rm.jkt != "" && rm.jkt != pubJKT {
		refuse(ReasonRoomFull, metrics.ResultRoomFull)
		return
	}
	switch r.p.replay.check(ph.claims.ID, from, now) {
	case replayReused:
		refuse(reasonReused, metrics.ResultReused)
		return
	case replayNew:
		r.p.replay.remember(ph.claims.ID, from, ph.claims.ExpiresAt.Add(TicketLeeway))
	}

	var tok [8]byte
	_, _ = rand.Read(tok[:])
	if rm.host != nil {
		delete(r.legs, rm.host.addr)
	}
	slots := float64(rm.maxSlots)
	h := &leg{
		addr: from, room: rm, isHost: true, playerID: rm.hostPlayerID,
		token: binary.BigEndian.Uint64(tok[:]), first: now, last: now,
		pps: newBucket(float64(r.cfg.HostPPSPerSlot)*slots, now),
		bps: newBucket(float64(r.cfg.HostBPSPerSlot)*slots, now),
	}
	rm.host = h
	rm.jkt = pubJKT
	rm.lastNonce = nonce
	r.legs[from] = h
	resumed := rm.everAttached
	out := r.attachLocked(rm, now, resumed)
	msg := EncodeHostOK(h.token, rm.maxSlots)
	r.m.SetLegs(len(r.legs))
	r.mu.Unlock()

	r.m.Handshake(metrics.KindHost, metrics.ResultOK)
	r.p.reply(from, msg)
	r.send(out)
	r.p.log.Info("relay host attached", slog.String("room", rm.id), slog.Bool("resumed", resumed))
}

// attachLocked marks the room attached and, on a resume, re-sends JOIN for every live slot.
func (r *Relay) attachLocked(rm *room, now time.Time, resumed bool) []outbound {
	rm.state = roomAttached
	first := !rm.everAttached
	rm.everAttached = true
	if first {
		r.event(report.Event{RoomID: rm.id, Type: eventHostReady, PlayerID: rm.hostPlayerID, At: now})
		return nil
	}
	if !resumed {
		return nil
	}
	r.event(report.Event{RoomID: rm.id, Type: eventHostResumed, PlayerID: rm.hostPlayerID, At: now})
	var out []outbound
	for i, c := range rm.slots {
		if c != nil {
			out = append(out, outbound{to: rm.host.addr, msg: ctl(FrameJoin, byte(i), c.uuid[:]...)})
		}
	}
	return out
}

// clientJoin handles a verified OTJ1 whose srv is a room. It runs on the handshake
// goroutine, after the claim has been verified and the room resolved.
func (r *Relay) clientJoin(from netip.AddrPort, raw string, claims *ticket.Claims, srv directory.Server) {
	refuse := func(reason byte, result string) {
		r.m.Handshake(metrics.KindClient, result)
		r.p.reply(from, replyRefused(reason))
	}
	if claims.IsHost() || strings.EqualFold(claims.Subject, srv.Room.HostPlayerID) ||
		!strings.EqualFold(claims.Alloc, srv.Room.AllocationID) || !r.regionOK(claims) {
		refuse(reasonInvalid, metrics.ResultInvalid)
		return
	}
	id, ok := parseUUID(claims.Subject)
	if !ok {
		refuse(reasonInvalid, metrics.ResultInvalid)
		return
	}
	now := r.p.now()
	r.mu.Lock()
	rm, why := r.roomLocked(srv, now)
	if rm == nil || rm.state == roomClosed {
		r.mu.Unlock()
		if why == 0 {
			why = ReasonRoomFull
		}
		refuse(why, metrics.ResultRoomFull)
		return
	}
	if rm.state != roomAttached {
		// Not consumed: the client retries this very claim every 500 ms.
		r.mu.Unlock()
		refuse(ReasonHostNotReady, metrics.ResultHostNotReady)
		return
	}
	switch r.p.replay.check(claims.ID, from, now) {
	case replayReused:
		r.mu.Unlock()
		refuse(reasonReused, metrics.ResultReused)
		return
	case replaySameClient:
		if l := r.legs[from]; l != nil && !l.isHost && l.room == rm {
			r.mu.Unlock()
			r.m.Handshake(metrics.KindClient, metrics.ResultOK)
			r.p.reply(from, replyOK)
			return
		}
	}

	player := strings.ToLower(claims.Subject)
	var out []outbound
	slot := 0
	for i, c := range rm.slots {
		if c != nil && c.playerID == player {
			// The same player from a new address: the old leg is replaced in place.
			out = append(out, outbound{to: rm.host.addr, msg: ctl(FrameLeave, byte(i), LeaveReplaced)})
			r.leftEvent(c, now)
			delete(r.legs, c.addr)
			slot = i
			break
		}
	}
	if slot == 0 {
		for i := 1; i <= rm.maxSlots; i++ {
			if rm.slots[i] == nil {
				slot = i
				break
			}
		}
	}
	if slot == 0 {
		r.mu.Unlock()
		refuse(ReasonRoomFull, metrics.ResultRoomFull)
		return
	}
	r.p.replay.remember(claims.ID, from, claims.ExpiresAt.Add(TicketLeeway))
	c := &leg{
		addr: from, room: rm, slot: byte(slot), playerID: player, uuid: id, ticket: raw,
		first: now, last: now,
		pps: newBucket(float64(r.cfg.ClientPPS), now), bps: newBucket(float64(r.cfg.ClientBPS), now),
	}
	rm.slots[slot] = c
	r.legs[from] = c
	out = append(out, outbound{to: rm.host.addr, msg: ctl(FrameJoin, byte(slot), id[:]...)})
	r.m.SetLegs(len(r.legs))
	r.mu.Unlock()

	r.m.Handshake(metrics.KindClient, metrics.ResultOK)
	r.p.reply(from, replyOK)
	r.send(out)
	r.event(report.Event{RoomID: rm.id, Type: eventJoined, PlayerID: player, At: now})
}

// removeClientLocked frees a slot and tells the host.
func (r *Relay) removeClientLocked(rm *room, slot int, reason byte, now time.Time) []outbound {
	c := rm.slots[slot]
	if c == nil {
		return nil
	}
	rm.slots[slot] = nil
	delete(r.legs, c.addr)
	r.m.SetLegs(len(r.legs))
	r.leftEvent(c, now)
	if rm.host != nil && rm.state != roomClosed {
		return []outbound{{to: rm.host.addr, msg: ctl(FrameLeave, byte(slot), reason)}}
	}
	return nil
}

func (r *Relay) leftEvent(c *leg, now time.Time) {
	first := c.first
	up, down := c.up, c.down
	r.event(report.Event{RoomID: c.room.id, Type: eventLeft, PlayerID: c.playerID, At: now,
		FirstAt: &first, BytesUp: &up, BytesDown: &down})
}

// closeRoomLocked closes a room: every leg is dropped, the id is tombstoned so a late
// claim cannot reopen it, and, when report is set, the Allocator is told why.
func (r *Relay) closeRoomLocked(rm *room, reason string, reportIt bool, now time.Time) {
	if rm.state == roomClosed {
		return
	}
	rm.state = roomClosed
	for i := 1; i <= rm.maxSlots; i++ {
		if c := rm.slots[i]; c != nil {
			r.leftEvent(c, now)
			delete(r.legs, c.addr)
			rm.slots[i] = nil
		}
	}
	if rm.host != nil {
		delete(r.legs, rm.host.addr)
	}
	delete(r.rooms, rm.id)
	r.tombstones[rm.id] = now
	r.m.SetRooms(len(r.rooms))
	r.m.SetLegs(len(r.legs))
	r.m.Closed(reason)
	if reportIt && r.rep != nil {
		r.rep.Ended(rm.id, reason)
	}
	r.p.log.Info("relay room closed", slog.String("room", rm.id), slog.String("reason", reason))
}

// probe answers OTP1 within the per-source and total rates.
func (r *Relay) probe(from netip.AddrPort, pkt []byte) {
	now := r.p.now()
	r.mu.Lock()
	ip := from.Addr()
	b := r.probeIP[ip]
	if b == nil {
		if len(r.probeIP) >= maxProbeSources {
			r.mu.Unlock()
			r.m.Handshake(metrics.KindProbe, metrics.ResultLimited)
			return
		}
		nb := newBucket(float64(r.cfg.ProbePerIP), now)
		nb.tokens = float64(r.cfg.ProbePerIP) // a burst of one second, not two
		b = &nb
		r.probeIP[ip] = b
	}
	ok := b.allow(now, 1) && r.probeAll.allow(now, 1)
	r.mu.Unlock()
	if !ok {
		r.m.Handshake(metrics.KindProbe, metrics.ResultLimited)
		return
	}
	r.m.Handshake(metrics.KindProbe, metrics.ResultOK)
	r.p.reply(from, probeEcho(pkt))
}

// run is the relay's clock: host idle → grace → host_lost, client idle, unattached rooms,
// rooms the Allocator ended, and the bounded maps' expiry.
func (r *Relay) run(ctx context.Context) {
	t := time.NewTicker(relayTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.tick()
		}
	}
}

func (r *Relay) tick() {
	now := r.p.now()
	gen := r.p.dir.Generation()
	r.mu.Lock()
	var out []outbound
	for _, rm := range r.rooms {
		switch rm.state {
		case roomAttached:
			if now.Sub(rm.host.last) >= r.cfg.HostIdle {
				rm.state = roomGrace
				rm.graceSince = now
				r.event(report.Event{RoomID: rm.id, Type: eventHostLost, PlayerID: rm.hostPlayerID, At: now})
				r.p.log.Info("relay host silent; grace started", slog.String("room", rm.id))
			}
		case roomGrace:
			if now.Sub(rm.graceSince) >= r.cfg.Grace {
				r.closeRoomLocked(rm, reasonHostLost, true, now)
				continue
			}
		case roomWaiting:
			if now.Sub(rm.created) >= r.cfg.AttachTimeout {
				r.closeRoomLocked(rm, reasonUnattached, false, now)
				continue
			}
		}
		for i := 1; i <= rm.maxSlots; i++ {
			if c := rm.slots[i]; c != nil && now.Sub(c.last) >= r.cfg.ClientIdle {
				out = append(out, r.removeClientLocked(rm, i, LeaveIdle, now)...)
			}
		}
		// The Allocator ended it if two snapshots taken since the room was created both
		// lack it (one refresh may predate the room's row).
		if gen >= rm.dirGen+2 {
			if _, ok := r.p.dir.Lookup(rm.id); !ok {
				r.closeRoomLocked(rm, reasonGone, false, now)
			}
		}
	}
	for addr, ph := range r.pending {
		if !now.Before(ph.expires) {
			delete(r.pending, addr)
		}
	}
	for id, at := range r.tombstones {
		if now.Sub(at) >= tombstoneTTL {
			delete(r.tombstones, id)
		}
	}
	for ip, b := range r.probeIP {
		if now.UnixNano()-b.last > int64(5*time.Second) {
			delete(r.probeIP, ip)
		}
	}
	r.mu.Unlock()
	r.send(out)
}

// Snapshot is the heartbeat body: every open room, and how many more the relay can take.
func (r *Relay) Snapshot() report.Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := report.Snapshot{MaxRooms: r.cfg.MaxRooms, RoomsFree: max(r.cfg.MaxRooms-len(r.rooms), 0)}
	for _, rm := range r.rooms {
		attached := rm.state == roomAttached
		players := rm.clients()
		if attached {
			players++
		}
		s.Rooms = append(s.Rooms, report.Room{RoomID: rm.id, HostAttached: attached, PlayersConnected: players})
	}
	return s
}

// EndedByAllocator closes rooms the Allocator says it no longer holds.
func (r *Relay) EndedByAllocator(ids []string) {
	now := r.p.now()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		if rm := r.rooms[id]; rm != nil {
			r.closeRoomLocked(rm, reasonGone, false, now)
		}
	}
}

// RoomCount returns the open rooms, for tests and a log line.
func (r *Relay) RoomCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.rooms)
}

// parseUUID turns a canonical UUID string into its 16 bytes (RFC 4122 order).
func parseUUID(s string) ([16]byte, bool) {
	var out [16]byte
	h := strings.ReplaceAll(s, "-", "")
	if len(h) != 32 || len(s) != 36 {
		return out, false
	}
	if _, err := hex.Decode(out[:], []byte(h)); err != nil {
		return out, false
	}
	return out, true
}
