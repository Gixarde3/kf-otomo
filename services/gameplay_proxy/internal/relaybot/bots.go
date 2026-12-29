package relaybot

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/proxy"
)

// Bot payload: "RB" | room tag u64 | kind u8 | seq u32 | sent unix-nanos i64 | player [16] | pad.
const (
	payloadHeader = 2 + 8 + 1 + 4 + 8 + 16 // 39
	kindInput     = 1
	kindSnapshot  = 2
)

// Stats are counters shared by every bot of a run. All fields are safe for concurrent use.
type Stats struct {
	SentToHost, RecvByHost     atomic.Int64
	SentToClient, RecvByClient atomic.Int64
	Leaks                      atomic.Int64 // a datagram that arrived in the wrong room or slot
	Malformed                  atomic.Int64

	mu       sync.Mutex
	toHost   []time.Duration
	toClient []time.Duration
	// measuring gates sampling, so a warm-up is not in the percentiles.
	measuring atomic.Bool
}

const maxSamples = 400_000

// Measure turns latency sampling and loss counting on or off.
func (s *Stats) Measure(on bool) { s.measuring.Store(on) }

func (s *Stats) sample(dst *[]time.Duration, d time.Duration) {
	s.mu.Lock()
	if len(*dst) < maxSamples {
		*dst = append(*dst, d)
	}
	s.mu.Unlock()
}

// Percentiles returns p50 and p99 of one direction's one-way latency.
func (s *Stats) Percentiles(toHost bool) (p50, p99 time.Duration, n int) {
	s.mu.Lock()
	src := s.toClient
	if toHost {
		src = s.toHost
	}
	v := slices.Clone(src)
	s.mu.Unlock()
	if len(v) == 0 {
		return 0, 0, 0
	}
	slices.Sort(v)
	return v[len(v)*50/100], v[min(len(v)*99/100, len(v)-1)], len(v)
}

// RoomTag is the 8-byte tag a room's bots stamp on every payload.
func RoomTag(roomID string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(roomID))
	return h.Sum64()
}

func uuidBytes(id string) [16]byte {
	var out [16]byte
	j := 0
	for i := 0; i < len(id) && j < 32; i++ {
		c := id[i]
		var v byte
		switch {
		case c >= '0' && c <= '9':
			v = c - '0'
		case c >= 'a' && c <= 'f':
			v = c - 'a' + 10
		default:
			continue
		}
		if j%2 == 0 {
			out[j/2] = v << 4
		} else {
			out[j/2] |= v
		}
		j++
	}
	return out
}

func encodePayload(dst []byte, tag uint64, kind byte, seq uint32, player [16]byte, size int) []byte {
	dst = append(dst[:0], 'R', 'B')
	dst = binary.BigEndian.AppendUint64(dst, tag)
	dst = append(dst, kind)
	dst = binary.BigEndian.AppendUint32(dst, seq)
	dst = binary.BigEndian.AppendUint64(dst, uint64(clockNanos()))
	dst = append(dst, player[:]...)
	for len(dst) < size {
		dst = append(dst, 0)
	}
	return dst
}

type payload struct {
	tag    uint64
	kind   byte
	seq    uint32
	sent   time.Duration // clockNanos at send; every bot of a run shares the clock
	player [16]byte
}

func decodePayload(b []byte) (payload, bool) {
	if len(b) < payloadHeader || b[0] != 'R' || b[1] != 'B' {
		return payload{}, false
	}
	var p payload
	p.tag = binary.BigEndian.Uint64(b[2:10])
	p.kind = b[10]
	p.seq = binary.BigEndian.Uint32(b[11:15])
	p.sent = time.Duration(binary.BigEndian.Uint64(b[15:23]))
	copy(p.player[:], b[23:39])
	return p, true
}

// Options shape a bot's traffic.
type Options struct {
	Hz     int // datagrams per second per stream (default 30)
	Size   int // payload bytes (default 200)
	Impair Impair
}

