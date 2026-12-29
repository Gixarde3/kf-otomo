package api

import (
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/diff"
)

func TestSuggestVersionMessage(t *testing.T) {
	t.Run("identical documents suggest nothing", func(t *testing.T) {
		if got := suggestVersionMessage("game.balance", nil); got != "" {
			t.Fatalf("got %q, want empty", got)
		}
	})

	t.Run("names the namespace, counts and key paths", func(t *testing.T) {
		got := suggestVersionMessage("game.balance", []diff.Change{
			{Op: "replace", Path: "/spells/fire/damage"},
			{Op: "replace", Path: "/spells/ice/damage"},
			{Op: "add", Path: "/spells/wind"},
		})
		for _, want := range []string{"game.balance", "spells.fire.damage"} {
			if !strings.Contains(got, want) {
				t.Errorf("message %q does not mention %q", got, want)
			}
		}
		if strings.Count(got, "\n") < 1 {
			t.Errorf("message %q should have a title and a body", got)
		}
	})

	t.Run("never carries a value or a secret-named subtree", func(t *testing.T) {
		got := suggestVersionMessage("auth.keys", []diff.Change{
			{Op: "replace", Path: "/api_key/value", To: "hunter2-super-secret"},
		})
		// The path is cut at the sensitive key (suggest.displayPath): the key name may show,
		// nothing below it and no value.
		if strings.Contains(got, "hunter2") || strings.Contains(got, "api_key.value") {
			t.Fatalf("message leaks a value or a path below a secret key: %q", got)
		}
	})

	t.Run("fits the publish limit", func(t *testing.T) {
		var changes []diff.Change
		for i := 0; i < 400; i++ {
			changes = append(changes, diff.Change{Op: "replace", Path: "/k" + strings.Repeat("x", 40) + "/" + string(rune('a'+i%26))})
		}
		if n := len([]rune(suggestVersionMessage("big", changes))); n > 500 {
			t.Fatalf("message is %d runes, the limit is 500", n)
		}
	})
}
