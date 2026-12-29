// Latency probes (docs/reference/protocol/latency-probes.md, design/43 §2).
//
// Every proxy answers OTL1 on its public port, relay mode or not, so a client can measure
// its round trip to each region before it queues. The probe carries no ticket and opens
// nothing: the answer is the client's nonce echoed with this proxy's region and id, and
// the only state kept is the rate limits' token buckets. A probe is padded to a fixed
// length longer than any answer, so the proxy can never be used to amplify a spoofed
// source's traffic.

package proxy

import (
	"net/netip"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/metrics"
)

// Magics of the latency probe.
const (
	MagicLatencyProbe = "OTL1"
	MagicLatencyEcho  = "OTL2"
)

// Sizes fixed by the contract.
const (
	// LatencyProbeLen is the exact size of an OTL1 datagram: magic, nonce and zero padding.
	// It is larger than the largest OTL2 (LatencyEchoMaxLen), so an answer is never bigger
	// than the datagram that asked for it.
	LatencyProbeLen = 144
	// LatencyNonceLen is the client's nonce, echoed unchanged.
	LatencyNonceLen = 8
	// LatencyIdentMax is the longest region or proxy id an answer carries: both are
	// 1-63 characters by configuration.
	LatencyIdentMax = 63
	// LatencyEchoMinLen and LatencyEchoMaxLen bound OTL2: magic, nonce, a length-prefixed
	// region and a length-prefixed proxy id.
	LatencyEchoMinLen = 4 + LatencyNonceLen + 1 + 1
	LatencyEchoMaxLen = LatencyEchoMinLen + 2*LatencyIdentMax // 140
)

// latencySourceTTL is how long an idle source's bucket is kept before it may be dropped.
const latencySourceTTL = 5 * time.Second

// maxLatencySources bounds the per-source buckets, so a flood from many addresses costs a
// bounded map rather than memory without limit. A probe from a new source while the map is
// full and nothing in it is stale is dropped as limited.
const maxLatencySources = 4096

// LatencyProbeConfig is what a proxy answers latency probes with, and how often.
type LatencyProbeConfig struct {
	// Region and ProxyID are echoed in every answer: PROXY_REGION ("default" when unset)
	// and PROXY_ID (empty for a proxy that does not register).
	Region  string
	ProxyID string
	// PerIP and Total are answers per second, per source IP and in all, each with a burst
	// of one second's worth. Zero or less disables answering.
	PerIP int
	Total int
}

// latencyProber answers OTL1 within its rate limits. Safe for concurrent use.
type latencyProber struct {
	cfg  LatencyProbeConfig
	tail []byte // the answer after the nonce: region and id, length-prefixed
	m    *metrics.Metrics

	mu    sync.Mutex
	perIP map[netip.Addr]*bucket
	all   bucket
}

func newLatencyProber(cfg LatencyProbeConfig, m *metrics.Metrics, now time.Time) *latencyProber {
	all := newBucket(float64(cfg.Total), now)
	all.tokens = float64(cfg.Total) // a burst of one second, not two
	return &latencyProber{
		cfg:   cfg,
		tail:  latencyTail(cfg.Region, cfg.ProxyID),
		m:     m,
		perIP: make(map[netip.Addr]*bucket),
		all:   all,
	}
}

// latencyTail encodes the region and id half of OTL2, truncating either to LatencyIdentMax
// (configuration already refuses longer ones, so this only guards the encoder).
func latencyTail(region, proxyID string) []byte {
	if len(region) > LatencyIdentMax {
		region = region[:LatencyIdentMax]
	}
	if len(proxyID) > LatencyIdentMax {
		proxyID = proxyID[:LatencyIdentMax]
	}
	out := make([]byte, 0, 2+len(region)+len(proxyID))
	out = append(out, byte(len(region)))
	out = append(out, region...)
	out = append(out, byte(len(proxyID)))
	out = append(out, proxyID...)
	return out
}

// answer reports whether pkt was a latency probe (it then needs no other handling) and,
// within the limits, the answer to send back.
func (lp *latencyProber) answer(from netip.AddrPort, pkt []byte, now time.Time) ([]byte, bool) {
	if !IsLatencyProbe(pkt) {
		return nil, false
	}
	if lp.cfg.PerIP <= 0 || lp.cfg.Total <= 0 {
		return nil, true
	}
	if !lp.allow(from.Addr(), now) {
		lp.m.RecordLatencyProbe(metrics.LatencyProbeLimited)
		return nil, true
	}
	lp.m.RecordLatencyProbe(metrics.ResultOK)
	out := make([]byte, 0, 4+LatencyNonceLen+len(lp.tail))
	out = append(out, MagicLatencyEcho...)
	out = append(out, pkt[4:4+LatencyNonceLen]...)
	out = append(out, lp.tail...)
	return out, true
}

// allow takes one token from the source's bucket and one from the total.
func (lp *latencyProber) allow(ip netip.Addr, now time.Time) bool {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	b := lp.perIP[ip]
	if b == nil {
		if len(lp.perIP) >= maxLatencySources {
			lp.sweepLocked(now)
			if len(lp.perIP) >= maxLatencySources {
				return false
			}
		}
		nb := newBucket(float64(lp.cfg.PerIP), now)
		nb.tokens = float64(lp.cfg.PerIP)
		b = &nb
		lp.perIP[ip] = b
	}
	return b.allow(now, 1) && lp.all.allow(now, 1)
}

// sweepLocked drops the buckets of sources idle for latencySourceTTL. A dropped source
// starts again with a full second's burst, which is all an idle one had anyway.
func (lp *latencyProber) sweepLocked(now time.Time) {
	for ip, b := range lp.perIP {
		if now.UnixNano()-b.last > int64(latencySourceTTL) {
			delete(lp.perIP, ip)
		}
	}
}

// IsLatencyProbe reports whether d is a well-formed OTL1: exactly LatencyProbeLen bytes
// starting with the magic. The padding is not inspected.
func IsLatencyProbe(d []byte) bool {
	return len(d) == LatencyProbeLen && string(d[:4]) == MagicLatencyProbe
}

// EncodeLatencyProbe builds OTL1 for nonce.
func EncodeLatencyProbe(nonce [LatencyNonceLen]byte) []byte {
	out := make([]byte, LatencyProbeLen)
	copy(out, MagicLatencyProbe)
	copy(out[4:], nonce[:])
	return out
}

// LatencyEcho is a decoded OTL2.
type LatencyEcho struct {
	Nonce   [LatencyNonceLen]byte
	Region  string
	ProxyID string
}

// DecodeLatencyEcho reads OTL2. It refuses a datagram whose lengths do not add up to its
// size exactly.
func DecodeLatencyEcho(d []byte) (LatencyEcho, bool) {
	var e LatencyEcho
	if len(d) < LatencyEchoMinLen || len(d) > LatencyEchoMaxLen || string(d[:4]) != MagicLatencyEcho {
		return e, false
	}
	copy(e.Nonce[:], d[4:4+LatencyNonceLen])
	rest := d[4+LatencyNonceLen:]
	rl := int(rest[0])
	if rl > LatencyIdentMax || len(rest) < 1+rl+1 {
		return e, false
	}
	e.Region = string(rest[1 : 1+rl])
	rest = rest[1+rl:]
	il := int(rest[0])
	if il > LatencyIdentMax || len(rest) != 1+il {
		return e, false
	}
	e.ProxyID = string(rest[1:])
	return e, true
}
