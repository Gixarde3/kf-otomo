package rules

import (
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/economy/internal/hooks"
)

func loadWithHooks(t *testing.T, hooksDoc string) (*Set, error) {
	t.Helper()
	return Load(map[string][]byte{
		NamespaceRules: []byte(factRulesDoc),
		NamespaceHooks: []byte(hooksDoc),
	}, "r1", "test")
}

func TestHookBindingsLoad(t *testing.T) {
	set, err := loadWithHooks(t, `{"hooks": [
	  {"name": "grant_guard", "point": "before_grant", "url": "https://hooks.example.test/grant", "secret": "grant_guard",
	   "on_error": "block", "match": ["mission.big"]},
	  {"name": "audit", "point": "before_grant", "url": "https://hooks.example.test/audit", "secret": "AUDIT_KEY",
	   "timeout_ms": 1500, "on_error": "allow"},
	  {"name": "results", "point": "after_match_result", "url": "https://hooks.example.test/m", "secret": "m", "on_error": "allow"}
	]}`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := set.Hooks(hooks.BeforeGrant)
	if len(got) != 2 || got[0].Name != "grant_guard" || got[0].Timeout != 500*time.Millisecond || got[0].OnError != hooks.FailClosed ||
		got[1].Timeout != 1500*time.Millisecond || !got[0].Applies("mission.big") || got[0].Applies("mission.small") || !got[1].Applies("anything") {
		t.Errorf("before_grant bindings = %+v", got)
	}
	if len(set.Hooks(hooks.AfterMatchResult)) != 1 || len(set.Hooks(hooks.BeforeSpend)) != 0 || len(set.AllHooks()) != 3 {
		t.Errorf("bindings by point are wrong: %+v", set.AllHooks())
	}
	if _, ok := set.Documents()[NamespaceHooks]; !ok {
		t.Error("the hooks document is not kept with the set")
	}
}

func TestHookBindingsRefused(t *testing.T) {
	ok := `"name": "h", "point": "before_grant", "url": "https://x.test/h", "secret": "s", "on_error": "allow"`
	cases := map[string]struct{ doc, want string }{
		"http":          {strings.Replace(ok, "https://", "http://", 1), "https only"},
		"credentials":   {strings.Replace(ok, "https://", "https://u:p@", 1), "credentials"},
		"no on_error":   {strings.Replace(ok, `, "on_error": "allow"`, "", 1), `say what an error or a timeout does`},
		"bad point":     {strings.Replace(ok, "before_grant", "before_lunch", 1), "want one of before_grant"},
		"long timeout":  {ok + `, "timeout_ms": 5000`, "timeout_ms 5000"},
		"zero timeout":  {ok + `, "timeout_ms": 0`, "timeout_ms 0"},
		"key as secret": {strings.Replace(ok, `"secret": "s"`, `"secret": "c2VjcmV0IGtleQ==/+"`, 1), "never the key itself"},
		"unknown class": {ok + `, "match": ["nope"]`, `"nope", which is not a declared reward class`},
		"unknown field": {ok + `, "amount": 1`, "unknown field"},
		"bad name":      {strings.Replace(ok, `"name": "h"`, `"name": "Has Space"`, 1), "has name"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := loadWithHooks(t, `{"hooks": [{`+tc.doc+`}]}`)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
	_, err := loadWithHooks(t, `{"hooks": [{`+ok+`}, {`+ok+`}]}`)
	if err == nil || !strings.Contains(err.Error(), "bound twice") {
		t.Errorf("duplicate name: %v", err)
	}
	five := strings.Repeat(`{`+ok+`},`, 5)
	for i := range 5 {
		five = strings.Replace(five, `"name": "h"`, `"name": "h`+string(rune('a'+i))+`"`, 1)
	}
	_, err = loadWithHooks(t, `{"hooks": [`+strings.TrimSuffix(five, ",")+`]}`)
	if err == nil || !strings.Contains(err.Error(), "at most 4 per point") {
		t.Errorf("five at one point: %v", err)
	}
}
