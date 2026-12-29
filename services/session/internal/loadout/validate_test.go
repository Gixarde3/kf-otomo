package loadout

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

// pointers lists the pointers of an InvalidError's issues.
func pointers(t *testing.T, err error) []string {
	t.Helper()
	var inv *InvalidError
	if !errors.As(err, &inv) {
		t.Fatalf("error = %v (%T), want *InvalidError", err, err)
	}
	out := make([]string, len(inv.Issues))
	for i, is := range inv.Issues {
		out[i] = is.Pointer
	}
	return out
}

func TestTheReferenceSchemaWorksAsVersionOneRules(t *testing.T) {
	r := mustRules(t, rulesJSON(1, map[int]string{1: referenceSchema(t)}))

	valid, err := os.ReadFile("testdata/loadout.valid.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Validate(valid); err != nil {
		t.Fatalf("the valid example was refused: %v", err)
	}

	invalid, err := os.ReadFile("testdata/loadout.invalid.json")
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(pointers(t, r.Validate(invalid))); got != "[/slots]" {
		t.Fatalf("invalid example pointed at %s, want [/slots]", got)
	}
}

// TestRevisionIsSessionsMemberNotTheGames is the case a game's own schema creates: it closes
// itself with additionalProperties false and never declares revision, because revision is
// Session's. A document read back from GET carries it, and saving that document again must
// still pass.
func TestRevisionIsSessionsMemberNotTheGames(t *testing.T) {
	closed := `{"type":"object","additionalProperties":false,` +
		`"required":["schema_version","slots"],` +
		`"properties":{"schema_version":{"const":1},"slots":{"type":"object"}}}`
	r := mustRules(t, rulesJSON(1, map[int]string{1: closed}))

	for _, doc := range []string{
		`{"schema_version":1,"slots":{}}`,
		`{"schema_version":1,"revision":0,"slots":{}}`,
		`{"schema_version":1,"revision":3,"slots":{}}`,
	} {
		if err := r.Validate([]byte(doc)); err != nil {
			t.Errorf("%s was refused: %v", doc, err)
		}
	}

	// Stripping revision must not open the door for any other unknown member.
	unknown := `{"schema_version":1,"revision":3,"slots":{},"stat":{}}`
	if got := fmt.Sprint(pointers(t, r.Validate([]byte(unknown)))); got != "[]" {
		t.Fatalf("pointers = %s, want [] (the document)", got)
	}
}

func TestAGamesOwnRulesDecideWhatIsAllowed(t *testing.T) {
	r := mustRules(t, rulesJSON(1, map[int]string{1: gameV1}))

	ok := `{"schema_version":1,"revision":0,"identity":{},"slots":{"primary":"staff"},"stats":{"health":120}}`
	if err := r.Validate([]byte(ok)); err != nil {
		t.Fatalf("a document that follows the game's rules was refused: %v", err)
	}

	// Two things wrong: each is reported, at its own field.
	bad := `{"schema_version":1,"revision":0,"identity":{},"slots":{"primary":"banana"},"stats":{"health":999}}`
	got := fmt.Sprint(pointers(t, r.Validate([]byte(bad))))
	if got != "[/slots/primary /stats/health]" {
		t.Fatalf("pointers = %s, want [/slots/primary /stats/health]", got)
	}
}

func TestAnUnknownVersionIsRefusedAndTheKnownOnesAreListed(t *testing.T) {
	r := mustRules(t, rulesJSON(1, map[int]string{1: gameV1, 2: gameV2}))
	err := r.Validate([]byte(`{"schema_version":3}`))
	var unknown *UnknownVersionError
	if !errors.As(err, &unknown) || unknown.Version != 3 || fmt.Sprint(unknown.Known) != "[1 2]" {
		t.Fatalf("error = %v, want UnknownVersionError{3, [1 2]}", err)
	}
}

func TestAVersionOfZeroOrLessIsUnknown(t *testing.T) {
	r := mustRules(t, rulesJSON(1, map[int]string{1: gameV1}))
	for _, v := range []string{"0", "-1"} {
		var unknown *UnknownVersionError
		if err := r.Validate([]byte(`{"schema_version":` + v + `}`)); !errors.As(err, &unknown) {
			t.Fatalf("schema_version %s: error = %v, want UnknownVersionError", v, err)
		}
	}
}

func TestTheVersionMustBeAWholeNumber(t *testing.T) {
	r := mustRules(t, rulesJSON(1, map[int]string{1: gameV1}))
	for name, doc := range map[string]string{
		"missing":   `{"revision":0}`,
		"a string":  `{"schema_version":"1"}`,
		"fractions": `{"schema_version":1.5}`,
		"a boolean": `{"schema_version":true}`,
		"null":      `{"schema_version":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			if got := fmt.Sprint(pointers(t, r.Validate([]byte(doc)))); got != "[/schema_version]" {
				t.Fatalf("pointers = %s, want [/schema_version]", got)
			}
		})
	}
}

func TestADocumentThatIsNotOneJSONObjectIsRefused(t *testing.T) {
	r := mustRules(t, rulesJSON(1, map[int]string{1: gameV1}))
	for name, doc := range map[string]string{
		"an array":           `[]`,
		"a string":           `"hello"`,
		"cut short":          `{"schema_version":1`,
		"empty":              ``,
		"a repeated member":  `{"schema_version":1,"schema_version":1}`,
		"invalid characters": "{\"schema_version\":1,\"identity\":{\"name\":\"\xff\"}}",
	} {
		t.Run(name, func(t *testing.T) {
			// One issue, at the whole document: its pointer is the empty string.
			p := pointers(t, r.Validate([]byte(doc)))
			if len(p) != 1 || p[0] != "" {
				t.Fatalf("pointers = %q, want one issue for the whole document", p)
			}
		})
	}
}

func TestADocumentOverTheSizeLimitIsRefused(t *testing.T) {
	r := mustRules(t, rulesJSON(1, map[int]string{1: gameV1}))
	big := `{"schema_version":1,"pad":"` + strings.Repeat("a", MaxDocumentBytes) + `"}`
	if err := r.Validate([]byte(big)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("error = %v, want ErrTooLarge", err)
	}
}

// A new schema version is a new entry in the rules document. Nothing in the package names
// a version, so adding one is data, not code.
func TestANewSchemaVersionNeedsNoCodeChange(t *testing.T) {
	v1Only := mustRules(t, rulesJSON(1, map[int]string{1: gameV1}))
	v2Doc := `{"schema_version":2,"stats":{"mana":5}}`

	var unknown *UnknownVersionError
	if err := v1Only.Validate([]byte(v2Doc)); !errors.As(err, &unknown) {
		t.Fatalf("before version 2 exists: error = %v, want UnknownVersionError", err)
	}

	both := mustRules(t, rulesJSON(2, map[int]string{1: gameV1, 2: gameV2}))
	if err := both.Validate([]byte(v2Doc)); err != nil {
		t.Fatalf("a version 2 document was refused once version 2 was defined: %v", err)
	}
	// Version 2's own rules apply to it: no mana is an error, even though version 1 would not care.
	var inv *InvalidError
	if err := both.Validate([]byte(`{"schema_version":2,"stats":{}}`)); !errors.As(err, &inv) {
		t.Fatalf("version 2 without mana: error = %v, want InvalidError", err)
	}
	// And the old version keeps working while it is still defined.
	v1Doc := `{"schema_version":1,"revision":0,"identity":{},"slots":{},"stats":{}}`
	if err := both.Validate([]byte(v1Doc)); err != nil {
		t.Fatalf("a version 1 document was refused while version 1 is still defined: %v", err)
	}
}
