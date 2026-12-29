package nsrules_test

import (
	"reflect"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/nsrules"
)

func pointers(t *testing.T, doc string) []string {
	t.Helper()
	var got []string
	for _, is := range nsrules.Announcements([]byte(doc)) {
		got = append(got, is.Pointer)
	}
	return got
}

func TestAnnouncementsRules(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want []string
	}{
		{"empty list", `{"announcements":[]}`, nil},
		{"no window", `{"announcements":[{"id":"a","locale":"en"}]}`, nil},
		{"same id two locales", `{"announcements":[{"id":"a","locale":"en"},{"id":"a","locale":"ja"}]}`, nil},
		{"open ended", `{"announcements":[{"id":"a","locale":"en","starts_at":"2026-01-01T00:00:00Z","ends_at":null}]}`, nil},
		{"start null", `{"announcements":[{"id":"a","locale":"en","starts_at":null,"ends_at":"2026-01-01T00:00:00Z"}]}`, nil},
		{"valid window", `{"announcements":[{"id":"a","locale":"en","starts_at":"2026-01-01T00:00:00Z","ends_at":"2026-01-02T00:00:00Z"}]}`, nil},
		{"offsets compare as instants", `{"announcements":[{"id":"a","locale":"en","starts_at":"2026-01-01T10:00:00+09:00","ends_at":"2026-01-01T00:30:00Z"}]}`, []string{"/announcements/0/ends_at"}},
		{"ends before starts", `{"announcements":[{"id":"a","locale":"en","starts_at":"2026-01-02T00:00:00Z","ends_at":"2026-01-01T00:00:00Z"}]}`, []string{"/announcements/0/ends_at"}},
		{"ends equal starts", `{"announcements":[{"id":"a","locale":"en","starts_at":"2026-01-01T00:00:00Z","ends_at":"2026-01-01T00:00:00Z"}]}`, []string{"/announcements/0/ends_at"}},
		{"duplicate pair", `{"announcements":[{"id":"a","locale":"en"},{"id":"b","locale":"en"},{"id":"a","locale":"en"}]}`, []string{"/announcements/2/locale"}},
		{"duplicate locale differs by case", `{"announcements":[{"id":"a","locale":"pt-BR"},{"id":"a","locale":"pt-br"}]}`, []string{"/announcements/1/locale"}},
		{"both problems, row order", `{"announcements":[{"id":"a","locale":"en","starts_at":"2026-01-02T00:00:00Z","ends_at":"2026-01-01T00:00:00Z"},{"id":"a","locale":"en"}]}`, []string{"/announcements/0/ends_at", "/announcements/1/locale"}},
		// A draft need not satisfy the schema; shape problems are the schema's to report.
		{"unparseable timestamps skipped", `{"announcements":[{"id":"a","locale":"en","starts_at":"soon","ends_at":"2020-01-01T00:00:00Z"}]}`, nil},
		{"wrong types skipped", `{"announcements":[{"id":1,"locale":null,"starts_at":5,"ends_at":[]},"x",null]}`, nil},
		{"not an array", `{"announcements":{}}`, nil},
		{"not an object", `[]`, nil},
		{"not json", `{`, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := pointers(t, tt.doc); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("pointers = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRegistry(t *testing.T) {
	for _, ns := range []string{"announcements", "experiments", "economy.rules", "economy.tasks"} {
		if nsrules.For(ns) == nil {
			t.Errorf("%s has no validator", ns)
		}
	}
	for _, ns := range []string{"ui.motd", "session.rules", "announcements.extra", "experiments.extra", ""} {
		if nsrules.For(ns) != nil {
			t.Errorf("%q unexpectedly has a validator", ns)
		}
	}
}
