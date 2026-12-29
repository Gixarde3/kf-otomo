package loadout

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// staticSource is a RulesSource that returns what a test gives it.
type staticSource struct {
	rules *Rules
	err   error
	calls int
}

func (s *staticSource) Rules(context.Context) (*Rules, error) {
	s.calls++
	return s.rules, s.err
}

const okDoc = `{"schema_version":1,"revision":0,"identity":{},"slots":{"primary":"staff"},"stats":{"health":120}}`

func TestAValidDocumentPasses(t *testing.T) {
	v := NewValidator(&staticSource{rules: mustRules(t, rulesJSON(1, map[int]string{1: gameV1}))})
	if err := v.Validate(t.Context(), []byte(okDoc)); err != nil {
		t.Fatal(err)
	}
}

func TestValidatorPassesTheSourcesErrorsOn(t *testing.T) {
	for _, want := range []error{ErrNotEnabled, ErrRulesUnavailable} {
		v := NewValidator(&staticSource{err: want})
		if err := v.Validate(t.Context(), []byte(okDoc)); !errors.Is(err, want) {
			t.Fatalf("error = %v, want %v", err, want)
		}
	}
}

// What can be decided without the rules is decided without asking for them, so a player
// who sent nonsense is told so even while the rules are unreachable, and a flood of
// nonsense never reaches Patch.
func TestADocumentThatIsWrongOnItsFaceIsRefusedWithoutReadingTheRules(t *testing.T) {
	src := &staticSource{err: ErrRulesUnavailable}
	v := NewValidator(src)

	big := `{"schema_version":1,"pad":"` + strings.Repeat("a", MaxDocumentBytes) + `"}`
	if err := v.Validate(t.Context(), []byte(big)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversize: error = %v, want ErrTooLarge", err)
	}
	var inv *InvalidError
	if err := v.Validate(t.Context(), []byte(`[1,2]`)); !errors.As(err, &inv) {
		t.Fatalf("not an object: error = %v, want InvalidError", err)
	}
	if src.calls != 0 {
		t.Fatalf("the rules were requested %d times; want 0", src.calls)
	}
}

func TestActiveVersionComesFromTheRules(t *testing.T) {
	v := NewValidator(&staticSource{rules: mustRules(t, rulesJSON(2, map[int]string{1: gameV1, 2: gameV2}))})
	got, err := v.ActiveVersion(t.Context())
	if err != nil || got != 2 {
		t.Fatalf("ActiveVersion = %d, %v; want 2", got, err)
	}

	v = NewValidator(&staticSource{err: ErrNotEnabled})
	if _, err := v.ActiveVersion(t.Context()); !errors.Is(err, ErrNotEnabled) {
		t.Fatalf("error = %v, want ErrNotEnabled", err)
	}
}

func TestInvalidErrorNamesTheFirstProblem(t *testing.T) {
	err := &InvalidError{Issues: []Issue{{Pointer: "/stats/health", Message: "maximum 200"}}}
	if got := err.Error(); !strings.Contains(got, "/stats/health") || !strings.Contains(got, "maximum 200") {
		t.Fatalf("Error() = %q", got)
	}
	root := &InvalidError{Issues: []Issue{{Pointer: "", Message: "must be an object"}}}
	if got := fmt.Sprint(root); !strings.Contains(got, "(document)") {
		t.Fatalf("Error() = %q, want the root named", got)
	}
}
