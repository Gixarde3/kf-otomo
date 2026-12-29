package nsrules_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/nsrules"
)

const tasksFacts = `"facts": {"match.ended": {"fields": {"won": "boolean", "score": "integer", "mode": "text", "a-b": "integer"}}}`

func TestEconomyTasksExpressions(t *testing.T) {
	doc := `{` + tasksFacts + `, "tracks": [
	  {"id": "ok", "on": "match.ended", "when": {"all": [{"expr": "fact.won && fact.score > 10"}, {"field": "won", "eq": true}]},
	   "measure": {"expr": "fact.score / 10"}},
	  {"id": "bad", "on": "match.ended", "when": {"any": [{"expr": "fact.kills > 1"}, {"not": {"expr": "fact.won &&"}}]},
	   "measure": {"expr": "fact.won"}},
	  {"id": "streak", "on": "match.ended", "measure": {"streak": {"continue": {"expr": "fact.score"}, "reset": {"expr": "!fact.won"}}}},
	  {"id": "unknown fact parses only", "on": "nope", "when": {"expr": "fact.anything > 1"}}
	]}`
	issues := nsrules.EconomyTasks([]byte(doc))
	var got []string
	for _, i := range issues {
		got = append(got, i.Pointer)
	}
	want := []string{"/tracks/1/when/any/0/expr", "/tracks/1/when/any/1/not/expr", "/tracks/1/measure/expr", "/tracks/2/measure/streak/continue/expr"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pointers = %v\nwant %v\n%+v", got, want, issues)
	}
	if !strings.Contains(issues[0].Message, "undeclared reference") || !strings.Contains(issues[2].Message, "must answer int") {
		t.Errorf("messages = %+v", issues)
	}
	if nsrules.For("economy.tasks") == nil {
		t.Error("economy.tasks is not registered")
	}
}

func TestEconomyRulesTriggerExpressionsParse(t *testing.T) {
	doc := `{"currencies": ["coin"], "entitlement_triggers": [
	  {"on": "match.ended", "kind": "crate", "when": {"expr": "fact.won"},
	   "pick": [{"when": {"expr": "fact.score >"}, "class": "c"}, {"class": "d"}]}]}`
	issues := nsrules.EconomyRules([]byte(doc))
	if len(issues) != 1 || issues[0].Pointer != "/entitlement_triggers/0/pick/0/when/expr" || !strings.Contains(issues[0].Message, "does not parse") {
		t.Fatalf("issues = %+v", issues)
	}
}