func (o Options) withDefaults() Options {
	if o.Hz <= 0 {
		o.Hz = 30
	}
	if o.Size < payloadHeader {
		o.Size = 200
	}
	return o
}

// ErrRefused carries an OTNO reason.
type ErrRefused struct{ Reason byte }

func (e *ErrRefused) Error() string { return fmt.Sprintf("refused: OTNO %d", e.Reason) }

// Host is a headless host bot.
type Host struct {
	Room  Room
	Conn  *Conn
	Stats *Stats
	opts  Options
	pub   ed25519.PublicKey
	priv  ed25519.PrivateKey
	tag   uint64

	mu        sync.Mutex
	token     uint64
	maxSlots  int
	slots     map[byte][16]byte
	joins     int
	leaves    []byte
	endAcked  bool
	lastProxy time.Time
	seq       uint32

	// Once Run has started, the receive loop owns the socket and hands handshake answers
	// to a re-Attach (a resume) through hs.
	running atomic.Bool
	hs      chan []byte
}

// NewHost makes a host bot with a fresh key pair; Attach runs the handshake.
func NewHost(proxyAddr string, rm Room, stats *Stats, o Options) (*Host, error) {
	o = o.withDefaults()
	c, err := Dial(proxyAddr, o.Impair)
	if err != nil {
		return nil, err
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &Host{Room: rm, Conn: c, Stats: stats, opts: o, pub: pub, priv: priv, tag: RoomTag(rm.ID), slots: map[byte][16]byte{}, hs: make(chan []byte, 8)}, nil
}

// PublicKey is the host's key, to mint its claim against.
func (h *Host) PublicKey() ed25519.PublicKey { return h.pub }

// Attach runs OTH1/OTCH/OTHP/OTHK with claim, retrying every 500 ms, within timeout.
func (h *Host) Attach(claim string, timeout time.Duration) error {
	hello, ok := proxy.EncodeHostHello(claim, h.pub)
	if !ok {
		return errors.New("claim too long")
	}
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 2048)
	var nonce [proxy.NonceLen]byte
	haveNonce := false
	for time.Now().Before(deadline) {
		if !haveNonce {
			h.Conn.Send(hello)
		} else {
			h.Conn.Send(proxy.EncodeProof(h.priv, nonce, h.Room.ID))
		}
		until := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(until) {
			d, err := h.next(buf, time.Until(until))
			if err != nil {
				break
			}
			n := len(d)
			if n == 5 && string(d[:4]) == "OTNO" {
				return &ErrRefused{Reason: d[4]}
			}
			if !haveNonce {
				if nn, ok := proxy.DecodeChallenge(d); ok {
					nonce, haveNonce = nn, true
					break
				}
				continue
			}
			if tok, slots, ok := proxy.DecodeHostOK(d); ok {
				h.mu.Lock()
				h.token, h.maxSlots, h.lastProxy = tok, slots, time.Now()
				h.mu.Unlock()
				return nil
			}
		}
	}
	return errors.New("host handshake timed out")
}

// Run sends snapshots to every joined slot at Hz and keepalives every 2 s, and serves the
// host leg, until ctx is done.
func (h *Host) Run(ctx context.Context) {
	h.running.Store(true)
	go h.recvLoop(ctx)
	tick := time.NewTicker(time.Second / time.Duration(h.opts.Hz))
	defer tick.Stop()
	ka := time.NewTicker(2 * time.Second)
	defer ka.Stop()
	var frame, pl []byte
	for {
		select {
		case <-ctx.Done():
			return
		case <-ka.C:
			h.mu.Lock()
			tok := h.token
			h.mu.Unlock()
			h.Conn.Send(proxy.EncodeHostFrame(frame, proxy.FrameKeepalive, 0, tok, nil))
		case <-tick.C:
			h.mu.Lock()
			tok := h.token
			h.seq++
			seq := h.seq
			targets := make([]struct {
				slot   byte
				player [16]byte
			}, 0, len(h.slots))
			for s, p := range h.slots {
				targets = append(targets, struct {
					slot   byte
					player [16]byte
				}{s, p})
			}
			h.mu.Unlock()
			for _, t := range targets {
				pl = encodePayload(pl, h.tag, kindSnapshot, seq, t.player, h.opts.Size)
				frame = proxy.EncodeHostFrame(frame, proxy.FrameData, t.slot, tok, pl)
				h.Conn.Send(frame)
				if h.Stats.measuring.Load() {
					h.Stats.SentToClient.Add(1)
				}
			}
		}
	}
}

