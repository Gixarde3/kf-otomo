package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/auth/internal/api"
	"github.com/otomo-live/otomo/services/auth/internal/pepper"
	"github.com/otomo-live/otomo/services/auth/internal/store"
	"github.com/otomo-live/otomo/services/auth/internal/token"
)

// fakeAccounts hands out one stable UUID per (method, externalID), like the real
// find-or-create, and records what it was asked for. A binding held under the legacy
// form is moved to the new form on lookup, as the store does.
type fakeAccounts struct {
	mu     sync.Mutex
	ids    map[string]string
	calls  []string // method + "/" + externalID
	legacy []string // the legacy external_id of each call, "" when the lookup was off
	err    error
	fixed  string // when set, returned for every binding
}

func (f *fakeAccounts) FindOrCreateAccountWithLegacy(_ context.Context, method, externalID, legacyExternalID string) (string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, method+"/"+externalID)
	f.legacy = append(f.legacy, legacyExternalID)
	if f.err != nil {
		return "", false, f.err
	}
	if f.fixed != "" {
		return f.fixed, false, nil
	}
	if f.ids == nil {
		f.ids = map[string]string{}
	}
	key := method + "/" + externalID
	if old := method + "/" + legacyExternalID; legacyExternalID != "" && f.ids[key] == "" && f.ids[old] != "" {
		f.ids[key] = f.ids[old]
		delete(f.ids, old)
	}
	_, known := f.ids[key]
	if !known {
		f.ids[key] = uuid.New().String()
	}
	return f.ids[key], !known, nil
}

// fakeLogins is the login transaction over the two fakes, in the store's order:
// resolve the binding, start the refresh family, write the ok event. It keeps every
// audit row, including the ones recorded on their own.
type fakeLogins struct {
	accounts *fakeAccounts
	refresh  *fakeRefresh

	mu     sync.Mutex
	events []store.LoginEvent
}

func (f *fakeLogins) Login(ctx context.Context, in store.LoginInput) (store.LoginResult, error) {
	id, created, err := f.accounts.FindOrCreateAccountWithLegacy(ctx, in.Method, in.ExternalID, in.LegacyExternalID)
	if err != nil {
		return store.LoginResult{}, err
	}
	family, err := f.refresh.InsertRefreshToken(ctx, id, in.RefreshHash, in.RefreshExpiresAt)
	if err != nil {
		return store.LoginResult{}, err
	}
	ev := in.Event
	ev.AccountID, ev.Method, ev.Outcome, ev.CreatedAccount = id, in.Method, store.EventOK, created
	_ = f.RecordLoginEvent(ctx, ev)
	return store.LoginResult{AccountID: id, FamilyID: family, Created: created}, nil
}

func (f *fakeLogins) RecordLoginEvent(_ context.Context, ev store.LoginEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ev)
	return nil
}

func (f *fakeLogins) recorded() []store.LoginEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

type anonymousFixture struct {
	handler  http.HandlerFunc
	accounts *fakeAccounts
	refresh  *fakeRefresh
	logins   *fakeLogins
	pub      ed25519.PublicKey
	logs     *bytes.Buffer
}

func newAnonymousFixture(t *testing.T) *anonymousFixture {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	f := &anonymousFixture{accounts: &fakeAccounts{}, refresh: newFakeRefresh(), pub: pub, logs: &bytes.Buffer{}}
	f.logins = &fakeLogins{accounts: f.accounts, refresh: f.refresh}
	f.handler = api.Anonymous(api.AnonymousDeps{
		Logins:       f.logins,
		Pepper:       testPepper(t, 1),
		LegacyLookup: true,
		Issuer:       testSigner(priv),
		AccessTTL:    15 * time.Minute,
		RefreshTTL:   720 * time.Hour,
		Logger:       slog.New(slog.NewJSONHandler(f.logs, nil)),
	})
	return f
}

func (f *anonymousFixture) post(body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/auth/anonymous", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	f.handler.ServeHTTP(w, r)
	return w
}

