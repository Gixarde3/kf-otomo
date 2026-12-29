package seed

import (
	"encoding/json"
	"io/fs"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/schema"
)

// The patch.curation seed is empty (nothing is computed until an operator opts in), and its
// schema accepts a rule of every filter kind and refuses the shapes Patch refuses.
func TestPatchCurationSeedAndSchema(t *testing.T) {
	sub, err := fs.Sub(FS, "patch.curation")
	if err != nil {
		t.Skipf("seed layout differs: %v", err)
	}
	raw, _ := fs.ReadFile(sub, "schema.json")
	compiled, err := schema.Compile(raw)
	if err != nil {
		t.Fatal(err)
	}
	draft, _ := fs.ReadFile(sub, "draft.json")
	var d struct{ Lists []any }
	if json.Unmarshal(draft, &d) != nil || len(d.Lists) != 0 {
		t.Fatalf("draft = %s, want an empty lists array", draft)
	}

	rule := func(filter string) string {
		return `{"lists":[{"name":"hl","enabled":true,"window":"6h","refresh":"3h","limit":20,"filters":[` + filter + `],"order":{"meta":"score","direction":"desc"}}]}`
	}
	for name, doc := range map[string]string{
		"tag equals": rule(`{"tag":{"equals":"featured"}}`),
		"tag prefix": rule(`{"tag":{"prefix":"mode:"}}`),
		"gte":        rule(`{"meta":{"path":"players","op":"gte","value":4}}`),
		"in":         rule(`{"meta":{"path":"mode","op":"in","value":["a","b"]}}`),
		"exists":     rule(`{"meta":{"path":"flag","op":"exists","value":false}}`),
	} {
		if issues, err := schema.Validate(compiled, []byte(doc)); err != nil || len(issues) > 0 {
			t.Errorf("%s refused: %v %v", name, issues, err)
		}
	}
	for name, doc := range map[string]string{
		"uppercase name": `{"lists":[{"name":"Hl","enabled":true,"window":"6h","refresh":"3h","limit":20,"filters":[]}]}`,
		"go duration":    `{"lists":[{"name":"hl","enabled":true,"window":"1h30m","refresh":"3h","limit":20,"filters":[]}]}`,
		"limit 501":      `{"lists":[{"name":"hl","enabled":true,"window":"6h","refresh":"3h","limit":501,"filters":[]}]}`,
		"gt string":      rule(`{"meta":{"path":"x","op":"gt","value":"5"}}`),
		"two kinds":      rule(`{"tag":{"equals":"a"},"meta":{"path":"x","op":"exists","value":true}}`),
		"unknown field":  `{"lists":[],"extra":1}`,
	} {
		if issues, err := schema.Validate(compiled, []byte(doc)); err == nil && len(issues) == 0 {
			t.Errorf("%s accepted", name)
		}
	}
}
