// The relay's datagrams (docs/p2p-wire-contract.md §4-§5, design 31 §3.2-§3.3).
//
// Every encoder and decoder of the host handshake, the probe and the host-leg framing is
// here, exported, so the proxy, its tests and the Go bots in cmd/relaybot share one
// definition of the bytes. All integers are big-endian.

package proxy

import (
	"crypto/ed25519"
	"encoding/binary"
)

// Magics of the relay datagrams.
const (
	MagicHostHello = "OTH1"
	MagicChallenge = "OTCH"
	MagicProof     = "OTHP"
	MagicHostOK    = "OTHK"
	MagicProbe     = "OTP1"
	MagicProbeEcho = "OTP2"
)

// Sizes fixed by the contract.
const (
	NonceLen       = 16
	HostKeyLen     = ed25519.PublicKeySize // 32
	SigLen         = ed25519.SignatureSize // 64
	ProofLen       = 4 + NonceLen + SigLen // 84
	HostOKLen      = 4 + 8 + 1             // 13
	ChallengeLen   = 4 + NonceLen          // 20
	ProbeLen       = 64
	ProbeNonceLen  = 8
	ProbeEchoLen   = 4 + ProbeNonceLen // 12
	HostHeaderIn   = 10                // host → proxy: type, slot, leg_token
	HostHeaderOut  = 2                 // proxy → host: type, slot
	MaxClientBytes = 1400              // largest client datagram relayed
)

// Frame types on the host leg.
const (
	FrameData      byte = 0
	FrameJoin      byte = 1
	FrameLeave     byte = 2
	FrameKeepalive byte = 3
	FrameKick      byte = 4
	FrameEnd       byte = 5
)

// LEAVE reasons.
const (
	LeaveIdle     byte = 1
	LeaveKicked   byte = 2
	LeaveReplaced byte = 3
	LeaveClosing  byte = 4
)

// END reasons.
const (
	EndOK    byte = 0
	EndQuit  byte = 1
	EndError byte = 2
)

// New refusal reasons (the others are in handshake.go).
const (
	ReasonHostNotReady byte = 5
	ReasonRoomFull     byte = 6
)

// EncodeHostHello builds OTH1: magic, u16 claim length, claim, 32-byte public key.
func EncodeHostHello(claim string, pub ed25519.PublicKey) ([]byte, bool) {
	if len(claim) > maxTicketLen || len(pub) != HostKeyLen {
		return nil, false
	}
	out := make([]byte, 6+len(claim)+HostKeyLen)
	copy(out, MagicHostHello)
	binary.BigEndian.PutUint16(out[4:6], uint16(len(claim)))
	copy(out[6:], claim)
	copy(out[6+len(claim):], pub)
	return out, true
}

// DecodeHostHello splits OTH1 into the claim and the key; exact length or nothing.
func DecodeHostHello(d []byte) (string, ed25519.PublicKey, bool) {
	if len(d) < 6+HostKeyLen || string(d[:4]) != MagicHostHello {
		return "", nil, false
	}
	n := int(binary.BigEndian.Uint16(d[4:6]))
	if len(d) != 6+n+HostKeyLen {
		return "", nil, false
	}
	return string(d[6 : 6+n]), ed25519.PublicKey(append([]byte(nil), d[6+n:]...)), true
}

// EncodeChallenge builds OTCH.
func EncodeChallenge(nonce [NonceLen]byte) []byte {
	out := make([]byte, ChallengeLen)
	copy(out, MagicChallenge)
	copy(out[4:], nonce[:])
	return out
}

// DecodeChallenge reads OTCH.
func DecodeChallenge(d []byte) ([NonceLen]byte, bool) {
	var n [NonceLen]byte
	if len(d) != ChallengeLen || string(d[:4]) != MagicChallenge {
		return n, false
	}
	copy(n[:], d[4:])
	return n, true
}

// ProofMessage is what the host signs: "OTHP" ‖ nonce ‖ ASCII(room).
func ProofMessage(nonce [NonceLen]byte, room string) []byte {
	msg := make([]byte, 0, 4+NonceLen+len(room))
	msg = append(msg, MagicProof...)
	msg = append(msg, nonce[:]...)
	return append(msg, room...)
}

// EncodeProof builds OTHP by signing the proof message with priv.
func EncodeProof(priv ed25519.PrivateKey, nonce [NonceLen]byte, room string) []byte {
	out := make([]byte, ProofLen)
	copy(out, MagicProof)
	copy(out[4:], nonce[:])
	copy(out[4+NonceLen:], ed25519.Sign(priv, ProofMessage(nonce, room)))
	return out
}

// DecodeProof reads OTHP.
func DecodeProof(d []byte) ([NonceLen]byte, []byte, bool) {
	var n [NonceLen]byte
	if len(d) != ProofLen || string(d[:4]) != MagicProof {
		return n, nil, false
	}
	copy(n[:], d[4:])
	return n, d[4+NonceLen:], true
}

// EncodeHostOK builds OTHK.
func EncodeHostOK(token uint64, maxSlots int) []byte {
	out := make([]byte, HostOKLen)
	copy(out, MagicHostOK)
	binary.BigEndian.PutUint64(out[4:12], token)
	out[12] = byte(maxSlots)
	return out
}

// DecodeHostOK reads OTHK.
func DecodeHostOK(d []byte) (uint64, int, bool) {
	if len(d) != HostOKLen || string(d[:4]) != MagicHostOK {
		return 0, 0, false
	}
	return binary.BigEndian.Uint64(d[4:12]), int(d[12]), true
}

// EncodeProbe builds a 64-byte OTP1.
func EncodeProbe(nonce [ProbeNonceLen]byte) []byte {
	out := make([]byte, ProbeLen)
	copy(out, MagicProbe)
	copy(out[4:], nonce[:])
	return out
}

// isProbe reports whether d is exactly one OTP1.
func isProbe(d []byte) bool { return len(d) == ProbeLen && string(d[:4]) == MagicProbe }

// probeEcho builds OTP2 for a probe.
func probeEcho(d []byte) []byte {
	out := make([]byte, ProbeEchoLen)
	copy(out, MagicProbeEcho)
	copy(out[4:], d[4:4+ProbeNonceLen])
	return out
}

// DecodeProbeEcho reads OTP2.
func DecodeProbeEcho(d []byte) ([ProbeNonceLen]byte, bool) {
	var n [ProbeNonceLen]byte
	if len(d) != ProbeEchoLen || string(d[:4]) != MagicProbeEcho {
		return n, false
	}
	copy(n[:], d[4:])
	return n, true
}

// EncodeHostFrame builds a host → proxy frame into dst (which must have room for the
// 10-byte header plus payload) and returns it.
func EncodeHostFrame(dst []byte, typ, slot byte, token uint64, payload []byte) []byte {
	dst = append(dst[:0], typ, slot)
	dst = binary.BigEndian.AppendUint64(dst, token)
	return append(dst, payload...)
}

// DecodeHostFrame splits a host → proxy frame. ok is false for a frame shorter than its
// header.
func DecodeHostFrame(d []byte) (typ, slot byte, token uint64, payload []byte, ok bool) {
	if len(d) < HostHeaderIn {
		return 0, 0, 0, nil, false
	}
	return d[0], d[1], binary.BigEndian.Uint64(d[2:10]), d[HostHeaderIn:], true
}

// DecodeProxyFrame splits a proxy → host frame.
func DecodeProxyFrame(d []byte) (typ, slot byte, payload []byte, ok bool) {
	if len(d) < HostHeaderOut {
		return 0, 0, nil, false
	}
	return d[0], d[1], d[HostHeaderOut:], true
}
