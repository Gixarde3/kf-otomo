package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/purchases"
)

func call(t *testing.T, h http.Handler, method, path, body string, id *auth.Identity) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if id != nil {
		req = req.WithContext(auth.WithIdentity(req.Context(), id))
	}
	rec := httptest.NewRecorder()
	mux := http.NewServeMux()
	mux.Handle(method+" "+path, h)
	mux.ServeHTTP(rec, req)
	return rec
}

func codeOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var b struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &b)
	return b.Error.Code
}

// TestPurchaseRoutesWithoutStores: a deployment with no store configured answers the catalogue and
// the lists empty, and a submission or a webhook store_not_configured.
func TestPurchaseRoutesWithoutStores(t *testing.T) {
	player := &auth.Identity{Subject: uuid.New()}
	d := Deps{}
	rec := call(t, PlayerStoreProducts(d), "GET", "/p", "", player)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"products":[]`) || !strings.Contains(rec.Body.String(), `"stores":[]`) {
		t.Errorf("products: %d %s", rec.Code, rec.Body)
	}
	rec = call(t, PlayerPurchases(d), "GET", "/p", "", player)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"purchases":[]`) {
		t.Errorf("list: %d %s", rec.Code, rec.Body)
	}
	rec = call(t, PlayerPurchaseVerify(d), "POST", "/p", `{"store":"apple","signed_transaction":"x"}`, player)
	if rec.Code != 404 || codeOf(t, rec) != "store_not_configured" {
		t.Errorf("verify: %d %s", rec.Code, rec.Body)
	}
	rec = call(t, WebhookApple(d), "POST", "/p", `{}`, nil)
	if rec.Code != 404 || codeOf(t, rec) != "store_not_configured" {
		t.Errorf("webhook: %d %s", rec.Code, rec.Body)
	}
}

// TestPurchaseVerifyValidates: the body is checked before any store is asked.
func TestPurchaseVerifyValidates(t *testing.T) {
	player := &auth.Identity{Subject: uuid.New()}
	d := Deps{Purchases: purchases.New(nil, nil, nil)}
	for body, code := range map[string]string{
		`{"store":"apple"}`:                   "invalid_request",
		`{"store":"google","product_id":"x"}`: "invalid_request",
		`{"store":"steam"}`:                   "invalid_request",
		`{"store":"apple","amount":1}`:        "invalid_body",
	} {
		rec := call(t, PlayerPurchaseVerify(d), "POST", "/p", body, player)
		if rec.Code != 400 || codeOf(t, rec) != code {
			t.Errorf("%s: %d %s", body, rec.Code, rec.Body)
		}
	}
	rec := call(t, PlayerPurchaseVerify(d), "POST", "/p", `{"store":"apple","signed_transaction":"x"}`, player)
	if rec.Code != 404 || codeOf(t, rec) != "store_not_configured" {
		t.Errorf("unconfigured apple: %d %s", rec.Code, rec.Body)
	}
}

// TestStaffPurchaseActionNeedsAReason: a refund or regrant with no reason is refused before
// anything is read.
func TestStaffPurchaseActionNeedsAReason(t *testing.T) {
	staff := &auth.Identity{Actor: "a1"}
	for _, h := range []http.Handler{AdminPurchaseRefund(Deps{}), AdminPurchaseRegrant(Deps{})} {
		req := httptest.NewRequest("POST", "/api/admin/economy/purchases/"+uuid.New().String()+"/refund", strings.NewReader(`{"reason":"  "}`))
		req = req.WithContext(auth.WithIdentity(req.Context(), staff))
		rec := httptest.NewRecorder()
		mux := http.NewServeMux()
		mux.Handle("POST /api/admin/economy/purchases/{id}/refund", h)
		mux.ServeHTTP(rec, req)
		if rec.Code != 400 || codeOf(t, rec) != "missing_reason" {
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
	}
}
