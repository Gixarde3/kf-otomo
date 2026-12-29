package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/entitlement"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

var adminNow = time.Date(2026, 11, 4, 12, 0, 0, 0, time.UTC)

func adminRules(t *testing.T, itemAttrs string) *rules.Set {
	t.Helper()
	extra := ""
	if itemAttrs != "" {
		extra = `,"item_attrs":` + itemAttrs
	}
	set, err := rules.Load(map[string][]byte{rules.NamespaceRules: []byte(
		`{"currencies":["coin"],"items":[{"id":"card","stackable":false}],` +
			`"classes":{"c":[{"currency":"coin","amount":1}]},` +
			`"entitlements":{` +
			`"plain":{},` +
			`"rush":{"early_claim":{"cost":[{"currency":"coin","amount":40}],"per":"1h"}},` +
			`"rush.once":{"early_claim":{"cost":[{"currency":"coin","amount":70}]}}}` + extra + `}`)}, "1", "test")
	if err != nil {
		t.Fatalf("rules.Load: %v", err)
	}
	return set
}

// adminDeps wires the real early-claim pricing (store.PriceOf needs no database) over a fake list.
func adminDeps(t *testing.T, rows []entitlement.Entitlement) (Deps, *fakeEntitlements) {
	t.Helper()
	set := adminRules(t, "")
	f := &fakeEntitlements{rows: rows}
	ent := store.NewEntitlements(nil, func() *rules.Set { return set }, nil).WithClock(func() time.Time { return adminNow })
	return Deps{Entitlements: f, EarlyClaims: ent, Rules: func() *rules.Set { return set }}, f
}

func adminRoute(t *testing.T, path string) Route {
	t.Helper()
	for _, rt := range Routes() {
		if rt.Path == path {
			return rt
		}
	}
	t.Fatalf("no route %s", path)
	return Route{}
}

func TestAdminEntitlementsRouteIsStaffViewer(t *testing.T) {
	rt := adminRoute(t, AdminPrefix+"/players/{id}/entitlements")
	if rt.Method != http.MethodGet || rt.Group != GroupStaff || rt.MinRole != auth.RoleViewer {
		t.Fatalf("route = %+v, want a staff GET at viewer", rt)
	}
	if _, ok := Handlers(Deps{})[rt.Pattern()]; !ok {
		t.Errorf("no handler bound to %s", rt.Pattern())
	}
}