// login posts a device login that must succeed and returns the token's subject.
func (f *anonymousFixture) login(t *testing.T, deviceID string) string {
	t.Helper()
	w := f.post(`{"device_id":"` + deviceID + `"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s; want 200", w.Code, w.Body)
	}
	body := decodeLogin(t, w)
	if body.RefreshToken == "" {
		t.Error("login returned no refresh_token")
	}
	return subjectOf(t, f.pub, body.AccessToken)
}

// loginBody is the success shape shared by /auth/anonymous and /auth/refresh.
type loginBody struct {
	SchemaVersion int    `json:"schema_version"`
	AccessToken   string `json:"access_token"`
	ExpiresIn     int64  `json:"expires_in"`
	RefreshToken  string `json:"refresh_token"`
}

// decodeLogin decodes a login or refresh body and checks every field whose value is
// fixed by the contract, including the exact key set: no field may be added or
// dropped without the docs and schema_version saying so.
func decodeLogin(t *testing.T, w *httptest.ResponseRecorder) loginBody {
	t.Helper()
	var body loginBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode %s: %v", w.Body, err)
	}
	if body.ExpiresIn != 900 {
		t.Errorf("expires_in = %d, want 900", body.ExpiresIn)
	}
	if body.SchemaVersion != 1 {
		t.Errorf("schema_version = %d, want 1", body.SchemaVersion)
	}
	// Tokens only: the services hand-off was dropped (D2), so a "services" key coming
	// back would be a regression, not an extra.
	var top map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &top); err != nil {
		t.Fatal(err)
	}
	if got := keys(top); got != "access_token,expires_in,refresh_token,schema_version" {
		t.Errorf("top-level keys = %s, want the four token fields and nothing else", got)
	}
	return body
}

func keys(m map[string]json.RawMessage) string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return strings.Join(out, ",")
}

// subjectOf verifies an access token against pub with the player domain's rules and
// returns its sub.
func subjectOf(t *testing.T, pub ed25519.PublicKey, access string) string {
	t.Helper()
	claims := &jwt.RegisteredClaims{}
	if _, err := jwt.ParseWithClaims(access, claims,
		func(*jwt.Token) (any, error) { return pub, nil },
		jwt.WithValidMethods([]string{"EdDSA"}),
		jwt.WithIssuer("https://auth.otomo.internal"),
		jwt.WithAudience("otomo:player"),
		jwt.WithExpirationRequired(),
	); err != nil {
		t.Fatalf("access token does not verify: %v", err)
	}
	return claims.Subject
}

func testSigner(priv ed25519.PrivateKey) *token.Signer {
	return &token.Signer{
		Kid: "test", PrivateKey: priv,
		Issuer: "https://auth.otomo.internal", Audience: "otomo:player",
		TTL: 15 * time.Minute,
	}
}

// newDeviceID is what the SDK generates: 32 random bytes as base64url.
func newDeviceID(t *testing.T) string {
	t.Helper()
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}

func TestAnonymousIssuesATokenForTheDeviceAccount(t *testing.T) {
	f := newAnonymousFixture(t)
	device := newDeviceID(t)

	w := f.post(`{"device_id":"` + device + `"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s; want 200", w.Code, w.Body)
	}
	if got := w.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	sub := f.login(t, device)
	if want := f.accounts.ids["device/"+wantExternalID(1, device)]; sub != want {
		t.Errorf("sub = %q, want the store's account id %q", sub, want)
	}

	// Each login starts its own refresh family, owned by the same account, with the
	// 30-day expiry, and stores only the token's hash.
	body := decodeLogin(t, w)
	row, ok := f.refresh.lookup(body.RefreshToken)
	if !ok {
		t.Fatal("the returned refresh_token was not stored")
	}
	if row.account != sub {
		t.Errorf("refresh token belongs to %q, want %q", row.account, sub)
	}
	if d := time.Until(row.expires); d < 719*time.Hour || d > 721*time.Hour {
		t.Errorf("refresh token expires in %v, want about 720h", d)
	}
	if len(f.refresh.families()) != 2 {
		t.Errorf("two logins made %d refresh families, want 2", len(f.refresh.families()))
	}

	// The store is keyed on the peppered HMAC, never the device_id itself.
	for _, call := range f.accounts.calls {
		if strings.Contains(call, device) {
			t.Errorf("the raw device_id reached the store: %q", call)
		}
		if call != "device/"+wantExternalID(1, device) {
			t.Errorf("store called with %q, want device/hmac2:<hex hmac>", call)
		}
	}
}

func TestAnonymousSameDeviceGetsTheSameSubject(t *testing.T) {
	f := newAnonymousFixture(t)
	a, b := newDeviceID(t), newDeviceID(t)

	first, second := f.login(t, a), f.login(t, a)
	if first != second {
		t.Errorf("same device_id produced two subjects: %q and %q", first, second)
	}
	if other := f.login(t, b); other == first {
		t.Errorf("two different device_ids share the subject %q", other)
	}
}

// sdkAlphabet is base64url. degenerateID builds a 43-character id from its first n
// characters, cycled, so a test can choose the distinct count exactly.
const sdkAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

func cycledID(n, length int) string {
	var b strings.Builder
	for i := 0; i < length; i++ {
		b.WriteByte(sdkAlphabet[i%n])
	}
	return b.String()
}

func TestAnonymousAcceptsTheShippedSDKDeviceIDAndItsV1Form(t *testing.T) {
	f := newAnonymousFixture(t)
	f.login(t, newDeviceID(t))
	f.login(t, "v1_"+newDeviceID(t))
	// The floor's edges: exactly 12 distinct characters, and one character exactly
	// 16 times, are both admitted.
	f.login(t, cycledID(12, 43))
	f.login(t, strings.Repeat("_", 16)+cycledID(27, 27))
	// A plain 43-character id that happens to start with the prefix is a plain id.
	f.login(t, "v1_"+cycledID(40, 40))
}

func TestAnonymousRefusesDeviceIDsOutsideTheAdmissionRules(t *testing.T) {
	for name, id := range map[string]string{
		"42 characters":                newDeviceID(t)[:42],
		"44 characters":                newDeviceID(t) + "A",
		"43 identical characters":      strings.Repeat("a", 43),
		"11 distinct characters":       cycledID(11, 43),
		"one character 17 times":       strings.Repeat("_", 17) + cycledID(26, 26),
		"the old 22-character minimum": strings.Repeat("a", 22),
		"v1_ with a 42-character body": "v1_" + newDeviceID(t)[:42],
		"v1_ with a degenerate body":   "v1_" + strings.Repeat("a", 43),
		"another version prefix":       "v2_" + newDeviceID(t),
		"standard base64 alphabet":     newDeviceID(t)[:42] + "+",
		"padding":                      newDeviceID(t)[:42] + "=",
		"empty":                        "",
	} {
		t.Run(name, func(t *testing.T) {
			f := newAnonymousFixture(t)
			w := f.post(`{"device_id":"` + id + `"}`)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body %s; want 400", w.Code, w.Body)
			}
			if code := errorCode(t, w); code != "invalid_device_id" {
				t.Errorf("code = %q, want invalid_device_id", code)
			}
			if len(f.accounts.calls) != 0 {
				t.Errorf("a refused device_id reached the store: %v", f.accounts.calls)
			}
			if len(f.refresh.families()) != 0 {
				t.Error("a refused device_id started a refresh family")
			}
		})
	}
}

