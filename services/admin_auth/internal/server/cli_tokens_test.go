package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/admin_auth/internal/mfa"
)

// The agent hand-off token endpoints (/api/admin/auth/cli-tokens) and how such a token
// behaves on /admin-auth/me and the in-service role gate.

type cliTokenWire struct {
	ID        string     `json:"id"`
	UserID    string     `json:"user_id"`
	Agent     string     `json:"agent"`
	Role      string     `json:"role"`
	Status    string     `json:"status"`
	ExpiresAt time.Time  `json:"expires_at"`
	RevokedAt *time.Time `json:"revoked_at"`
	Current   bool       `json:"current"`
	Token     string     `json:"token"`
	TokenType string     `json:"token_type"`
	ExpiresIn int64      `json:"expires_in"`
}

type meWire struct {
	ID    string   `json:"id"`
	Roles []string `json:"roles"`
	Token *struct {
		ID    string `json:"id"`
		CLI   bool   `json:"cli"`
		Agent string `json:"agent"`
		Role  string `json:"role"`
	} `json:"token"`
}

// stepCode returns the TOTP for the step n windows away from the env's frozen clock.
// Validate accepts -1..+1, and the replay guard needs each use on a later step, so a
// test that mints several times walks n = -1, 0, 1.
func (e *mfaEnv) stepCode(secret []byte, n int) string {
	return mfa.Code(secret, e.now.Add(time.Duration(n)*30*time.Second), 6)
}

func mint(t *testing.T, env *mfaEnv, bearer, body string) (int, cliTokenWire, string) {
	t.Helper()
	status, _, raw := postJSON(t, env.h.public, "/api/admin/auth/cli-tokens", bearer, body)
	var got cliTokenWire
	if status == http.StatusCreated {
		if err := json.Unmarshal([]byte(raw), &got); err != nil {
			t.Fatalf("mint body %q: %v", raw, err)
		}
	}
	return status, got, raw
}