func TestAdminEntitlementsShapeAndPrices(t *testing.T) {
	later := adminNow.Add(90 * time.Minute)
	claimed := adminNow.Add(-time.Hour)
	mk := func(kind string, at time.Time, claimedAt *time.Time, meta string) entitlement.Entitlement {
		return entitlement.Entitlement{
			ID: uuid.New(), PlayerID: playerID, Kind: kind, Rule: "c", Source: "src",
			AvailableAt: at, ClaimedAt: claimedAt, Meta: json.RawMessage(meta), CreatedAt: adminNow.Add(-2 * time.Hour),
		}
	}
	rows := []entitlement.Entitlement{
		mk("rush", later, nil, `{"k":1}`),
		mk("rush.once", later, nil, ``),
		mk("plain", later, nil, `{}`),
		mk("rush", adminNow.Add(-time.Minute), nil, `{}`), // due: free
		mk("rush", later, &claimed, `{}`),                 // claimed: no price
	}
	d, f := adminDeps(t, rows)
	rt := adminRoute(t, AdminPrefix+"/players/{id}/entitlements")
	rec := serveRoute(t, rt.Pattern(), AdminEntitlements(d), http.MethodGet,
		AdminPrefix+"/players/"+playerID.String()+"/entitlements", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if f.gotPlayer != playerID || f.gotInclude {
		t.Errorf("list asked for %s include=%t, want the path's player, open rows only", f.gotPlayer, f.gotInclude)
	}
	var got struct {
		PlayerID     uuid.UUID                    `json:"player_id"`
		Entitlements []map[string]json.RawMessage `json:"entitlements"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.PlayerID != playerID || len(got.Entitlements) != 5 {
		t.Fatalf("body = %s", rec.Body.String())
	}
	for _, key := range []string{"id", "kind", "class", "source", "available_at", "claimed_at", "meta", "created_at"} {
		if _, ok := got.Entitlements[0][key]; !ok {
			t.Errorf("row has no %q: %v", key, got.Entitlements[0])
		}
	}
	if _, ok := got.Entitlements[0]["rule"]; ok {
		t.Error("row still carries the store's field name rule")
	}
	if _, ok := got.Entitlements[0]["player_id"]; ok {
		t.Error("row repeats the player id the envelope states")
	}
	price := func(i int) string { return string(got.Entitlements[i]["early_claim_price"]) }
	if price(0) != `{"cost":[{"currency":"coin","amount":80}]}` { // 90 min at 40 per hour
		t.Errorf("per-step price = %s", price(0))
	}
	if price(1) != `{"cost":[{"currency":"coin","amount":70}]}` {
		t.Errorf("flat price = %s", price(1))
	}
	if price(2) != "" {
		t.Errorf("a kind without an early claim has price %s", price(2))
	}
	if price(3) != `{"cost":[]}` {
		t.Errorf("a due row's price = %s, want an empty cost", price(3))
	}
	if price(4) != "" {
		t.Errorf("a claimed row has price %s", price(4))
	}
	if string(got.Entitlements[1]["meta"]) != `{}` {
		t.Errorf("empty meta = %s, want {}", got.Entitlements[1]["meta"])
	}
	if string(got.Entitlements[0]["meta"]) != `{"k":1}` {
		t.Errorf("meta = %s, want the caller's bytes", got.Entitlements[0]["meta"])
	}
	if string(got.Entitlements[4]["claimed_at"]) == "null" {
		t.Error("a claimed row lost claimed_at")
	}
	if string(got.Entitlements[0]["claimed_at"]) != "null" {
		t.Errorf("an open row's claimed_at = %s, want null", got.Entitlements[0]["claimed_at"])
	}
}

func TestAdminEntitlementsIncludeClaimedAndEmpty(t *testing.T) {
	rt := adminRoute(t, AdminPrefix+"/players/{id}/entitlements")
	url := AdminPrefix + "/players/" + playerID.String() + "/entitlements"
	d, f := adminDeps(t, nil)

	rec := serveRoute(t, rt.Pattern(), AdminEntitlements(d), http.MethodGet, url+"?include_claimed=true", "", nil)
	if rec.Code != http.StatusOK || !f.gotInclude {
		t.Fatalf("include_claimed=true: %d include=%t", rec.Code, f.gotInclude)
	}
	if !contains(rec.Body.String(), `"entitlements":[]`) {
		t.Errorf("an empty list must be [] and not null: %s", rec.Body.String())
	}
	rec = serveRoute(t, rt.Pattern(), AdminEntitlements(d), http.MethodGet, url+"?include_claimed=maybe", "", nil)
	if rec.Code != http.StatusBadRequest || errorCode(t, rec) != "invalid_request" {
		t.Errorf("bad flag: %d %s", rec.Code, rec.Body.String())
	}
	rec = serveRoute(t, rt.Pattern(), AdminEntitlements(d), http.MethodGet, AdminPrefix+"/players/not-a-uuid/entitlements", "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("bad id: %d", rec.Code)
	}
	failing, _ := adminDeps(t, nil)
	failing.Entitlements = &fakeEntitlements{err: entitlement.ErrInvalidRequest}
	rec = serveRoute(t, rt.Pattern(), AdminEntitlements(failing), http.MethodGet, url, "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("store refusal: %d", rec.Code)
	}
}

func TestAdminPlayerCarriesTheDeclaredItemAttrs(t *testing.T) {
	rt := adminRoute(t, AdminPrefix+"/players/{id}")
	read := func(set *rules.Set) []map[string]any {
		d := Deps{Ledger: &fakeLedger{}, Rules: func() *rules.Set { return set }}
		rec := serveRoute(t, rt.Pattern(), AdminPlayer(d), http.MethodGet, AdminPrefix+"/players/"+playerID.String(), "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		var body struct {
			ItemAttrs []map[string]any `json:"item_attrs"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.ItemAttrs
	}

	declared := read(adminRules(t, `{"wear":{"type":"integer","min":0,"max":9,"description":"worn down"},"ready_at":{"type":"timestamp"},"open":{"type":"integer"}}`))
	if len(declared) != 3 || declared[0]["name"] != "open" || declared[1]["name"] != "ready_at" || declared[2]["name"] != "wear" {
		t.Fatalf("declared = %v, want the three names sorted", declared)
	}
	if _, ok := declared[0]["min"]; ok {
		t.Errorf("an undeclared bound is reported: %v", declared[0])
	}
	if declared[1]["type"] != "timestamp" || declared[2]["type"] != "integer" || declared[2]["min"] != float64(0) || declared[2]["max"] != float64(9) || declared[2]["description"] != "worn down" {
		t.Errorf("declared = %v", declared)
	}

	// None declared: the default three, exactly as the items carry them.
	def := read(adminRules(t, ""))
	if len(def) != 3 || def[0]["name"] != "available_at" || def[1]["name"] != "counter" || def[2]["name"] != "level" {
		t.Errorf("default = %v", def)
	}
	// An explicitly empty declaration is no attributes, and an array rather than null.
	if none := read(adminRules(t, `{}`)); none == nil || len(none) != 0 {
		t.Errorf("empty declaration = %v, want []", none)
	}
}