func TestAnonymousRefusalLogsTheLengthAndTheCheckButNotTheValue(t *testing.T) {
	f := newAnonymousFixture(t)
	id := strings.Repeat("_", 17) + cycledID(26, 26)
	if w := f.post(`{"device_id":"` + id + `"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
	var line struct {
		Msg    string `json:"msg"`
		Length int    `json:"length"`
		Check  string `json:"check"`
	}
	if err := json.Unmarshal(f.logs.Bytes(), &line); err != nil {
		t.Fatalf("log line %q: %v", f.logs, err)
	}
	if line.Msg != "invalid_device_id" || line.Length != 43 || line.Check != "repeated_character" {
		t.Errorf("log line = %+v, want invalid_device_id, length 43, repeated_character", line)
	}
	if strings.Contains(f.logs.String(), id) {
		t.Error("the refused device_id was logged")
	}
}

func TestAnonymousRejectsBadBodiesWithValidationFailed(t *testing.T) {
	valid := strings.Repeat("a", 43)
	for name, body := range map[string]string{
		"empty body":          "",
		"not JSON":            "device_id=" + valid,
		"JSON null":           "null",
		"JSON array":          `["` + valid + `"]`,
		"missing field":       `{}`,
		"null device_id":      `{"device_id":null}`,
		"number":              `{"device_id":12345678901234567890123}`,
		"trailing object":     `{"device_id":"` + valid + `"}{"device_id":"` + valid + `"}`,
		"trailing garbage":    `{"device_id":"` + valid + `"} x`,
		"body over 4 KiB":     `{"device_id":"` + valid + `"` + strings.Repeat(" ", 5000) + `}`,
		"unterminated object": `{"device_id":"` + valid + `"`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newAnonymousFixture(t)
			w := f.post(body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body %s; want 400", w.Code, w.Body)
			}
			if code := errorCode(t, w); code != "validation_failed" {
				t.Errorf("code = %q, want validation_failed", code)
			}
			if len(f.accounts.calls) != 0 {
				t.Errorf("the store was called for an invalid body: %v", f.accounts.calls)
			}
		})
	}
}

// TestAnonymousRejectsBadDeviceIDValuesWithInvalidDeviceID holds the value-level
// cases that used to answer validation_failed: the body is the documented shape, so
// 01-auth §5.7 gives them invalid_device_id. Same status, same "nothing stored".
func TestAnonymousRejectsBadDeviceIDValuesWithInvalidDeviceID(t *testing.T) {
	for name, body := range map[string]string{
		"empty device_id": `{"device_id":""}`,
		"21 characters":   `{"device_id":"` + strings.Repeat("a", 21) + `"}`,
		"129 characters":  `{"device_id":"` + strings.Repeat("a", 129) + `"}`,
		"plus sign":       `{"device_id":"` + strings.Repeat("a", 30) + `+"}`,
		"slash":           `{"device_id":"` + strings.Repeat("a", 30) + `/"}`,
		"padding":         `{"device_id":"` + strings.Repeat("a", 30) + `="}`,
		"space":           `{"device_id":"` + strings.Repeat("a", 15) + " " + strings.Repeat("a", 15) + `"}`,
		"non-ASCII":       `{"device_id":"` + strings.Repeat("a", 30) + `é"}`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newAnonymousFixture(t)
			w := f.post(body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body %s; want 400", w.Code, w.Body)
			}
			if code := errorCode(t, w); code != "invalid_device_id" {
				t.Errorf("code = %q, want invalid_device_id", code)
			}
			if len(f.accounts.calls) != 0 {
				t.Errorf("the store was called for an invalid body: %v", f.accounts.calls)
			}
		})
	}
}

func TestAnonymousStoreFailureIsAnOpaque500(t *testing.T) {
	f := newAnonymousFixture(t)
	f.accounts.err = errors.New(`duplicate key value violates "identity_binding_pkey"`)
	device := newDeviceID(t)

	w := f.post(`{"device_id":"` + device + `"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if code := errorCode(t, w); code != "internal_error" {
		t.Errorf("code = %q, want internal_error", code)
	}
	if strings.Contains(w.Body.String(), "identity_binding") {
		t.Errorf("the store error leaked into the response: %s", w.Body)
	}
	if !strings.Contains(f.logs.String(), "identity_binding") {
		t.Error("the store error was not logged")
	}
	if strings.Contains(f.logs.String(), device) {
		t.Error("the device_id was logged")
	}
}

func TestAnonymousRefusesToIssueForANonUUIDAccount(t *testing.T) {
	f := newAnonymousFixture(t)
	f.accounts.fixed = "not-a-uuid"

	w := f.post(`{"device_id":"` + newDeviceID(t) + `"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if strings.Contains(w.Body.String(), "access_token") {
		t.Errorf("a token was issued for a non-UUID subject: %s", w.Body)
	}
}

func hexSHA256(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// testPepper is a fixed 32-byte pepper; seed picks which one, so a test can compare two.
func testPepper(t *testing.T, seed byte) *pepper.Pepper {
	t.Helper()
	p, err := pepper.FromBytes(bytes.Repeat([]byte{seed}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// wantExternalID is 01-auth §5.4 computed independently of the handler:
// "hmac2:" + hex(HMAC-SHA256(pepper, "device:" || device_id)).
func wantExternalID(seed byte, deviceID string) string {
	mac := hmac.New(sha256.New, bytes.Repeat([]byte{seed}, 32))
	mac.Write([]byte("device:" + deviceID))
	return "hmac2:" + hex.EncodeToString(mac.Sum(nil))
}

// loginWith runs one login through a handler built with its own store and pepper,
// and returns that store.
func loginWith(t *testing.T, seed byte, legacyLookup bool, device string) *fakeAccounts {
	t.Helper()
	accounts := &fakeAccounts{}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	h := api.Anonymous(api.AnonymousDeps{
		Logins: &fakeLogins{accounts: accounts, refresh: newFakeRefresh()}, Pepper: testPepper(t, seed), LegacyLookup: legacyLookup,
		Issuer:    testSigner(priv),
		AccessTTL: 15 * time.Minute, RefreshTTL: time.Hour,
	})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/auth/anonymous",
		strings.NewReader(`{"device_id":"`+device+`"}`)))
	if w.Code != http.StatusOK {
		t.Fatalf("login with pepper %d: status %d %s", seed, w.Code, w.Body)
	}
	return accounts
}

func TestDeviceExternalIDIsThePepperedHMACWithItsPrefix(t *testing.T) {
	device := newDeviceID(t)
	got := strings.TrimPrefix(loginWith(t, 1, true, device).calls[0], "device/")
	if !regexp.MustCompile(`^hmac2:[0-9a-f]{64}$`).MatchString(got) {
		t.Fatalf("external_id = %q, want hmac2: and 64 hex characters", got)
	}
	if got != wantExternalID(1, device) {
		t.Errorf("external_id = %q, want HMAC-SHA256(pepper, \"device:\" || device_id)", got)
	}
	if strings.TrimPrefix(got, "hmac2:") == hexSHA256(device) {
		t.Error("external_id is the bare SHA-256 of the device_id")
	}
}

func TestTwoPeppersGiveOneDeviceTwoExternalIDs(t *testing.T) {
	device := newDeviceID(t)
	a := loginWith(t, 1, true, device).calls[0]
	b := loginWith(t, 2, true, device).calls[0]
	if a == b {
		t.Errorf("two peppers produced the same external_id %q", a)
	}
}

func TestV1PrefixedDeviceIDIsHashedAsReceived(t *testing.T) {
	f := newAnonymousFixture(t)
	body := newDeviceID(t)
	plain, prefixed := f.login(t, body), f.login(t, "v1_"+body)
	if plain == prefixed {
		t.Error("an id and its v1_ form resolved to one account; the prefix must be hashed too")
	}
	if got := strings.TrimPrefix(f.accounts.calls[1], "device/"); got != wantExternalID(1, "v1_"+body) {
		t.Errorf("v1_ id external_id = %q, want the HMAC of the whole value, prefix included", got)
	}
}

func TestLegacyFormIsOfferedToTheStoreOnlyWhileLegacyLookupIsOn(t *testing.T) {
	for _, on := range []bool{true, false} {
		device := newDeviceID(t)
		want := ""
		if on {
			want = hexSHA256(device)
		}
		if got := loginWith(t, 1, on, device).legacy[0]; got != want {
			t.Errorf("legacy lookup %v: legacy external_id = %q, want %q", on, got, want)
		}
	}
}

func TestALegacyBindingKeepsItsSubjectAfterThePepperLands(t *testing.T) {
	const legacyAccount = "5b0f2b5e-4c2a-4c6e-9a47-0d2b9f1d6a11"
	f := newAnonymousFixture(t)
	device := newDeviceID(t)
	// A row written before this change: keyed on the bare SHA-256.
	f.accounts.ids = map[string]string{"device/" + hexSHA256(device): legacyAccount}

	if sub := f.login(t, device); sub != legacyAccount {
		t.Errorf("legacy login gave sub %q, want the legacy account", sub)
	}
	if _, still := f.accounts.ids["device/"+hexSHA256(device)]; still {
		t.Error("the legacy binding was not rewritten")
	}
	if f.accounts.ids["device/"+wantExternalID(1, device)] != legacyAccount {
		t.Error("the binding was not moved to the hmac2 form")
	}
}
