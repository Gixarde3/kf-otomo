package link

import (
	"strings"
	"testing"
)

func TestPublicOnly(t *testing.T) {
	ok := `{"keys":[{"kty":"OKP","crv":"Ed25519","kid":"k","x":"AAAA"}]}`
	if err := PublicOnly([]byte(ok)); err != nil {
		t.Fatalf("public set refused: %v", err)
	}
	for _, bad := range []string{
		`{"keys":[]}`, `not json`,
		`{"keys":[{"kty":"OKP","x":"AAAA","d":"BBBB"}]}`,
		`{"keys":[{"kty":"RSA","n":"AAAA","e":"AQAB","p":"x"}]}`,
		`{"keys":[{"kty":"oct","k":"c2VjcmV0"}]}`,
	} {
		if err := PublicOnly([]byte(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestValidHeartbeat(t *testing.T) {
	good := Heartbeat{Version: "v1.4.0", Health: "ok", Services: []ServiceStatus{{Name: "allocator", Version: "4f2a9c1", Healthy: true}}, Capacity: map[string]int64{"servers_ready": 3}}
	if err := validHeartbeat(good); err != nil {
		t.Fatal(err)
	}
	bad := []Heartbeat{
		{Health: "fine"},
		{Health: "ok", Version: "<script>"},
		{Health: "ok", Services: []ServiceStatus{{Name: ""}}},
		{Health: "ok", Services: []ServiceStatus{{Name: "a", Detail: strings.Repeat("x", 201)}}},
		{Health: "ok", Capacity: map[string]int64{"Bad Key": 1}},
		{Health: "ok", Capacity: map[string]int64{"ready": -1}},
		{Health: "ok", Services: make([]ServiceStatus, maxServices+1)},
	}
	for i, hb := range bad {
		if err := validHeartbeat(hb); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}
}
