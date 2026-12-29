package gatepolicy

import (
	"testing"
)

// The columns of §10.1, with block_login split into its two cases: a class the window
// exempts and one it does not.
var matrixColumns = []struct {
	name   string
	window func(class Class) Maintenance
}{
	{"off", func(Class) Maintenance { return Maintenance{Mode: ModeOff} }},
	{"warning", func(Class) Maintenance { return window(ModeWarning, false) }},
	{"hard", func(Class) Maintenance { return window(ModeHard, false) }},
	{"hard, exempt", func(c Class) Maintenance { return window(ModeHard, false, string(c)) }},
	{"hard + block_login", func(Class) Maintenance { return window(ModeHard, true) }},
	{"hard + block_login, exempt", func(c Class) Maintenance { return window(ModeHard, true, string(c)) }},
}

// What a current client gets, one letter per column above: a(llow), w(arn) or
// b(lock for maintenance).
var matrixRows = map[Class]string{
	ClassPatchRead:   "aaaaaa",
	ClassAuthRefresh: "aaaaaa",
	// §8 and R22: a hard window lets a player log in to read the notice, block_login
	// closes login whatever the exemptions say, and login is never warned. §10.1 marks
	// the plain hard cell ✗; §8, R22 and design/25 §6 all say login stays open, which
	// is what #198 built and what ops previews.
	ClassAuthLogin:         "aaaabb",
	ClassSessionBoot:       "awbwbw",
	ClassSessionRead:       "awbwbw",
	ClassSessionWrite:      "awbwbw",
	ClassMatchStart:        "awbwbw",
	ClassMatchResult:       "awbwbw",
	ClassEconomyRead:       "awbwbw",
	ClassEconomyWrite:      "awbwbw",
	ClassDiagnosticsUpload: "awbwbw",
	ClassTelemetryWrite:    "awbwbw",
	ClassAdminRead:         "aaaaaa",
	ClassAdminWrite:        "aaaaaa",
	ClassInternal:          "aaaaaa",

	// A route with no class, or a class the registry does not hold, is denied: no
	// window's exemption list lets it through, so a hard window blocks it even when the
	// list names it.
	"":         "awbbbb",
	"shop.buy": "awbbbb",
}

// TestModeClassMatrix is §10.1 through Evaluate, the function every enforcer and the
// admin preview call. Every class in the registry has a row, so a class added without
// one fails here, and every cell is checked for a current client, an outdated one and a
// staff caller. The overlay: below the minimum, a passing cell becomes 426 except for
// the never-gated classes and staff, and a maintenance block stays a maintenance block
// (R32).
func TestModeClassMatrix(t *testing.T) {
	for _, info := range Classes {
		if _, ok := matrixRows[Class(info.Name)]; !ok {
			t.Errorf("class %s has no row in the matrix", info.Name)
		}
	}

	for class, row := range matrixRows {
		if len(row) != len(matrixColumns) {
			t.Fatalf("%q: %d cells for %d columns", class, len(row), len(matrixColumns))
		}
		for i, col := range matrixColumns {
			want := map[byte]Kind{'a': Allow, 'w': Warn, 'b': Block}[row[i]]
			s := gated(t, col.window(class))

			current := Evaluate(s, facts(class, "1.4.2"))
			if current.Kind != want || (want == Block) != (current.Reason == ReasonMaintenance && current.Kind == Block) {
				t.Errorf("%q, %s, current client: got %s/%s, want %s", class, col.name, current.Kind, current.Reason, want)
			}
			if want != Allow && current.Notice == nil {
				t.Errorf("%q, %s: a %s carries no notice", class, col.name, want)
			}

			outdated := Evaluate(s, facts(class, "1.3.8"))
			wantKind, wantReason := Block, ReasonClientOutdated
			switch {
			case want == Block:
				wantReason = ReasonMaintenance
			case NeverGated(class):
				wantKind, wantReason = want, ""
			}
			if outdated.Kind != wantKind || outdated.Reason != wantReason {
				t.Errorf("%q, %s, outdated client: got %s/%s, want %s/%s", class, col.name, outdated.Kind, outdated.Reason, wantKind, wantReason)
			}

			staff := facts(class, "1.3.8")
			staff.Staff = true
			if d := Evaluate(s, staff); d.Kind != Allow {
				t.Errorf("%q, %s, staff: got %s/%s, want allow", class, col.name, d.Kind, d.Reason)
			}
		}
	}
}
