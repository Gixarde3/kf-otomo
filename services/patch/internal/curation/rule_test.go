package curation

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// A document with one rule of every filter kind, in the neutral vocabulary the README uses.
const goodDocument = `{"lists":[{
  "name":"highlights","enabled":true,"window":"6h","refresh":"3h","limit":20,
  "filters":[
    {"tag":{"equals":"featured"}},
    {"tag":{"prefix":"mode:"}},
    {"meta":{"path":"players","op":"gte","value":4}},
    {"meta":{"path":"region.code","op":"in","value":["a","b"]}},
    {"meta":{"path":"flag","op":"exists","value":false}}
  ],
  "order":{"meta":"score","direction":"desc"}
}]}`

func TestParseAcceptsAWellFormedDocument(t *testing.T) {
	doc, err := Parse([]byte(goodDocument))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(doc.Entries) != 1 || len(doc.Entries[0].Errors) != 0 {
		t.Fatalf("entries = %+v", doc.Entries)
	}
	c := doc.Entries[0].Compiled
	if c.WindowD != 6*time.Hour || c.RefreshD != 3*time.Hour {
		t.Errorf("durations = %v, %v", c.WindowD, c.RefreshD)
	}
	if len(c.Hash) != 64 {
		t.Errorf("hash = %q", c.Hash)
	}
}

func TestParseAcceptsTheEmptyDocument(t *testing.T) {
	doc, err := Parse([]byte(`{"lists":[]}`))
	if err != nil || len(doc.Entries) != 0 {
		t.Fatalf("Parse = %+v, %v", doc, err)
	}
}

func TestParseRefusesADocumentThatIsNotADocument(t *testing.T) {
	var rules []string
	for i := 0; i <= MaxRules; i++ {
		rules = append(rules, `{}`)
	}
	tests := map[string]string{
		"empty":            ``,
		"not json":         `{`,
		"an array":         `[]`,
		"no lists":         `{}`,
		"lists not array":  `{"lists":{}}`,
		"an unknown field": `{"lists":[],"extra":1}`,
		"too many rules":   `{"lists":[` + strings.Join(rules, ",") + `]}`,
	}
	for name, body := range tests {
		if _, err := Parse([]byte(body)); !errors.Is(err, ErrInvalidDocument) {
			t.Errorf("%s: err = %v, want ErrInvalidDocument", name, err)
		}
	}
	if _, err := Parse(make([]byte, MaxDocumentBytes+1)); !errors.Is(err, ErrInvalidDocument) {
		t.Error("an oversized document was accepted")
	}
}

// mutate returns the good rule with one replacement applied to its JSON text.
func mutate(t *testing.T, old, new string) string {
	t.Helper()
	rule := `{"name":"highlights","enabled":true,"window":"6h","refresh":"3h","limit":20,` +
		`"filters":[{"tag":{"equals":"featured"}}],"order":{"meta":"score","direction":"desc"}}`
	if !strings.Contains(rule, old) {
		t.Fatalf("%q is not in the base rule", old)
	}
	return strings.Replace(rule, old, new, 1)
}

