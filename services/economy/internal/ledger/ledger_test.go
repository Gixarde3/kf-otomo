package ledger

import (
	"errors"
	"testing"

	"uuid"
)

var player = uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789ab")
var match = uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789cd")

func validGrant() GrantRequest {
	return GrantRequest{PlayerID: player, Key: "grant-1", Op: OpGrant, Reason: "test", Class: "match.default"}
}

func TestGrantRequestValidate(t *testing.T) {
	if err := validGrant().Validate(); err != nil {
		t.Fatalf("a plain grant was refused: %v", err)
	}
	loot := validGrant()
	loot.Op, loot.MatchID = OpLoot, match
	if err := loot.Validate(); err != nil {
		t.Fatalf("a match reward was refused: %v", err)
	}

	cases := map[string]func(GrantRequest) GrantRequest{
		"no player":          func(r GrantRequest) GrantRequest { r.PlayerID = uuid.Nil(); return r },
		"no key":             func(r GrantRequest) GrantRequest { r.Key = ""; return r },
		"key with a newline": func(r GrantRequest) GrantRequest { r.Key = "a\nb"; return r },
		"key too long":       func(r GrantRequest) GrantRequest { r.Key = string(make([]byte, MaxKeyLength+1)); return r },
		"unknown op":         func(r GrantRequest) GrantRequest { r.Op = "refund"; return r },
		"no class":           func(r GrantRequest) GrantRequest { r.Class = ""; return r },
		"no reason":          func(r GrantRequest) GrantRequest { r.Reason = ""; return r },
		"long reason":        func(r GrantRequest) GrantRequest { r.Reason = string(make([]byte, 201)); return r },
		"long ref":           func(r GrantRequest) GrantRequest { r.Ref = string(make([]byte, MaxKeyLength+1)); return r },
		"loot without match": func(r GrantRequest) GrantRequest { r.Op = OpLoot; return r },
		"grant with a match": func(r GrantRequest) GrantRequest { r.MatchID = match; return r },
	}
	for name, mutate := range cases {
		err := mutate(validGrant()).Validate()
		if !errors.Is(err, ErrInvalidRequest) {
			t.Errorf("%s: err = %v, want ErrInvalidRequest", name, err)
		}
	}
}

func TestSpendRequestValidate(t *testing.T) {
	known := func(c string) bool { return c == "coin" }
	valid := SpendRequest{PlayerID: player, Key: "spend-1", Reason: "buy", Costs: []Cost{{Currency: "coin", Amount: 10}}}
	if err := valid.Validate(known); err != nil {
		t.Fatalf("a plain spend was refused: %v", err)
	}

	cases := map[string]func(SpendRequest) SpendRequest{
		"no costs": func(r SpendRequest) SpendRequest { r.Costs = nil; return r },
		"unknown":  func(r SpendRequest) SpendRequest { r.Costs = []Cost{{Currency: "gold", Amount: 1}}; return r },
		"zero":     func(r SpendRequest) SpendRequest { r.Costs = []Cost{{Currency: "coin", Amount: 0}}; return r },
		"negative": func(r SpendRequest) SpendRequest { r.Costs = []Cost{{Currency: "coin", Amount: -10}}; return r },
		"twice": func(r SpendRequest) SpendRequest {
			r.Costs = []Cost{{Currency: "coin", Amount: 1}, {Currency: "coin", Amount: 1}}
			return r
		},
		"no reason": func(r SpendRequest) SpendRequest { r.Reason = ""; return r },
		"no key":    func(r SpendRequest) SpendRequest { r.Key = ""; return r },
	}
	for name, mutate := range cases {
		if err := mutate(valid).Validate(known); !errors.Is(err, ErrInvalidRequest) && !errors.Is(err, ErrUnknownCurrency) {
			t.Errorf("%s: err = %v, want an invalid-request or unknown-currency error", name, err)
		}
	}
	// An unknown currency is its own error, so the API can answer 422 rather than 400.
	if err := (SpendRequest{PlayerID: player, Key: "k", Reason: "r",
		Costs: []Cost{{Currency: "gold", Amount: 1}}}).Validate(known); !errors.Is(err, ErrUnknownCurrency) {
		t.Errorf("err = %v, want ErrUnknownCurrency", err)
	}
}

func TestValidKey(t *testing.T) {
	for _, ok := range []string{"a", "match_id-1", "018f4a3e-1c2d-7abc-8def-0123456789ab", "key.with.dots"} {
		if !ValidKey(ok) {
			t.Errorf("ValidKey(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", "a b", "a/b", "a\nb", "ключ"} {
		if ValidKey(bad) {
			t.Errorf("ValidKey(%q) = true, want false", bad)
		}
	}
}
