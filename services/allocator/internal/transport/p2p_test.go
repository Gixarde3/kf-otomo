package transport

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestP2PDescriptor pins the p2p_host descriptor of docs/p2p-wire-contract.md §2.
func TestP2PDescriptor(t *testing.T) {
	r := NewRegistry("default", NewUDP("play.example.com", 27000), NewP2PHost("play.example.com", 27000))
	d, err := r.Descriptor(Placement{
		ServerID: "room-0123456789abcdef0123456789abcdef", Transport: P2PHost,
		HostPlayerID: "8a7d6c5b-4e3f-4a2b-9c1d-0e1f2a3b4c5d",
	})
	if err != nil {
		t.Fatalf("Descriptor: %v", err)
	}
	raw, _ := json.Marshal(d)
	want := `{"transport":"p2p_host","region":"default","endpoint":{"address":"play.example.com","port":27000},"room":"room-0123456789abcdef0123456789abcdef","host_player_id":"8a7d6c5b-4e3f-4a2b-9c1d-0e1f2a3b4c5d","proxied":true}`
	if string(raw) != want {
		t.Fatalf("descriptor =\n%s\nwant\n%s", raw, want)
	}
	if _, err := r.Descriptor(Placement{ServerID: "gs-1", Transport: P2PHost, HostPlayerID: "x"}); err == nil {
		t.Error("a non-room server was described as a room")
	}
	if _, err := r.Descriptor(Placement{ServerID: "room-0123456789abcdef0123456789abcdef", Transport: P2PHost}); err == nil {
		t.Error("a room with no host was described")
	}
}

func TestP2PIsNotRegistrable(t *testing.T) {
	err := Validate(P2PHost, nil)
	if err == nil || !strings.Contains(err.Error(), "cannot be registered") {
		t.Fatalf("Validate(p2p_host) = %v", err)
	}
}

func TestIsRoomID(t *testing.T) {
	for id, want := range map[string]bool{
		"room-0123456789abcdef0123456789abcdef":  true,
		"room-0123456789ABCDEF0123456789abcdef":  false,
		"room-sg-1":                              false,
		"room-0123456789abcdef0123456789abcdef0": false,
	} {
		if got := IsRoomID(id); got != want {
			t.Errorf("IsRoomID(%q) = %v", id, got)
		}
	}
}