func (h *Host) recvLoop(ctx context.Context) {
	buf := make([]byte, 65536)
	for ctx.Err() == nil {
		n, err := h.Conn.Recv(buf, 200*time.Millisecond)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() || errors.Is(err, errRebound) {
				continue
			}
			return
		}
		if n >= 4 && (string(buf[:4]) == proxy.MagicChallenge || string(buf[:4]) == proxy.MagicHostOK || string(buf[:4]) == "OTNO") {
			select {
			case h.hs <- append([]byte(nil), buf[:n]...):
			default:
			}
			continue
		}
		typ, slot, body, ok := proxy.DecodeProxyFrame(buf[:n])
		if !ok {
			continue
		}
		h.mu.Lock()
		h.lastProxy = time.Now()
		switch typ {
		case proxy.FrameJoin:
			if len(body) == 16 {
				var id [16]byte
				copy(id[:], body)
				h.slots[slot] = id
				h.joins++
			}
		case proxy.FrameLeave:
			delete(h.slots, slot)
			if len(body) > 0 {
				h.leaves = append(h.leaves, body[0])
			}
		case proxy.FrameEnd:
			h.endAcked = true
		case proxy.FrameData:
			want, joined := h.slots[slot]
			h.mu.Unlock()
			p, ok := decodePayload(body)
			switch {
			case !ok:
				h.Stats.Malformed.Add(1)
			case p.tag != h.tag || !joined || p.player != want:
				h.Stats.Leaks.Add(1)
			case h.Stats.measuring.Load():
				h.Stats.RecvByHost.Add(1)
				h.Stats.sample(&h.Stats.toHost, time.Duration(clockNanos())-p.sent)
			}
			continue
		}
		h.mu.Unlock()
	}
}

// Joined returns how many clients are in slots now, and how many JOINs arrived in all.
func (h *Host) Joined() (live, total int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.slots), h.joins
}

// Leaves returns the LEAVE reasons received.
func (h *Host) Leaves() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]byte(nil), h.leaves...)
}

// Kick asks the proxy to drop slot.
func (h *Host) Kick(slot byte) {
	h.mu.Lock()
	tok := h.token
	h.mu.Unlock()
	h.Conn.Send(proxy.EncodeHostFrame(nil, proxy.FrameKick, slot, tok, nil))
}

// SendRawFrame sends an arbitrary host frame (forgery tests).
func (h *Host) SendRawFrame(typ, slot byte, token uint64, body []byte) {
	h.Conn.SendRaw(proxy.EncodeHostFrame(nil, typ, slot, token, body))
}

// Token returns the leg token.
func (h *Host) Token() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.token
}

