// Package fake is an in-memory stand-in for gateway_dev + admin_auth + the admin
// routes the CLI uses, for tests. It enforces roles like the real edge (and Config's
// own table for the release routes), records every request, and can be told to
// answer specific errors.
package fake

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Identity is what a token stands for.
type Identity struct {
	ID, Name, Role string
	CLI            bool
	Agent          string
	Revoked        bool
	// ServerRole, when set, is what the server now believes (a demotion).
	ServerRole string
	// SA marks a token exchanged from a service-account secret; Label and Scopes
	// (tools, namespaces, channels, propose_only) are what /admin-auth/me reports.
	SA     string
	Label  string
	Scopes map[string]any
}

// Call is one recorded request.
type Call struct {
	Method, Path, Query string
	Headers             http.Header
	Body                map[string]any
}

// Server is the fake.
type Server struct {
	*httptest.Server
	mu         sync.Mutex
	tokens     map[string]Identity
	Calls      []Call
	Namespaces []map[string]any
	Drafts     map[string]map[string]any
	Releases   map[string][]map[string]any
	Heads      map[string]int64
	Suggest    map[string]any // nil = route absent (404)
	Maint      map[string]any
	Status     map[string]any
	// AppliedAfter is how many status polls answer applied=false after a save.
	AppliedAfter int
	polls        int
	// Override answers a path with a fixed status and error code.
	Override map[string][2]string
	// EchoToken makes error messages repeat the bearer token (redaction test).
	EchoToken bool
	// NoManifests answers the release history like a Config that predates
	// include=manifests: never with the manifests.
	NoManifests bool

	// Proposals is the change-proposal queue; Alerts the dashboard overview's firing alerts.
	Proposals []map[string]any
	Alerts    []any
	// secrets maps a service-account secret to the identity its exchange issues;
	// Exchanges counts exchanges; badSecrets are refused (revoked).
	// ExchangeLife is the lifetime of an exchanged token (default one hour).
	ExchangeLife time.Duration
	secrets      map[string]Identity
	revoked      map[string]bool
	Exchanges    int
	exchangeN    int
}

var rank = map[string]int{"viewer": 1, "live_ops": 2, "admin": 3}