// TestRuleFieldErrors drives every field of a rule to its refusals, and checks the error
// names the field by its path in the document.
func TestRuleFieldErrors(t *testing.T) {
	filter := func(f string) string { return mutate(t, `{"tag":{"equals":"featured"}}`, f) }
	tests := []struct {
		name     string
		rule     string
		wantPath string
		wantText string
	}{
		{"name missing", mutate(t, `"name":"highlights"`, `"name":""`), "lists[0].name", "required"},
		{"name uppercase", mutate(t, `highlights`, `Highlights`), "lists[0].name", "must match"},
		{"name leading digit", mutate(t, `highlights`, `1st`), "lists[0].name", "must match"},
		{"name too long", mutate(t, `highlights`, "a"+strings.Repeat("b", 64)), "lists[0].name", "must match"},
		{"window missing", mutate(t, `"window":"6h"`, `"window":""`), "lists[0].window", "required"},
		{"window no unit", mutate(t, `"6h"`, `"6"`), "lists[0].window", "whole number and one unit"},
		{"window go syntax", mutate(t, `"6h"`, `"1h30m"`), "lists[0].window", "whole number and one unit"},
		{"window zero", mutate(t, `"6h"`, `"0h"`), "lists[0].window", "whole number and one unit"},
		{"window too long", mutate(t, `"6h"`, `"400d"`), "lists[0].window", "outside"},
		{"refresh missing", mutate(t, `"refresh":"3h"`, `"refresh":""`), "lists[0].refresh", "required"},
		{"refresh under a minute", mutate(t, `"3h"`, `"0m"`), "lists[0].refresh", "whole number"},
		{"refresh seconds", mutate(t, `"3h"`, `"30s"`), "lists[0].refresh", "whole number and one unit"},
		{"refresh too long", mutate(t, `"3h"`, `"8d"`), "lists[0].refresh", "maximum"},
		{"limit zero", mutate(t, `"limit":20`, `"limit":0`), "lists[0].limit", "between 1 and 500"},
		{"limit over", mutate(t, `"limit":20`, `"limit":501`), "lists[0].limit", "between 1 and 500"},
		{"filter empty", filter(`{}`), "lists[0].filters[0]", "exactly one of tag and meta"},
		{"filter both", filter(`{"tag":{"equals":"a"},"meta":{"path":"x","op":"exists","value":true}}`), "lists[0].filters[0]", "not both"},
		{"tag empty", filter(`{"tag":{}}`), "lists[0].filters[0].tag", "exactly one of equals and prefix"},
		{"tag both", filter(`{"tag":{"equals":"a","prefix":"b"}}`), "lists[0].filters[0].tag", "not both"},
		{"tag equals invalid", filter(`{"tag":{"equals":"has space"}}`), "lists[0].filters[0].tag.equals", "not a valid tag"},
		{"tag equals empty", filter(`{"tag":{"equals":""}}`), "lists[0].filters[0].tag.equals", "not a valid tag"},
		{"tag prefix invalid", filter(`{"tag":{"prefix":"%"}}`), "lists[0].filters[0].tag.prefix", "not a valid tag prefix"},
		{"meta path missing", filter(`{"meta":{"op":"exists","value":true}}`), "lists[0].filters[0].meta.path", "required"},
		{"meta path bad segment", filter(`{"meta":{"path":"a..b","op":"exists","value":true}}`), "lists[0].filters[0].meta.path", "segment"},
		{"meta path too deep", filter(`{"meta":{"path":"a.b.c.d.e.f.g.h.i","op":"exists","value":true}}`), "lists[0].filters[0].meta.path", "segments"},
		{"meta op missing", filter(`{"meta":{"path":"x","value":1}}`), "lists[0].filters[0].meta.op", "required"},
		{"meta op unknown", filter(`{"meta":{"path":"x","op":"like","value":1}}`), "lists[0].filters[0].meta.op", "must be one of"},
		{"eq object", filter(`{"meta":{"path":"x","op":"eq","value":{}}}`), "lists[0].filters[0].meta.value", "string, a number or a boolean"},
		{"eq null", filter(`{"meta":{"path":"x","op":"eq","value":null}}`), "lists[0].filters[0].meta.value", "not null"},
		{"eq missing value", filter(`{"meta":{"path":"x","op":"eq"}}`), "lists[0].filters[0].meta.value", "not missing"},
		{"ne array", filter(`{"meta":{"path":"x","op":"ne","value":[1]}}`), "lists[0].filters[0].meta.value", "not array"},
		{"gt string", filter(`{"meta":{"path":"x","op":"gt","value":"5"}}`), "lists[0].filters[0].meta.value", "numbers only"},
		{"lte bool", filter(`{"meta":{"path":"x","op":"lte","value":true}}`), "lists[0].filters[0].meta.value", "numbers only"},
		{"in scalar", filter(`{"meta":{"path":"x","op":"in","value":1}}`), "lists[0].filters[0].meta.value", "array of values"},
		{"in empty", filter(`{"meta":{"path":"x","op":"in","value":[]}}`), "lists[0].filters[0].meta.value", "1 to 64"},
		{"in nested", filter(`{"meta":{"path":"x","op":"in","value":[[1]]}}`), "lists[0].filters[0].meta.value[0]", "not array"},
		{"exists number", filter(`{"meta":{"path":"x","op":"exists","value":1}}`), "lists[0].filters[0].meta.value", "true or false"},
		{"order path", mutate(t, `"meta":"score"`, `"meta":""`), "lists[0].order.meta", "required"},
		{"order direction", mutate(t, `"desc"`, `"up"`), "lists[0].order.direction", "must be"},
		{"unknown field", mutate(t, `"limit":20`, `"limit":20,"limt":5`), "lists[0]", "unknown field"},
		{"wrong type", mutate(t, `"limit":20`, `"limit":"20"`), "lists[0]", "must be a number"},
		{"enabled wrong type", mutate(t, `"enabled":true`, `"enabled":"yes"`), "lists[0]", "must be a boolean"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := Parse([]byte(`{"lists":[` + tc.rule + `]}`))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			e := doc.Entries[0]
			if e.Compiled != nil {
				t.Fatal("an invalid rule compiled")
			}
			for _, fe := range e.Errors {
				if fe.Path == tc.wantPath && strings.Contains(fe.Message, tc.wantText) {
					return
				}
			}
			t.Errorf("errors = %v, want %s containing %q", e.Errors, tc.wantPath, tc.wantText)
		})
	}
}

