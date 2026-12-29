package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/store"
)

type fakeAudit struct{ rows []store.Imbalance }

func (f fakeAudit) Reconcile(context.Context) ([]store.Imbalance, error) { return f.rows, nil }

// TestAdminReconciliationJSONKeys pins the wire shape the admin UI reads: snake_case keys, the
// owning player on a player account, and an explicit null on a system account.
func TestAdminReconciliationJSONKeys(t *testing.T) {
	account := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789a1")
	sysAccount := uuid.MustParse("018f4a3e-1c2d-7abc-8def-0123456789a2")
	player := playerID
	h := AdminReconciliation(Deps{Audit: fakeAudit{rows: []store.Imbalance{
		{AccountID: account, PlayerID: &player, OwnerKind: "player", Currency: "coin", Cached: 125, Entries: 100, Reason: "r1"},
		{AccountID: sysAccount, OwnerKind: "system:faucet", Currency: "coin", Cached: 0, Entries: -5, Reason: "r2"},
	}}})
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", rec.Code, rec.Body)
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		t.Fatalf("body: %v", err)
	}
	if got := keys(top); !reflect.DeepEqual(got, []string{"count", "imbalances"}) {
		t.Fatalf("top-level keys = %v, want [count imbalances]", got)
	}
	var rows []map[string]any
	if err := json.Unmarshal(top["imbalances"], &rows); err != nil {
		t.Fatalf("imbalances: %v", err)
	}
	want := []string{"account_id", "cached", "currency", "entries", "owner_kind", "player_id", "reason"}
	for i, row := range rows {
		got := make([]string, 0, len(row))
		for k := range row {
			got = append(got, k)
		}
		sort.Strings(got)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("row %d keys = %v, want %v", i, got, want)
		}
	}
	if rows[0]["player_id"] != player.String() || rows[0]["account_id"] != account.String() {
		t.Errorf("row 0 = %v, want player_id and account_id as strings", rows[0])
	}
	if rows[0]["cached"] != float64(125) || rows[0]["entries"] != float64(100) {
		t.Errorf("row 0 numbers = %v", rows[0])
	}
	if v, present := rows[1]["player_id"]; !present || v != nil {
		t.Errorf("system account player_id = %v (present %v), want explicit null", v, present)
	}
}

func keys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