// Token mints an unsigned JWT-shaped token for id and registers it.
func (s *Server) Token(id Identity, exp time.Time) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"EdDSA","kid":"k"}`))
	claims := map[string]any{"sub": id.ID, "name": id.Name, "roles": []string{id.Role}, "exp": exp.Unix(), "iat": time.Now().Unix()}
	if id.CLI {
		claims["cli"], claims["agent"], claims["jti"] = true, id.Agent, "tok-"+id.ID
	}
	if id.SA != "" {
		claims["sa"] = id.SA
	}
	raw, _ := json.Marshal(claims)
	tok := hdr + "." + base64.RawURLEncoding.EncodeToString(raw) + ".c2lnbmF0dXJlLXNpZ25hdHVyZQ"
	s.mu.Lock()
	s.tokens[tok] = id
	s.mu.Unlock()
	return tok
}

// SetIdentity replaces what a token stands for (revocation, demotion).
func (s *Server) SetIdentity(tok string, id Identity) {
	s.mu.Lock()
	s.tokens[tok] = id
	s.mu.Unlock()
}

// New starts a fake with one namespace pair and a live/staging/dev history.
func New() *Server {
	s := &Server{
		tokens: map[string]Identity{},
		Namespaces: []map[string]any{
			{"name": "announcements", "audience": "client", "latest_version": 2, "draft": map[string]any{"revision": 4, "has_unpublished_changes": false}},
			{"name": "economy", "audience": "server", "latest_version": 5, "draft": map[string]any{"revision": 9, "has_unpublished_changes": true}},
		},
		Drafts: map[string]map[string]any{
			"economy":       {"namespace": "economy", "revision": 9, "document": map[string]any{"prices": map[string]any{"gold": 100, "gem": 5}}},
			"announcements": {"namespace": "announcements", "revision": 4, "document": map[string]any{"announcements": []any{}}},
		},
		Releases: map[string][]map[string]any{},
		Heads:    map[string]int64{"dev": 0, "staging": 0, "live": 0},
		Maint: map[string]any{"revision": 3, "mode": "off", "block_login": false, "starts_at": nil, "ends_at": nil,
			"warn_lead_seconds": 600, "exempt_classes": []any{}, "title": map[string]any{"ja": "メンテ"}, "message": map[string]any{}},
		Status:   map[string]any{"snapshot_revision": 10, "applied": true, "applied_reason": "applied", "expected_apply_seconds": 1},
		Override: map[string][2]string{},
	}
	for _, ch := range []string{"dev", "staging", "live"} {
		s.addRelease(ch, map[string]any{"economy": 4, "announcements": 2}, "initial", nil, nil)
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// addRelease records a release as Config would: its packs and update gate go into the
// client manifest, and the gate is also the row's client_update (JSON null without one).
func (s *Server) addRelease(ch string, cfg map[string]any, msg string, packs []any, cu any) map[string]any {
	id := int64(0)
	for _, rs := range s.Releases {
		id += int64(len(rs))
	}
	id++
	conf := map[string]any{}
	for k, v := range cfg {
		conf[k] = map[string]any{"version": v}
	}
	if packs == nil {
		packs = []any{}
	}
	m := map[string]any{"config": conf, "packs": packs, "assets": packs}
	if cu != nil {
		m["client_update"] = cu
	}
	r := map[string]any{"release_id": id, "channel": ch, "message": msg, "min_client_version": "1.0.0",
		"manifest": m, "client_update": cu, "created_at": "2026-11-01T00:00:00Z", "created_by": "x"}
	s.Releases[ch] = append(s.Releases[ch], r)
	s.Heads[ch] = id
	return r
}

// release finds a channel's release by id (nil when it has none).
func (s *Server) release(ch string, id int64) map[string]any {
	for _, r := range s.Releases[ch] {
		if toInt(r["release_id"]) == id {
			return r
		}
	}
	return nil
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": msg, "request_id": "req-1"}})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Writes returns the recorded non-GET calls.
func (s *Server) Writes() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Call
	for _, c := range s.Calls {
		if c.Method != http.MethodGet && !strings.HasPrefix(c.Path, "/admin-auth/") && !strings.HasSuffix(c.Path, "/preview") && !strings.HasSuffix(c.Path, "/validate") {
			out = append(out, c)
		}
	}
	return out
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	s.mu.Lock()
	s.Calls = append(s.Calls, Call{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Headers: r.Header.Clone(), Body: body})
	ov, hasOv := s.Override[r.Method+" "+r.URL.Path]
	s.mu.Unlock()
	w.Header().Set("Date", time.Now().UTC().Format(http.TimeFormat))

	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	s.mu.Lock()
	id, known := s.tokens[tok]
	s.mu.Unlock()
	if r.URL.Path == "/admin-auth/service-token" && r.Method == http.MethodPost {
		s.exchange(w, tok)
		return
	}
	if r.URL.Path == "/admin-auth/me" {
		switch {
		case tok == "":
			writeErr(w, 401, "missing_token", "an access token is required")
		case !known:
			msg := "the access token is not valid"
			if s.EchoToken {
				msg += ": " + tok
			}
			writeErr(w, 401, "invalid_token", msg)
		case id.Revoked:
			writeErr(w, 401, "token_revoked", "revoked")
		default:
			role := id.Role
			if id.ServerRole != "" && rank[id.ServerRole] < rank[id.Role] {
				writeErr(w, 401, "role_changed", "role changed")
				return
			}
			me := map[string]any{"id": id.ID, "name": id.Name, "roles": []string{role}}
			if id.CLI {
				info := map[string]any{"id": "tok-" + id.ID, "cli": true, "agent": id.Agent, "role": role, "expires_at": time.Now().Add(time.Hour).UTC()}
				if id.SA != "" {
					info["service_account"] = map[string]any{"id": id.SA, "label": id.Label, "owner_id": id.ID, "max_role": id.Role,
						"scopes": id.Scopes, "expires_at": time.Now().Add(24 * time.Hour).UTC()}
				}
				me["token"] = info
			}
			writeJSON(w, 200, me)
		}
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/admin/") {
		writeErr(w, 404, "not_found", "no such route")
		return
	}
	if tok == "" {
		writeErr(w, 401, "missing_token", "an access token is required")
		return
	}
	if !known {
		msg := "the access token is not valid"
		if s.EchoToken {
			msg += " (" + tok + ")"
		}
		writeErr(w, 401, "invalid_token", msg)
		return
	}
	if id.Revoked {
		writeErr(w, 401, "token_revoked", "revoked")
		return
	}
	role := id.Role
	if id.ServerRole != "" {
		role = id.ServerRole
	}
	if hasOv {
		st, _ := strconv.Atoi(ov[0])
		writeErr(w, st, ov[1], "forced "+ov[1])
		return
	}
	need := "viewer"
	if r.Method != http.MethodGet {
		need = "live_ops"
		if strings.Contains(r.URL.Path, "/channels/live/releases") || strings.HasSuffix(r.URL.Path, "/rollback") ||
			strings.HasSuffix(r.URL.Path, "/promote") || strings.HasSuffix(r.URL.Path, "/approve") || strings.HasSuffix(r.URL.Path, "/archive") {
			need = "admin"
		}
		if strings.HasSuffix(r.URL.Path, "/preview") || strings.HasSuffix(r.URL.Path, "/validate") {
			need = "viewer"
		}
	}
	if rank[role] < rank[need] {
		writeErr(w, 403, "insufficient_role", "the "+need+" role is required")
		return
	}
	s.route(w, r, body)
}

func (s *Server) route(w http.ResponseWriter, r *http.Request, body map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/api/admin")
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/config/namespaces" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"namespaces": s.Namespaces})
	case len(parts) == 4 && parts[1] == "namespaces" && parts[3] == "draft":
		d, ok := s.Drafts[parts[2]]
		if !ok {
			writeErr(w, 404, "not_found", "no such namespace")
			return
		}
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, 200, d)
		case http.MethodPatch:
			if fmt.Sprint(body["base_revision"]) != fmt.Sprint(d["revision"]) {
				writeErr(w, 409, "stale_revision", "stale")
				return
			}
			d["revision"] = toInt(d["revision"]) + 1
			writeJSON(w, 200, map[string]any{"namespace": parts[2], "revision": d["revision"], "saves": []any{}})
		case http.MethodPut:
			d["document"], d["revision"] = body["document"], toInt(d["revision"])+1
			writeJSON(w, 200, map[string]any{"revision": d["revision"]})
		}
	case len(parts) == 5 && parts[3] == "draft" && parts[4] == "validate":
		writeJSON(w, 200, map[string]any{"valid": true, "errors": []any{}})
	case len(parts) == 4 && parts[1] == "namespaces" && parts[3] == "versions" && r.Method == http.MethodPost:
		for _, n := range s.Namespaces {
			if n["name"] == parts[2] {
				n["latest_version"] = toInt(n["latest_version"]) + 1
				writeJSON(w, 201, map[string]any{"version": n["latest_version"], "message": body["message"]})
				return
			}
		}
		writeErr(w, 404, "not_found", "no such namespace")
	case len(parts) == 4 && parts[1] == "namespaces" && parts[3] == "diff":
		writeJSON(w, 200, map[string]any{"from": map[string]any{"ref": r.URL.Query().Get("from")}, "to": map[string]any{"ref": r.URL.Query().Get("to")}, "changes": []any{map[string]any{"op": "replace", "path": "/prices/gold"}}})
	case p == "/config/releases/suggest":
		if s.Suggest == nil {
			writeErr(w, 404, "not_found", "no such route")
			return
		}
		writeJSON(w, 200, s.Suggest)
	case len(parts) == 4 && parts[1] == "channels" && parts[3] == "releases":
		ch := parts[2]
		if r.Method == http.MethodPost {
			if toInt(body["base_release_id"]) != s.Heads[ch] {
				writeErr(w, 409, "stale_release", "the channel moved")
				return
			}
			cfg := map[string]any{}
			for _, v := range body["versions"].([]any) {
				m := v.(map[string]any)
				cfg[m["namespace"].(string)] = m["version"]
			}
			packs, _ := body["assets"].([]any)
			if packs == nil {
				packs, _ = body["packs"].([]any)
			}
			// Config's removal guard (removals.go): the head's every asset, or its gate, gone.
			if head := s.release(ch, s.Heads[ch]); head != nil && body["confirm_removals"] != true {
				hm, _ := head["manifest"].(map[string]any)
				had, _ := hm["packs"].([]any)
				if (len(had) > 0 && len(packs) == 0) || (head["client_update"] != nil && body["client_update"] == nil) {
					writeErr(w, 422, "removals_unconfirmed", "this release removes the channel head's assets or client_update; send \"confirm_removals\": true if that is intended")
					return
				}
			}
			writeJSON(w, 201, s.addRelease(ch, cfg, fmt.Sprint(body["message"]), packs, body["client_update"]))
			return
		}
		before := toInt(r.URL.Query().Get("before"))
		limit := toInt(r.URL.Query().Get("limit"))
		var page []any
		rs := s.Releases[ch]
		for i := len(rs) - 1; i >= 0; i-- {
			id := toInt(rs[i]["release_id"])
			if before > 0 && id >= before {
				continue
			}
			row := map[string]any{}
			for k, v := range rs[i] {
				// Like Config, the history carries manifests only when asked.
				if (k == "manifest" || k == "server_manifest") && (s.NoManifests || r.URL.Query().Get("include") != "manifests") {
					continue
				}
				row[k] = v
			}
			row["is_head"] = id == s.Heads[ch]
			page = append(page, row)
			if limit > 0 && int64(len(page)) >= limit {
				break
			}
		}
		if page == nil {
			page = []any{}
		}
		writeJSON(w, 200, map[string]any{"head_release_id": s.Heads[ch], "releases": page})
	case len(parts) == 4 && parts[1] == "channels" && parts[3] == "rollback":
		ch := parts[2]
		if toInt(body["base_release_id"]) != s.Heads[ch] {
			writeErr(w, 409, "stale_release", "moved")
			return
		}
		s.Heads[ch] = toInt(body["release_id"])
		writeJSON(w, 200, map[string]any{"release_id": s.Heads[ch], "channel": ch})
	case p == "/ops/maintenance" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"maintenance": s.Maint})
	case p == "/ops/maintenance" && r.Method == http.MethodPut:
		if r.Header.Get("If-Match") != fmt.Sprintf(`"%d"`, toInt(s.Maint["revision"])) {
			writeErr(w, 409, "stale_revision", "stale")
			return
		}
		if body["preview_id"] != "prev-1" {
			writeErr(w, 422, "preview_required", "preview first")
			return
		}
		rev := toInt(s.Maint["revision"]) + 1
		s.Maint = body
		s.Maint["revision"] = rev
		s.Status["snapshot_revision"] = toInt(s.Status["snapshot_revision"]) + 1
		s.Status["applied"] = s.AppliedAfter == 0
		s.polls = 0
		writeJSON(w, 200, map[string]any{"maintenance": s.Maint})
	case p == "/ops/preview":
		writeJSON(w, 200, map[string]any{"preview_id": "prev-1", "effective_mode": "warning", "classes": []any{}})
	case p == "/ops/status":
		s.polls++
		if s.AppliedAfter > 0 && s.polls > s.AppliedAfter {
			s.Status["applied"] = true
		}
		out := map[string]any{}
		for k, v := range s.Status {
			out[k] = v
		}
		writeJSON(w, 200, out)
	case p == "/dashboard/overview":
		alerts := s.Alerts
		if alerts == nil {
			alerts = []any{}
		}
		writeJSON(w, 200, map[string]any{"alerts": alerts})
	case strings.HasPrefix(p, "/dashboard/") || strings.HasPrefix(p, "/session/") || strings.HasPrefix(p, "/economy/") || strings.HasPrefix(p, "/patch/"):
		writeJSON(w, 200, map[string]any{"items": []any{}, "path": p})
	case p == "/config/proposals" && r.Method == http.MethodGet:
		status := r.URL.Query().Get("status")
		out := []map[string]any{}
		for _, pr := range s.Proposals {
			if status == "" || pr["status"] == status {
				out = append(out, pr)
			}
		}
		writeJSON(w, 200, map[string]any{"proposals": out, "pending_count": len(out), "next_before": nil, "approval_channels": []any{"live"}})
	case p == "/config/proposals" && r.Method == http.MethodPost:
		pr := map[string]any{"id": len(s.Proposals) + 1, "kind": body["kind"], "channel": body["channel"], "status": "pending", "author_kind": "service_account"}
		s.Proposals = append(s.Proposals, pr)
		writeJSON(w, 201, pr)
	case p == "/auth/cli-tokens":
		writeJSON(w, 200, map[string]any{"tokens": []any{}})
	case p == "/ai/status" && r.Method == http.MethodGet:
		writeJSON(w, 200, map[string]any{"enabled": false, "kill_switch": map[string]any{"killed": false}, "features": []any{}})
	case p == "/ai/localization/drafts" && r.Method == http.MethodPost:
		// Echo what reached the AI service, so a test can see the glossary went with the texts.
		writeJSON(w, 200, map[string]any{"draft": map[string]any{"translations": map[string]any{}}, "received": body,
			"review": "This is a draft."})
	default:
		writeErr(w, 404, "not_found", "no such route "+p)
	}
}

func toInt(v any) int64 {
	switch t := v.(type) {
	case float64:
		return int64(t)
	case int:
		return int64(t)
	case int64:
		return t
	case string:
		n, _ := strconv.ParseInt(t, 10, 64)
		return n
	}
	return 0
}

// AddServiceAccount registers a service-account secret: exchanging it issues a token for
// id (which should carry SA, Label and Scopes).
func (s *Server) AddServiceAccount(secret string, id Identity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.secrets == nil {
		s.secrets, s.revoked = map[string]Identity{}, map[string]bool{}
	}
	s.secrets[secret] = id
}

// RevokeServiceAccount makes the secret's exchange fail and revokes the tokens it issued.
func (s *Server) RevokeServiceAccount(secret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revoked[secret] = true
	for tok, id := range s.tokens {
		if id.SA != "" && id.SA == s.secrets[secret].SA {
			id.Revoked = true
			s.tokens[tok] = id
		}
	}
}

// exchange answers POST /admin-auth/service-token like admin-auth: one token per call, valid
// for ExpiresIn seconds (a short lifetime, so tests can watch a re-exchange).
func (s *Server) exchange(w http.ResponseWriter, secret string) {
	s.mu.Lock()
	id, ok := s.secrets[secret]
	revoked := s.revoked[secret]
	if ok && !revoked {
		s.Exchanges++
		s.exchangeN++
	}
	n := s.exchangeN
	s.mu.Unlock()
	if !ok || revoked {
		writeErr(w, 401, "invalid_service_secret", "the service account secret is not valid, or the account is revoked or expired")
		return
	}
	life := time.Hour
	if s.ExchangeLife > 0 {
		life = s.ExchangeLife
	}
	tid := id
	tid.CLI, tid.Agent = true, id.Label
	tok := s.Token(tid, time.Now().Add(life).Add(time.Duration(n)*time.Nanosecond))
	writeJSON(w, 200, map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": int(life / time.Second)})
}

// AddProposal appends to the change-proposal queue.
func (s *Server) AddProposal(p map[string]any) {
	s.mu.Lock()
	s.Proposals = append(s.Proposals, p)
	s.mu.Unlock()
}

// SetAlerts replaces the dashboard overview's firing alerts.
func (s *Server) SetAlerts(a []any) {
	s.mu.Lock()
	s.Alerts = a
	s.mu.Unlock()
}

// Lock and Unlock let a test read Calls while the server handles requests.
func (s *Server) Lock()   { s.mu.Lock() }
func (s *Server) Unlock() { s.mu.Unlock() }
