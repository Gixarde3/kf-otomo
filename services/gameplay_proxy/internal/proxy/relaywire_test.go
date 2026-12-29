package proxy

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"testing"
	"time"
)

// TestHostHelloRoundTrip pins OTH1 and refuses every malformed length.
func TestHostHelloRoundTrip(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	d, ok := EncodeHostHello("a.b.c", pub)
	if !ok || string(d[:4]) != "OTH1" || len(d) != 6+5+32 {
		t.Fatalf("OTH1 = %q", d)
	}
	claim, key, ok := DecodeHostHello(d)
	if !ok || claim != "a.b.c" || !bytes.Equal(key, pub) {
		t.Fatalf("decode = %q %x %v", claim, key, ok)
	}
	for _, bad := range [][]byte{d[:len(d)-1], append(append([]byte(nil), d...), 0), []byte("OTH1")} {
		if _, _, ok := DecodeHostHello(bad); ok {
			t.Errorf("accepted %d bytes", len(bad))
		}
	}
	if _, ok := EncodeHostHello("x", pub[:31]); ok {
		t.Error("encoded a short key")
	}
}

// TestProofBindsNonceAndRoom: a proof for one room or nonce does not verify for another.
func TestProofBindsNonceAndRoom(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	var n1, n2 [NonceLen]byte
	n2[0] = 1
	d := EncodeProof(priv, n1, "room-a")
	nonce, sig, ok := DecodeProof(d)
	if !ok || nonce != n1 || len(d) != ProofLen {
		t.Fatal("decode proof")
	}
	if !ed25519.Verify(pub, ProofMessage(n1, "room-a"), sig) {
		t.Fatal("valid proof did not verify")
	}
	if ed25519.Verify(pub, ProofMessage(n2, "room-a"), sig) || ed25519.Verify(pub, ProofMessage(n1, "room-b"), sig) {
		t.Fatal("proof verified for another nonce or room")
	}
}

// TestNoReplyAmplifies is design 31 §3.2's rule: no reply is larger than its request.
func TestNoReplyAmplifies(t *testing.T) {
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	hello, _ := EncodeHostHello("", pub) // the smallest possible OTH1
	var n [NonceLen]byte
	pairs := []struct {
		name       string
		req, reply int
	}{
		{"OTH1 -> OTCH", len(hello), ChallengeLen},
		{"OTH1 -> OTNO", len(hello), 5},
		{"OTHP -> OTHK", len(EncodeProof(priv, n, "r")), HostOKLen},
		{"OTP1 -> OTP2", ProbeLen, ProbeEchoLen},
		{"KEEPALIVE -> KEEPALIVE", HostHeaderIn, HostHeaderOut},
		{"END -> END ack", HostHeaderIn + 1, HostHeaderOut},
	}
	for _, p := range pairs {
		if p.reply > p.req {
			t.Errorf("%s: reply %d > request %d", p.name, p.reply, p.req)
		}
	}
	var pn [ProbeNonceLen]byte
	if echo := probeEcho(EncodeProbe(pn)); len(echo) != ProbeEchoLen {
		t.Errorf("OTP2 is %d bytes", len(echo))
	}
}

func TestHostFrameRoundTrip(t *testing.T) {
	f := EncodeHostFrame(nil, FrameData, 3, 0x0102030405060708, []byte("hi"))
	if len(f) != HostHeaderIn+2 {
		t.Fatalf("frame len %d", len(f))
	}
	typ, slot, tok, body, ok := DecodeHostFrame(f)
	if !ok || typ != FrameData || slot != 3 || tok != 0x0102030405060708 || string(body) != "hi" {
		t.Fatalf("decode = %d %d %x %q", typ, slot, tok, body)
	}
	if _, _, _, _, ok := DecodeHostFrame(f[:9]); ok {
		t.Fatal("a 9-byte frame decoded")
	}
	tok2, slots, ok := DecodeHostOK(EncodeHostOK(42, 7))
	if !ok || tok2 != 42 || slots != 7 {
		t.Fatal("OTHK round trip")
	}
}

func TestBucket(t *testing.T) {
	now := time.Unix(0, 0)
	b := newBucket(10, now)
	got := 0
	for i := 0; i < 100; i++ {
		if b.allow(now, 1) {
			got++
		}
	}
	if got != 20 {
		t.Fatalf("burst = %d, want 2x rate", got)
	}
	if !b.allow(now.Add(100*time.Millisecond), 1) || b.allow(now.Add(100*time.Millisecond), 1) {
		t.Fatal("refill is not 10/s")
	}
}

func TestParseUUID(t *testing.T) {
	id, ok := parseUUID("00112233-4455-6677-8899-aabbccddeeff")
	if !ok || id[0] != 0x00 || id[15] != 0xff {
		t.Fatalf("parse = %x %v", id, ok)
	}
	if _, ok := parseUUID("00112233445566778899aabbccddeeff"); ok {
		t.Fatal("accepted an undashed id")
	}
}