// End sends END(reason) until acknowledged (5 tries, 200 ms apart).
func (h *Host) End(reason byte) bool {
	for i := 0; i < 5; i++ {
		h.mu.Lock()
		tok, acked := h.token, h.endAcked
		h.mu.Unlock()
		if acked {
			return true
		}
		h.Conn.Send(proxy.EncodeHostFrame(nil, proxy.FrameEnd, 0, tok, []byte{reason}))
		time.Sleep(200 * time.Millisecond)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.endAcked
}

// Client is a headless client bot.
type Client struct {
	Room     Room
	PlayerID string
	Conn     *Conn
	Stats    *Stats
	opts     Options
	tag      uint64
	player   [16]byte
	seq      uint32
	received atomic.Int64
}

// NewClient makes a client bot.
func NewClient(proxyAddr string, rm Room, player string, stats *Stats, o Options) (*Client, error) {
	o = o.withDefaults()
	c, err := Dial(proxyAddr, o.Impair)
	if err != nil {
		return nil, err
	}
	return &Client{Room: rm, PlayerID: player, Conn: c, Stats: stats, opts: o, tag: RoomTag(rm.ID), player: uuidBytes(player)}, nil
}

// Join sends OTJ1 every 500 ms until OTOK, retrying through OTNO 5 for up to timeout.
func (c *Client) Join(claim string, timeout time.Duration) error {
	hs, _ := proxy.EncodeHandshake(claim)
	buf := make([]byte, 2048)
	deadline := time.Now().Add(timeout)
	var last error = errors.New("client handshake timed out")
	for time.Now().Before(deadline) {
		c.Conn.Send(hs)
		until := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(until) {
			n, err := c.Conn.Recv(buf, time.Until(until))
			if err != nil {
				break
			}
			switch {
			case n == 4 && string(buf[:4]) == "OTOK":
				return nil
			case n == 5 && string(buf[:4]) == "OTNO":
				if buf[4] != proxy.ReasonHostNotReady {
					return &ErrRefused{Reason: buf[4]}
				}
				last = &ErrRefused{Reason: buf[4]}
				time.Sleep(time.Until(until))
			}
		}
	}
	return last
}

// Run sends inputs at Hz and receives snapshots until ctx is done.
func (c *Client) Run(ctx context.Context) {
	go c.recvLoop(ctx)
	tick := time.NewTicker(time.Second / time.Duration(c.opts.Hz))
	defer tick.Stop()
	var pl []byte
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			c.seq++
			pl = encodePayload(pl, c.tag, kindInput, c.seq, c.player, c.opts.Size)
			c.Conn.Send(pl)
			if c.Stats.measuring.Load() {
				c.Stats.SentToHost.Add(1)
			}
		}
	}
}

func (c *Client) recvLoop(ctx context.Context) {
	buf := make([]byte, 65536)
	for ctx.Err() == nil {
		n, err := c.Conn.Recv(buf, 200*time.Millisecond)
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() || errors.Is(err, errRebound) {
				continue
			}
			return
		}
		if n == 4 && string(buf[:4]) == "OTOK" {
			continue
		}
		p, ok := decodePayload(buf[:n])
		switch {
		case !ok:
			c.Stats.Malformed.Add(1)
		case p.tag != c.tag || p.player != c.player:
			c.Stats.Leaks.Add(1)
		default:
			c.received.Add(1)
			if c.Stats.measuring.Load() {
				c.Stats.RecvByClient.Add(1)
				c.Stats.sample(&c.Stats.toClient, time.Duration(clockNanos())-p.sent)
			}
		}
	}
}

// Received is how many valid snapshots this client got.
func (c *Client) Received() int64 { return c.received.Load() }

// SendRaw sends one raw datagram from the client's socket.
func (c *Client) SendRaw(b []byte) { c.Conn.SendRaw(b) }

// next returns the next datagram for the handshake: from the socket before Run, from the
// receive loop after it.
func (h *Host) next(buf []byte, d time.Duration) ([]byte, error) {
	if !h.running.Load() {
		n, err := h.Conn.Recv(buf, d)
		if err != nil {
			return nil, err
		}
		return buf[:n], nil
	}
	select {
	case b := <-h.hs:
		return b, nil
	case <-time.After(d):
		return nil, errors.New("timeout")
	}
}

// LastProxy is when the host last heard from the proxy.
func (h *Host) LastProxy() time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastProxy
}
