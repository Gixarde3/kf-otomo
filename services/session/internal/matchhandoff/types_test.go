package matchhandoff

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 10, 27, 10, 0, 0, 0, time.UTC)

func cred(v string) Credential {
	return Credential{Kind: CredentialPlacementClaim, Value: v, ExpiresAt: t0.Add(time.Minute)}
}

func goodRequest() PlaceRequest {
	return PlaceRequest{
		MatchID: "m-1",
		Members: []Member{
			{PlayerID: "a", Credential: cred("ca")},
			{PlayerID: "b", Credential: cred("cb"), Loadout: &LoadoutSnapshot{SchemaVersion: 1, Revision: 2, Document: json.RawMessage(`{"x":1}`)}},
		},
	}
}

func TestPlaceRequestValidate(t *testing.T) {
	if err := goodRequest().Validate(); err != nil {
		t.Fatalf("a good request was refused: %v", err)
	}
	cases := map[string]func(*PlaceRequest){
		"no match id":          func(r *PlaceRequest) { r.MatchID = "" },
		"no members":           func(r *PlaceRequest) { r.Members = nil },
		"too many members":     func(r *PlaceRequest) { r.Members = make([]Member, MaxMembers+1) },
		"member without id":    func(r *PlaceRequest) { r.Members[0].PlayerID = "" },
		"player listed twice":  func(r *PlaceRequest) { r.Members[1].PlayerID = "a" },
		"no credential kind":   func(r *PlaceRequest) { r.Members[0].Credential.Kind = "" },
		"no credential value":  func(r *PlaceRequest) { r.Members[0].Credential.Value = "" },
		"no credential expiry": func(r *PlaceRequest) { r.Members[0].Credential.ExpiresAt = time.Time{} },
		"loadout revision 0":   func(r *PlaceRequest) { r.Members[1].Loadout.Revision = 0 },
		"loadout version 0":    func(r *PlaceRequest) { r.Members[1].Loadout.SchemaVersion = 0 },
		"loadout not object":   func(r *PlaceRequest) { r.Members[1].Loadout.Document = json.RawMessage(`[1]`) },
		"loadout too big": func(r *PlaceRequest) {
			r.Members[1].Loadout.Document = json.RawMessage(`{"x":"` + strings.Repeat("a", MaxLoadoutBytes) + `"}`)
		},
	}
	for name, mutate := range cases {
		r := goodRequest()
		mutate(&r)
		if got := CodeOf(r.Validate()); got != CodeInvalidRequest {
			t.Errorf("%s: code %q, want invalid_request", name, got)
		}
	}
}

func goodPlacement() Placement {
	return Placement{
		MatchID: "m-1", Transport: "enet-direct", Region: "sg",
		Endpoint: json.RawMessage(`{"host":"h","port":1}`), Meta: json.RawMessage(`{}`),
		ExpiresAt: t0.Add(time.Minute),
	}
}

func TestPlacementValidate(t *testing.T) {
	if err := goodPlacement().Validate(); err != nil {
		t.Fatalf("a good placement was refused: %v", err)
	}
	noMeta := goodPlacement()
	noMeta.Meta = nil
	if err := noMeta.Validate(); err != nil {
		t.Errorf("a placement with no meta was refused: %v", err)
	}
	cases := map[string]func(*Placement){
		"no match id":          func(p *Placement) { p.MatchID = "" },
		"no transport":         func(p *Placement) { p.Transport = "" },
		"upper-case transport": func(p *Placement) { p.Transport = "ENet" },
		"endpoint missing":     func(p *Placement) { p.Endpoint = nil },
		"endpoint a string":    func(p *Placement) { p.Endpoint = json.RawMessage(`"h:1"`) },
		"endpoint null":        func(p *Placement) { p.Endpoint = json.RawMessage(`null`) },
		"meta an array":        func(p *Placement) { p.Meta = json.RawMessage(`[]`) },
		"endpoint too big": func(p *Placement) {
			p.Endpoint = json.RawMessage(`{"x":"` + strings.Repeat("a", MaxOpaqueBytes) + `"}`)
		},
		"no expiry": func(p *Placement) { p.ExpiresAt = time.Time{} },
	}
	for name, mutate := range cases {
		p := goodPlacement()
		mutate(&p)
		if got := CodeOf(p.Validate()); got != CodeInvalidRequest {
			t.Errorf("%s: code %q, want invalid_request", name, got)
		}
	}
}

// The descriptor carries the endpoint and meta through byte for byte: Session never
// rewrites what it does not read.
func TestDescriptorForCarriesTheOpaqueParts(t *testing.T) {
	p := goodPlacement()
	d := p.DescriptorFor(cred("mine"))
	if string(d.Endpoint) != string(p.Endpoint) || string(d.Meta) != string(p.Meta) {
		t.Error("the descriptor changed endpoint or meta")
	}
	if d.Transport != p.Transport || d.Region != p.Region || d.Credential.Value != "mine" {
		t.Errorf("descriptor = %+v", d)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var back map[string]json.RawMessage
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"transport", "endpoint", "credential"} {
		if _, ok := back[k]; !ok {
			t.Errorf("the wire form lacks %q", k)
		}
	}
}
