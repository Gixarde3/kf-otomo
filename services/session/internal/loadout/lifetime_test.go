package loadout

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// withLifetime is a rules document for schema version 1 that sets lifetime_seconds to the
// given JSON text.
func withLifetime(seconds string) string {
	return fmt.Sprintf(`{"active_version":1,"lifetime_seconds":%s,"versions":{"1":%s}}`, seconds, gameV1)
}

func TestLifetimeIsOptionalAndDefaultsToForever(t *testing.T) {
	r := mustRules(t, rulesJSON(1, map[int]string{1: gameV1}))
	if r.Lifetime() != 0 {
		t.Errorf("Lifetime = %v with no lifetime_seconds, want 0 (a loadout never expires)", r.Lifetime())
	}
	if r := mustRules(t, withLifetime("0")); r.Lifetime() != 0 {
		t.Errorf("Lifetime = %v for lifetime_seconds 0, want 0", r.Lifetime())
	}
}

func TestLifetimeIsReadInSeconds(t *testing.T) {
	r := mustRules(t, withLifetime("7200"))
	if r.Lifetime() != 2*time.Hour {
		t.Errorf("Lifetime = %v, want 2h0m0s", r.Lifetime())
	}
}

func TestALifetimeThatMakesNoSenseIsRefused(t *testing.T) {
	for name, seconds := range map[string]string{
		"negative":      "-1",
		"past a year":   "31622401",
		"a fraction":    "1.5",
		"text":          `"2h"`,
		"far too large": "99999999999999",
	} {
		_, err := ParseRules([]byte(withLifetime(seconds)))
		if err == nil {
			t.Errorf("%s: lifetime_seconds %s was accepted", name, seconds)
			continue
		}
		if !strings.Contains(err.Error(), "lifetime_seconds") && !strings.Contains(err.Error(), "shape") {
			t.Errorf("%s: the error does not point at the problem: %v", name, err)
		}
	}
}

func TestPolicyCarriesTheVersionAndTheLifetime(t *testing.T) {
	v := NewValidator(&staticSource{rules: mustRules(t, withLifetime("3600"))})
	got, err := v.Policy(t.Context())
	if err != nil || got.ActiveVersion != 1 || got.Lifetime != time.Hour {
		t.Fatalf("Policy = %+v, %v; want version 1 and one hour", got, err)
	}

	v = NewValidator(&staticSource{err: ErrNotEnabled})
	if _, err := v.Policy(t.Context()); !errors.Is(err, ErrNotEnabled) {
		t.Fatalf("error = %v, want ErrNotEnabled", err)
	}
}

// withReadyPolicy is a rules document for schema version 1 with ready_policy set to the
// given JSON text.
func withReadyPolicy(policy string) string {
	return fmt.Sprintf(`{"active_version":1,"ready_policy":%s,"versions":{"1":%s}}`, policy, gameV1)
}

func TestReadyPolicyDefaultsToFree(t *testing.T) {
	if got := mustRules(t, rulesJSON(1, map[int]string{1: gameV1})).ReadyPolicy(); got != ReadyFree {
		t.Errorf("ReadyPolicy = %q with none set, want %q", got, ReadyFree)
	}
	if got := mustRules(t, withReadyPolicy(`""`)).ReadyPolicy(); got != ReadyFree {
		t.Errorf("ReadyPolicy = %q for an empty value, want %q", got, ReadyFree)
	}
}

func TestReadyPolicyAcceptsFreeAndLock(t *testing.T) {
	for _, want := range []string{ReadyFree, ReadyLock} {
		if got := mustRules(t, withReadyPolicy(`"`+want+`"`)).ReadyPolicy(); got != want {
			t.Errorf("ReadyPolicy = %q, want %q", got, want)
		}
	}
}

func TestAReadyPolicyThatIsNotKnownIsRefused(t *testing.T) {
	for _, bad := range []string{`"locked"`, `"Lock"`, `"clear"`, `true`, `1`} {
		if _, err := ParseRules([]byte(withReadyPolicy(bad))); err == nil {
			t.Errorf("ready_policy %s was accepted", bad)
		}
	}
	_, err := ParseRules([]byte(withReadyPolicy(`"clear"`)))
	if err == nil || !strings.Contains(err.Error(), "ready_policy") {
		t.Errorf("the error does not name ready_policy: %v", err)
	}
}

func TestPolicyCarriesTheReadyPolicy(t *testing.T) {
	v := NewValidator(&staticSource{rules: mustRules(t, withReadyPolicy(`"lock"`))})
	got, err := v.Policy(t.Context())
	if err != nil || got.ReadyPolicy != ReadyLock {
		t.Fatalf("Policy = %+v, %v; want ready policy %q", got, err, ReadyLock)
	}
}