func errCode(t *testing.T, raw string) string {
	t.Helper()
	var body struct {
		Error struct {
			Code    string            `json:"code"`
			Details map[string]string `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(raw), &body)
	return body.Error.Code
}

func jwtPayload(t *testing.T, tok string) map[string]any {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q is not a JWS", tok)
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func cliMe(t *testing.T, env *mfaEnv, tok string) (int, meWire, string) {
	t.Helper()
	status, _, raw := accountReq(t, http.MethodGet, env.h.public, "/admin-auth/me", tok, nil, "")
	var got meWire
	_ = json.Unmarshal([]byte(raw), &got)
	return status, got, raw
}

func TestCLITokenMintCarriesTheCurrentRoleAndIsAudited(t *testing.T) {
	env := newMFAEnv(t)
	id, _, _, secret := env.staff(t, []string{"live_ops"}, true)
	browser := env.issueAccountToken(t, id, "MFA Staff", []string{"live_ops"})

	status, got, raw := mint(t, env, browser, fmt.Sprintf(`{"agent":"claude-code","code":%q}`, env.code(secret)))
	if status != http.StatusCreated {
		t.Fatalf("mint = %d %s", status, raw)
	}
	if got.Role != "live_ops" || got.Agent != "claude-code" || got.Status != "active" || got.TokenType != "Bearer" {
		t.Fatalf("mint body %+v", got)
	}
	if got.ExpiresIn != 3600 {
		t.Errorf("default ttl = %d s, want 3600", got.ExpiresIn)
	}
	claims := jwtPayload(t, got.Token)
	if claims["cli"] != true || claims["agent"] != "claude-code" || claims["jti"] != got.ID || claims["sub"] != id {
		t.Errorf("claims %v", claims)
	}
	if roles, _ := claims["roles"].([]any); len(roles) != 1 || roles[0] != "live_ops" {
		t.Errorf("roles claim %v", claims["roles"])
	}
	if name, _ := claims["name"].(string); !strings.Contains(name, "agent: claude-code") {
		t.Errorf("name claim %q does not carry the agent label", name)
	}
	if strings.Contains(raw, "secret") || strings.Contains(raw, "password") {
		t.Errorf("mint body leaks a credential field: %s", raw)
	}

	status, me, raw := cliMe(t, env, got.Token)
	if status != http.StatusOK || me.Token == nil || !me.Token.CLI || me.Token.Agent != "claude-code" || me.Token.Role != "live_ops" {
		t.Fatalf("/me with the cli token = %d %s", status, raw)
	}

	var n int
	if err := env.db.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_log WHERE action = 'cli_token.created' AND target = $1 AND actor_id = $2`,
		got.ID, id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit cli_token.created rows = %d, %v", n, err)
	}
}

func TestCLITokenMintRefusals(t *testing.T) {
	env := newMFAEnv(t)
	viewerID, _, _, viewerSecret := env.staff(t, []string{"viewer"}, true)
	viewer := env.issueAccountToken(t, viewerID, "Viewer", []string{"viewer"})
	plainID, _, _, _ := env.staff(t, []string{"live_ops"}, false)
	plain := env.issueAccountToken(t, plainID, "No MFA", []string{"live_ops"})

	cases := []struct {
		name, bearer, body string
		status             int
		code               string
	}{
		{"no bearer", "", `{"agent":"a","code":"000000"}`, 401, "missing_token"},
		{"viewer asks for admin", viewer, fmt.Sprintf(`{"agent":"a","role":"admin","code":%q}`, env.stepCode(viewerSecret, -1)), 403, "insufficient_role"},
		{"viewer asks for live_ops", viewer, fmt.Sprintf(`{"agent":"a","role":"live_ops","code":%q}`, env.stepCode(viewerSecret, -1)), 403, "insufficient_role"},
		{"unknown role", viewer, `{"agent":"a","role":"owner","code":"000000"}`, 400, "validation_failed"},
		{"bad agent label", viewer, `{"agent":"<script>","code":"000000"}`, 400, "validation_failed"},
		{"empty agent", viewer, `{"agent":"  ","code":"000000"}`, 400, "validation_failed"},
		{"ttl above the cap", viewer, `{"agent":"a","ttl_seconds":28801,"code":"000000"}`, 400, "validation_failed"},
		{"ttl below a minute", viewer, `{"agent":"a","ttl_seconds":5,"code":"000000"}`, 400, "validation_failed"},
		{"unknown field", viewer, `{"agent":"a","code":"000000","password":"x"}`, 400, "invalid_body"},
		{"no code", viewer, `{"agent":"a"}`, 400, "validation_failed"},
		{"wrong code", viewer, `{"agent":"a","code":"000000"}`, 422, "invalid_code"},
		{"no second factor", plain, `{"agent":"a","code":"123456"}`, 403, "mfa_required"},
	}
	for _, tc := range cases {
		status, _, raw := mint(t, env, tc.bearer, tc.body)
		if status != tc.status || errCode(t, raw) != tc.code {
			t.Errorf("%s: %d %s, want %d %s", tc.name, status, raw, tc.status, tc.code)
		}
	}

	// A viewer can mint a viewer token, and the same code cannot be replayed.
	code := env.stepCode(viewerSecret, 0)
	status, got, raw := mint(t, env, viewer, fmt.Sprintf(`{"agent":"a","code":%q}`, code))
	if status != http.StatusCreated || got.Role != "viewer" {
		t.Fatalf("viewer mint = %d %s", status, raw)
	}
	if status, _, raw := mint(t, env, viewer, fmt.Sprintf(`{"agent":"a","code":%q}`, code)); status != 422 {
		t.Errorf("replayed code = %d %s, want 422", status, raw)
	}

	// A CLI token cannot mint another token (no self-extension, no widening).
	status, _, raw = mint(t, env, got.Token, fmt.Sprintf(`{"agent":"b","code":%q}`, env.stepCode(viewerSecret, 1)))
	if status != http.StatusForbidden || errCode(t, raw) != "cli_token_not_allowed" {
		t.Errorf("cli token minting = %d %s", status, raw)
	}
}

func TestCLITokenScopedDownRoleIsEnforced(t *testing.T) {
	env := newMFAEnv(t)
	id, _, _, secret := env.staff(t, []string{"admin"}, true)
	browser := env.issueAccountToken(t, id, "Admin", []string{"admin"})

	status, viewerTok, raw := mint(t, env, browser, fmt.Sprintf(`{"agent":"reader","role":"viewer","code":%q}`, env.stepCode(secret, -1)))
	if status != http.StatusCreated || viewerTok.Role != "viewer" {
		t.Fatalf("scoped mint = %d %s", status, raw)
	}
	status, adminTok, raw := mint(t, env, browser, fmt.Sprintf(`{"agent":"writer","ttl_seconds":600,"code":%q}`, env.stepCode(secret, 0)))
	if status != http.StatusCreated || adminTok.Role != "admin" || adminTok.ExpiresIn != 600 {
		t.Fatalf("admin mint = %d %s", status, raw)
	}

	if status, _, raw := accountReq(t, http.MethodGet, env.h.public, "/api/admin/users", viewerTok.Token, nil, ""); status != http.StatusForbidden {
		t.Errorf("viewer-scoped token on an admin route = %d %s, want 403", status, raw)
	}
	if status, _, raw := accountReq(t, http.MethodGet, env.h.public, "/api/admin/users", adminTok.Token, nil, ""); status != http.StatusOK {
		t.Errorf("admin token on an admin route = %d %s, want 200", status, raw)
	}
	if _, me, _ := cliMe(t, env, viewerTok.Token); len(me.Roles) != 1 || me.Roles[0] != "viewer" {
		t.Errorf("/me for the scoped token reports roles %v, want the token's [viewer]", me.Roles)
	}

	// Listing every account's tokens needs the admin role the request acts with.
	if status, _, _ := accountReq(t, http.MethodGet, env.h.public, "/api/admin/auth/cli-tokens?all=1", viewerTok.Token, nil, ""); status != http.StatusForbidden {
		t.Errorf("viewer-scoped ?all=1 = %d, want 403", status)
	}
	if status, _, _ := accountReq(t, http.MethodGet, env.h.public, "/api/admin/auth/cli-tokens?all=1", adminTok.Token, nil, ""); status != http.StatusOK {
		t.Errorf("admin ?all=1 = %d, want 200", status)
	}
}

func TestCLITokenListAndRevoke(t *testing.T) {
	env := newMFAEnv(t)
	id, _, _, secret := env.staff(t, []string{"live_ops"}, true)
	browser := env.issueAccountToken(t, id, "Owner", []string{"live_ops"})
	otherID, _, _, otherSecret := env.staff(t, []string{"live_ops"}, true)
	other := env.issueAccountToken(t, otherID, "Other", []string{"live_ops"})

	_, tok, _ := mint(t, env, browser, fmt.Sprintf(`{"agent":"one","code":%q}`, env.code(secret)))
	if tok.Token == "" {
		t.Fatal("mint failed")
	}
	_, otherTok, _ := mint(t, env, other, fmt.Sprintf(`{"agent":"two","code":%q}`, env.code(otherSecret)))

	status, _, raw := accountReq(t, http.MethodGet, env.h.public, "/api/admin/auth/cli-tokens", tok.Token, nil, "")
	var list struct {
		Tokens []cliTokenWire `json:"tokens"`
	}
	_ = json.Unmarshal([]byte(raw), &list)
	if status != http.StatusOK || len(list.Tokens) != 1 || list.Tokens[0].ID != tok.ID || !list.Tokens[0].Current || list.Tokens[0].Token != "" {
		t.Fatalf("list = %d %s", status, raw)
	}

	// Someone else's token is not found, not forbidden: no oracle on ids.
	if status, _, _ := accountReq(t, http.MethodDelete, env.h.public, "/api/admin/auth/cli-tokens/"+otherTok.ID, browser, nil, ""); status != http.StatusNotFound {
		t.Errorf("revoke a foreign token = %d, want 404", status)
	}
	if status, _, _ := accountReq(t, http.MethodDelete, env.h.public, "/api/admin/auth/cli-tokens/not-a-uuid", browser, nil, ""); status != http.StatusNotFound {
		t.Errorf("revoke a malformed id = %d, want 404", status)
	}

	if status, _, raw := accountReq(t, http.MethodDelete, env.h.public, "/api/admin/auth/cli-tokens/"+tok.ID, browser, nil, ""); status != http.StatusNoContent {
		t.Fatalf("revoke = %d %s", status, raw)
	}
	status, _, raw = cliMe(t, env, tok.Token)
	if status != http.StatusUnauthorized || errCode(t, raw) != "token_revoked" {
		t.Errorf("/me after revoke = %d %s, want 401 token_revoked", status, raw)
	}
	if status, _, _ := accountReq(t, http.MethodDelete, env.h.public, "/api/admin/auth/cli-tokens/"+tok.ID, browser, nil, ""); status != http.StatusNoContent {
		t.Errorf("second revoke = %d, want an idempotent 204", status)
	}
	_, _, raw = accountReq(t, http.MethodGet, env.h.public, "/api/admin/auth/cli-tokens", browser, nil, "")
	_ = json.Unmarshal([]byte(raw), &list)
	if len(list.Tokens) != 1 || list.Tokens[0].Status != "revoked" || list.Tokens[0].RevokedAt == nil {
		t.Errorf("list after revoke = %s", raw)
	}

	// A token may revoke itself.
	if status, _, raw := accountReq(t, http.MethodDelete, env.h.public, "/api/admin/auth/cli-tokens/"+otherTok.ID, otherTok.Token, nil, ""); status != http.StatusNoContent {
		t.Errorf("self-revoke = %d %s", status, raw)
	}

	var n int
	_ = env.db.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_log WHERE action = 'cli_token.revoked' AND target = ANY($1)`,
		[]string{tok.ID, otherTok.ID}).Scan(&n)
	if n != 2 {
		t.Errorf("cli_token.revoked audit rows = %d, want 2 (the repeat revoke writes none)", n)
	}
}

func TestCLITokenStopsWorkingWhenTheOwnerIsDemotedOrDisabled(t *testing.T) {
	env := newMFAEnv(t)
	id, _, _, secret := env.staff(t, []string{"admin"}, true)
	browser := env.issueAccountToken(t, id, "Admin", []string{"admin"})
	_, adminTok, _ := mint(t, env, browser, fmt.Sprintf(`{"agent":"a","code":%q}`, env.stepCode(secret, -1)))
	_, viewerTok, _ := mint(t, env, browser, fmt.Sprintf(`{"agent":"b","role":"viewer","code":%q}`, env.stepCode(secret, 0)))

	if _, err := env.db.Pool.Exec(context.Background(), `UPDATE staff_user SET roles = '{viewer}' WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	status, _, raw := cliMe(t, env, adminTok.Token)
	if status != http.StatusUnauthorized || errCode(t, raw) != "role_changed" {
		t.Errorf("/me with an admin token after demotion = %d %s, want 401 role_changed", status, raw)
	}
	if status, _, _ := accountReq(t, http.MethodGet, env.h.public, "/api/admin/users", adminTok.Token, nil, ""); status != http.StatusUnauthorized {
		t.Errorf("admin route with a demoted token = %d, want 401", status)
	}
	// A token minted at or below the new role keeps working.
	if status, _, raw := cliMe(t, env, viewerTok.Token); status != http.StatusOK {
		t.Errorf("/me with the viewer token after demotion = %d %s, want 200", status, raw)
	}

	if _, err := env.db.Pool.Exec(context.Background(), `UPDATE staff_user SET status = 'disabled' WHERE id = $1::uuid`, id); err != nil {
		t.Fatal(err)
	}
	if status, _, _ := cliMe(t, env, viewerTok.Token); status != http.StatusUnauthorized {
		t.Errorf("/me after the owner is disabled = %d, want 401", status)
	}
}

func TestCLITokenExpiryAndLifetimeCap(t *testing.T) {
	env := newMFAEnv(t)
	id, _, _, secret := env.staff(t, []string{"viewer"}, true)
	browser := env.issueAccountToken(t, id, "Viewer", []string{"viewer"})
	status, tok, raw := mint(t, env, browser, fmt.Sprintf(`{"agent":"a","ttl_seconds":28800,"code":%q}`, env.code(secret)))
	if status != http.StatusCreated || tok.ExpiresIn != 28800 {
		t.Fatalf("8h mint = %d %s", status, raw)
	}
	if exp := jwtPayload(t, tok.Token)["exp"].(float64); int64(exp) != env.now.Add(8*time.Hour).Unix() {
		t.Errorf("exp = %v, want now+8h", exp)
	}
	// The row is the source of truth: a token whose row ran out is refused even
	// while its own exp is still in the future.
	if _, err := env.db.Pool.Exec(context.Background(),
		`UPDATE cli_token SET created_at = now() - interval '2 hours', expires_at = now() - interval '1 second' WHERE id = $1::uuid`, tok.ID); err != nil {
		t.Fatal(err)
	}
	status, _, raw = cliMe(t, env, tok.Token)
	if status != http.StatusUnauthorized || errCode(t, raw) != "token_revoked" {
		t.Errorf("/me after the row expired = %d %s", status, raw)
	}
}

func TestCLITokenCannotManageTheAccount(t *testing.T) {
	env := newMFAEnv(t)
	id, _, _, secret := env.staff(t, []string{"live_ops"}, true)
	browser := env.issueAccountToken(t, id, "Owner", []string{"live_ops"})
	_, tok, _ := mint(t, env, browser, fmt.Sprintf(`{"agent":"a","code":%q}`, env.code(secret)))

	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/admin-auth/account/sessions", ""},
		{http.MethodPost, "/admin-auth/account/sessions/revoke-others", "{}"},
		{http.MethodPost, "/admin-auth/account/password", `{"current_password":"x","new_password":"y"}`},
		{http.MethodPost, "/admin-auth/account/mfa/disable", `{"code":"000000"}`},
		{http.MethodPost, "/admin-auth/mfa/enroll", "{}"},
	} {
		status, _, raw := accountReq(t, c.method, env.h.public, c.path, tok.Token, nil, c.body)
		if status != http.StatusForbidden || errCode(t, raw) != "cli_token_not_allowed" {
			t.Errorf("%s %s with a cli token = %d %s, want 403 cli_token_not_allowed", c.method, c.path, status, raw)
		}
	}
}