func TestTooManyFiltersAndValues(t *testing.T) {
	var filters, values []string
	for i := 0; i <= MaxFilters; i++ {
		filters = append(filters, `{"tag":{"equals":"a"}}`)
	}
	for i := 0; i <= MaxInValues; i++ {
		values = append(values, fmt.Sprint(i))
	}
	for name, rule := range map[string]string{
		"filters": `{"name":"a","enabled":true,"window":"1h","refresh":"1m","limit":1,"filters":[` + strings.Join(filters, ",") + `]}`,
		"in":      `{"name":"a","enabled":true,"window":"1h","refresh":"1m","limit":1,"filters":[{"meta":{"path":"x","op":"in","value":[` + strings.Join(values, ",") + `]}}]}`,
	} {
		_, c, errs := ParseRule([]byte(rule), "")
		if c != nil || len(errs) == 0 {
			t.Errorf("%s: accepted %d filters/values", name, MaxFilters+1)
		}
	}
}

func TestAllErrorsAreReportedAtOnce(t *testing.T) {
	_, c, errs := ParseRule([]byte(`{"name":"X","enabled":true,"window":"x","refresh":"x","limit":0}`), "")
	if c != nil || len(errs) != 4 {
		t.Fatalf("errs = %v, want 4 (name, window, refresh, limit)", errs)
	}
}

func TestOneBadRuleDoesNotSinkTheOthers(t *testing.T) {
	doc, err := Parse([]byte(`{"lists":[
	  {"name":"ok","enabled":true,"window":"1h","refresh":"5m","limit":5,"filters":[]},
	  {"name":"BAD","enabled":true,"window":"1h","refresh":"5m","limit":5,"filters":[]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if doc.Entries[0].Compiled == nil || doc.Entries[1].Compiled != nil {
		t.Fatalf("entries = %+v", doc.Entries)
	}
}

func TestDuplicateNamesAreAnErrorOnTheSecond(t *testing.T) {
	rule := `{"name":"a","enabled":true,"window":"1h","refresh":"5m","limit":5,"filters":[]}`
	doc, _ := Parse([]byte(`{"lists":[` + rule + `,` + rule + `]}`))
	if doc.Entries[0].Compiled == nil {
		t.Error("the first of two same-named rules was refused")
	}
	if doc.Entries[1].Compiled != nil || !strings.Contains(doc.Entries[1].Errors[0].Message, "lists[0]") {
		t.Errorf("second = %+v", doc.Entries[1])
	}
}

// TestHashCoversTheSelectionOnly: editing what a rule selects changes the hash; toggling it
// or changing how often it refreshes does not.
func TestHashCoversTheSelectionOnly(t *testing.T) {
	hash := func(old, new string) string {
		_, c, errs := ParseRule([]byte(mutate(t, old, new)), "")
		if len(errs) > 0 {
			t.Fatalf("%v", errs)
		}
		return c.Hash
	}
	base := hash(`"limit":20`, `"limit":20`)
	if hash(`"enabled":true`, `"enabled":false`) != base {
		t.Error("enabled changed the hash")
	}
	if hash(`"3h"`, `"2h"`) != base {
		t.Error("refresh changed the hash")
	}
	for _, c := range [][2]string{
		{`"limit":20`, `"limit":21`}, {`"6h"`, `"7h"`}, {`"desc"`, `"asc"`},
		{`"equals":"featured"`, `"equals":"other"`}, {`"meta":"score"`, `"meta":"points"`},
	} {
		if hash(c[0], c[1]) == base {
			t.Errorf("%s -> %s did not change the hash", c[0], c[1])
		}
	}
}
