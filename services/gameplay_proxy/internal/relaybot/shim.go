package relaybot

import (
	"errors"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// Impair is a send-side network profile: loss, delay with jitter, duplication. Applied to
// both a host's and its clients' sends it impairs both directions, which is what design 31
// §9 asks for without tc netem, root or Docker.
type Impair struct {
	Loss   float64       // 0..1
	Delay  time.Duration // added to every datagram
	Jitter time.Duration // ± uniformly
	Dup    float64       // 0..1
}

// Conn is one bot socket to the proxy, bound to 127.0.0.1 on an ephemeral port.
type Conn struct {
	proxy *net.UDPAddr

	mu  sync.Mutex
	c   *net.UDPConn
	imp Impair
	rng *rand.Rand

	blackout atomic.Bool
	closed   atomic.Bool
}

// Dial opens a socket to the proxy at addr.
func Dial(addr string, imp Impair) (*Conn, error) {
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, err
	}
	c, err := net.DialUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, ua)
	if err != nil {
		return nil, err
	}
	_ = c.SetReadBuffer(1 << 20)
	return &Conn{proxy: ua, c: c, imp: imp, rng: rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))}, nil
}

// Rebind moves the bot to a new local port, as a host whose NAT mapping changed or whose
// process restarted would. A reader blocked on the old socket returns an error and should
// call Recv again.
func (s *Conn) Rebind() error {
	c, err := net.DialUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, s.proxy)
	if err != nil {
		return err
	}
	s.mu.Lock()
	old := s.c
	s.c = c
	s.mu.Unlock()
	return old.Close()
}

// SetBlackout drops everything this socket sends and receives while on.
func (s *Conn) SetBlackout(on bool) { s.blackout.Store(on) }

// LocalAddr is the socket's current address.
func (s *Conn) LocalAddr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.c.LocalAddr().String()
}

// Send writes one datagram through the impairment.
func (s *Conn) Send(b []byte) {
	if s.blackout.Load() || s.closed.Load() {
		return
	}
	s.mu.Lock()
	c, imp := s.c, s.imp
	lost := imp.Loss > 0 && s.rng.Float64() < imp.Loss
	dup := imp.Dup > 0 && s.rng.Float64() < imp.Dup
	d := imp.Delay
	if imp.Jitter > 0 {
		d += time.Duration(s.rng.Int64N(int64(2*imp.Jitter))) - imp.Jitter
	}
	s.mu.Unlock()
	if lost {
		return
	}
	n := 1
	if dup {
		n = 2
	}
	if d <= 0 {
		for i := 0; i < n; i++ {
			_, _ = c.Write(b)
		}
		return
	}
	cp := append([]byte(nil), b...)
	time.AfterFunc(d, func() {
		for i := 0; i < n; i++ {
			_, _ = c.Write(cp)
		}
	})
}

// SendRaw writes without impairment: handshakes in tests that are not about loss.
func (s *Conn) SendRaw(b []byte) {
	s.mu.Lock()
	c := s.c
	s.mu.Unlock()
	_, _ = c.Write(b)
}

// errRebound is returned by Recv when the socket was replaced under it.
var errRebound = errors.New("socket rebound")

// Recv reads one datagram, waiting at most d. During a blackout reads are discarded.
func (s *Conn) Recv(buf []byte, d time.Duration) (int, error) {
	for {
		s.mu.Lock()
		c := s.c
		s.mu.Unlock()
		_ = c.SetReadDeadline(time.Now().Add(d))
		n, err := c.Read(buf)
		if err != nil {
			s.mu.Lock()
			rebound := s.c != c
			s.mu.Unlock()
			if rebound && !s.closed.Load() {
				return 0, errRebound
			}
			return 0, err
		}
		if s.blackout.Load() {
			continue
		}
		return n, nil
	}
}

// Close closes the socket.
func (s *Conn) Close() {
	s.closed.Store(true)
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.c.Close()
}
