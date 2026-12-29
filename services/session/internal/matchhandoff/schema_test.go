package matchhandoff

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const schemaPath = "schema/match-handoff.v1.schema.json"

// compileSchema compiles the schema as draft 2020-12. It has only internal references, so
// nothing is loaded from outside the file.
func compileSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("the schema is not valid JSON: %v", err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource("urn:otomo:match-handoff:v1", doc); err != nil {
		t.Fatal(err)
	}
	s, err := c.Compile("urn:otomo:match-handoff:v1")
	if err != nil {
		t.Fatalf("the schema does not compile: %v", err)
	}
	return s
}

func validates(t *testing.T, s *jsonschema.Schema, raw []byte) error {
	t.Helper()
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("not valid JSON: %v", err)
	}
	return s.Validate(inst)
}

func TestValidFixturesPass(t *testing.T) {
	s := compileSchema(t)
	files, err := filepath.Glob("testdata/*.valid.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no valid fixtures found: %v", err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := validates(t, s, raw); err != nil {
			t.Errorf("%s should be valid: %v", f, err)
		}
	}
}

func TestInvalidFixturesFail(t *testing.T) {
	s := compileSchema(t)
	raw, err := os.ReadFile("testdata/invalid.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases map[string]json.RawMessage
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no invalid fixtures")
	}
	for name, doc := range cases {
		if err := validates(t, s, doc); err == nil {
			t.Errorf("%q should be refused by the schema", name)
		}
	}
}

// What the Go types put on the wire is what the schema describes, so the two cannot drift.
func TestWireFormsMatchTheSchema(t *testing.T) {
	s := compileSchema(t)
	req := goodRequest()
	p := goodPlacement()
	wire := map[string]any{
		"place request":                    req,
		"place request without loadout":    PlaceRequest{MatchID: "m", Members: []Member{{PlayerID: "a", Credential: cred("c")}}},
		"placement":                        p,
		"placement without region or meta": Placement{MatchID: "m", Transport: "t", Endpoint: json.RawMessage(`{}`), ExpiresAt: t0},
		"descriptor":                       p.DescriptorFor(cred("c")),
		"error":                            newError(CodeNoCapacity, "full"),
	}
	for name, v := range wire {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := validates(t, s, raw); err != nil {
			t.Errorf("%s does not match the schema: %v\n%s", name, err, raw)
		}
	}
}

// Every code the package defines is one the schema's error accepts.
func TestSchemaListsEveryErrorCode(t *testing.T) {
	s := compileSchema(t)
	codes := []Code{
		CodeInvalidRequest, CodeNoCapacity, CodeTransportUnavailable, CodeConflict,
		CodeClaimInvalid, CodeClaimExpired, CodeClaimReused, CodeClaimRefused,
		CodeUnknownMatch, CodeMatchCancelled, CodeMatchEnded,
	}
	for _, c := range codes {
		raw, _ := json.Marshal(newError(c, "x"))
		if err := validates(t, s, raw); err != nil {
			t.Errorf("the schema refuses code %s: %v", c, err)
		}
	}
}
