package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/otomo-live/otomo/services/config/internal/auth"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

func withRole(r *http.Request, sub string, roles ...string) *http.Request {
	c := &auth.Claims{RegisteredClaims: jwt.RegisteredClaims{Subject: sub}, Roles: roles}
	return r.WithContext(auth.WithClaims(r.Context(), c))
}

func serveProposal(t *testing.T, h *Handlers, method, route, target, id, body string, roles ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if id != "" {
		req.SetPathValue("id", id)
	}
	if len(roles) > 0 {
		req = withRole(req, "staff-1", roles...)
	}
	w := httptest.NewRecorder()
	h.For(Route{Method: method, Path: route}).ServeHTTP(w, req)
	return w
}

const (
	validPublishPayload  = `{"base_release_id":1,"versions":[],"packs":[],"min_client_version":"1.4.0","message":"ok"}`
	validRollbackPayload = `{"release_id":1,"base_release_id":2}`
)

// TestProposalRoutesAreRegistered checks each proposal route resolves to a real handler
// and that the route table states the roles the design gives.
func TestProposalRoutesAreRegistered(t *testing.T) {
	want := map[string]auth.Role{
		"POST /api/admin/config/proposals":               auth.RoleLiveOps,
		"GET /api/admin/config/proposals":                auth.RoleViewer,
		"GET /api/admin/config/proposals/{id}":           auth.RoleViewer,
		"POST /api/admin/config/proposals/{id}/withdraw": auth.RoleLiveOps,
		"POST /api/admin/config/proposals/{id}/approve":  auth.RoleAdmin,
		"POST /api/admin/config/proposals/{id}/reject":   auth.RoleAdmin,
	}
	got := map[string]auth.Role{}
	h := &Handlers{}
	for _, rt := range Routes() {
		if _, ok := want[rt.Pattern()]; !ok {
			continue
		}
		got[rt.Pattern()] = rt.MinRole
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(rt.Method, strings.ReplaceAll(rt.Path, "{id}", "1"), strings.NewReader(`{}`))
		req.SetPathValue("id", "1")
		h.For(rt).ServeHTTP(rec, req)
		if rec.Code == http.StatusNotImplemented {
			t.Errorf("%s is still a 501 placeholder", rt.Pattern())
		}
	}
	for p, role := range want {
		if got[p] != role {
			t.Errorf("%s min role = %v, want %v", p, got[p], role)
		}
	}
}

func TestCreateProposalValidation(t *testing.T) {
	tests := []struct {
		name, body, wantCode, wantIn string
	}{
		{"bad kind", `{"kind":"nuke","channel":"dev","payload":` + validPublishPayload + `}`, "validation_failed", "kind"},
		{"bad channel", `{"kind":"release","channel":"prod","payload":` + validPublishPayload + `}`, "validation_failed", "channel"},
		{"missing payload", `{"kind":"release","channel":"dev"}`, "validation_failed", "payload"},
		{"payload not an object", `{"kind":"release","channel":"dev","payload":[1]}`, "validation_failed", "payload"},
		{"payload with unknown member", `{"kind":"release","channel":"dev","payload":{"base_release_id":1,"versions":[],"packs":[],"min_client_version":"1.4.0","message":"ok","x":1}}`, "validation_failed", "payload"},
		{"release rules apply", `{"kind":"release","channel":"dev","payload":{"base_release_id":1,"versions":[],"packs":[],"min_client_version":"1.4","message":"ok"}}`, "validation_failed", "min_client_version"},
		{"release message required", `{"kind":"release","channel":"dev","payload":{"base_release_id":1,"versions":[],"packs":[],"min_client_version":"1.4.0","message":" "}}`, "validation_failed", "message"},
		{"rollback rules apply", `{"kind":"rollback","channel":"dev","payload":{"release_id":0,"base_release_id":2}}`, "validation_failed", "release_id"},
		{"promote into dev", `{"kind":"promote","channel":"dev","payload":{"base_release_id":2}}`, "validation_failed", "lower channel"},
		{"promote base required", `{"kind":"promote","channel":"staging","payload":{}}`, "validation_failed", "base_release_id"},
		{"unknown top-level member", `{"kind":"release","channel":"dev","payload":` + validPublishPayload + `,"x":1}`, "invalid_body", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := serveProposal(t, &Handlers{}, http.MethodPost, proposalsPath, proposalsPath, "", tt.body, "live_ops")
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", w.Code, w.Body.String())
			}
			code, msg := errorEnvelope(t, w)
			if code != tt.wantCode {
				t.Errorf("code = %q, want %q", code, tt.wantCode)
			}
			if !strings.Contains(msg, tt.wantIn) {
				t.Errorf("message %q does not contain %q", msg, tt.wantIn)
			}
		})
	}

	// Valid payloads of each kind get past validation and reach the missing store.
	for _, body := range []string{
		`{"kind":"release","channel":"dev","payload":` + validPublishPayload + `}`,
		`{"kind":"rollback","channel":"live","payload":` + validRollbackPayload + `}`,
		`{"kind":"promote","channel":"live","payload":{"base_release_id":3,"message":"go"}}`,
	} {
		w := serveProposal(t, &Handlers{}, http.MethodPost, proposalsPath, proposalsPath, "", body, "live_ops")
		if w.Code != http.StatusInternalServerError {
			t.Errorf("valid %s = %d, want 500 from the missing store (%s)", body, w.Code, w.Body.String())
		}
	}
}

func TestProposalPathAndQueryValidation(t *testing.T) {
	for _, id := range []string{"abc", "0", "-3"} {
		for _, route := range []struct{ m, p string }{
			{http.MethodGet, proposalPath}, {http.MethodPost, proposalWithdrawPath},
			{http.MethodPost, proposalApprovePath}, {http.MethodPost, proposalRejectPath},
		} {
			w := serveProposal(t, &Handlers{}, route.m, route.p, route.p, id, `{"reason":"no"}`, "admin")
			if w.Code != http.StatusBadRequest {
				t.Errorf("%s %s id=%q = %d, want 400", route.m, route.p, id, w.Code)
			}
		}
	}
	for _, q := range []string{"?status=bogus", "?channel=prod", "?before=0", "?limit=0"} {
		w := serveProposal(t, &Handlers{}, http.MethodGet, proposalsPath, proposalsPath+q, "", "", "viewer")
		if w.Code != http.StatusBadRequest {
			t.Errorf("GET /proposals%s = %d, want 400", q, w.Code)
		}
	}
	if w := serveProposal(t, &Handlers{}, http.MethodGet, proposalsPath, proposalsPath+"?status=pending&channel=live", "", "", "viewer"); w.Code != http.StatusInternalServerError {
		t.Errorf("valid list without a store = %d, want 500", w.Code)
	}
}

func TestRejectNeedsAReason(t *testing.T) {
	for _, body := range []string{`{}`, `{"reason":"   "}`, `{"reason":"` + strings.Repeat("r", maxDecisionReason+1) + `"}`} {
		w := serveProposal(t, &Handlers{}, http.MethodPost, proposalRejectPath, proposalRejectPath, "4", body, "admin")
		if w.Code != http.StatusBadRequest {
			t.Fatalf("reject %.30q = %d, want 400", body, w.Code)
		}
		if _, msg := errorEnvelope(t, w); !strings.Contains(msg, "reason") {
			t.Errorf("message %q does not name reason", msg)
		}
	}
	if w := serveProposal(t, &Handlers{}, http.MethodPost, proposalRejectPath, proposalRejectPath, "4", `{"reason":"not now"}`, "admin"); w.Code != http.StatusInternalServerError {
		t.Errorf("valid reject without a store = %d, want 500", w.Code)
	}
}

// TestApprovalChannelsGateDirectRoutes is the CONFIG_APPROVAL_CHANNELS contract: a
// non-admin's direct publish, promote and rollback on a listed channel is a 403
// approval_required that names POST /proposals; admins, unlisted channels and an empty
// list are untouched.
func TestApprovalChannelsGateDirectRoutes(t *testing.T) {
	cases := []struct {
		name, route, ch, target, body string
	}{
		{"publish", releasesPath, "staging", releasesPath, validPublishPayload},
		{"live publish", liveReleasesPath, "", liveReleasesPath, validPublishPayload},
		{"rollback", rollbackPath, "staging", rollbackPath, validRollbackPayload},
		{"promote", promotePath, "staging", promotePath + "?from=dev", `{"base_release_id":2}`},
	}
	for _, tt := range cases {
		do := func(h *Handlers, roles ...string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, tt.target, strings.NewReader(tt.body))
			if tt.ch != "" {
				req.SetPathValue("ch", tt.ch)
			}
			if len(roles) > 0 {
				req = withRole(req, "s1", roles...)
			}
			w := httptest.NewRecorder()
			h.For(Route{Method: http.MethodPost, Path: tt.route}).ServeHTTP(w, req)
			return w
		}
		t.Run(tt.name, func(t *testing.T) {
			listed := &Handlers{ApprovalChannels: []string{"staging", "live"}}
			w := do(listed, "live_ops")
			if w.Code != http.StatusForbidden {
				t.Fatalf("live_ops on a listed channel = %d, want 403 (%s)", w.Code, w.Body.String())
			}
			code, msg := errorEnvelope(t, w)
			if code != "approval_required" || !strings.Contains(msg, "POST "+proposalsPath) {
				t.Errorf("got %q %q, want approval_required pointing at POST /proposals", code, msg)
			}
			if w := do(listed); w.Code != http.StatusForbidden {
				t.Errorf("no claims on a listed channel = %d, want 403", w.Code)
			}
			// Admins pass the gate and reach the missing store.
			if w := do(listed, "admin"); w.Code != http.StatusInternalServerError {
				t.Errorf("admin on a listed channel = %d, want 500 from the missing store (%s)", w.Code, w.Body.String())
			}
			// An unlisted channel and the empty default change nothing.
			if w := do(&Handlers{ApprovalChannels: []string{"dev"}}, "live_ops"); w.Code != http.StatusInternalServerError {
				t.Errorf("live_ops on an unlisted channel = %d, want 500", w.Code)
			}
			if w := do(&Handlers{}, "live_ops"); w.Code != http.StatusInternalServerError {
				t.Errorf("live_ops with no approval channels = %d, want 500", w.Code)
			}
		})
	}
}

func TestApprovalChannelsInListResponseDefaultsToEmptyArray(t *testing.T) {
	if got := (&Handlers{}).approvalChannels(); got == nil || len(got) != 0 {
		t.Errorf("approvalChannels() = %#v, want a non-nil empty slice", got)
	}
}

// TestApplyRefusalMapsArchivedNamespaces: an archived namespace is the direct routes' 409
// namespace_archived on submit and on approve, never a 500.
func TestApplyRefusalMapsArchivedNamespaces(t *testing.T) {
	for _, err := range []error{
		store.ErrNamespaceArchived,
		&store.ArchivedTargetError{Namespace: "balance.old"},
		fmt.Errorf("wrapped: %w", &store.ArchivedTargetError{Namespace: "balance.old"}),
	} {
		ref, ok := applyRefusal(err)
		if !ok || ref.status != http.StatusConflict || ref.code != "namespace_archived" {
			t.Errorf("applyRefusal(%v) = %+v, %v; want 409 namespace_archived", err, ref, ok)
		}
	}
	ref, _ := applyRefusal(&store.ArchivedTargetError{Namespace: "balance.old"})
	if !strings.Contains(ref.message, "balance.old") {
		t.Errorf("message %q does not name the namespace", ref.message)
	}
}
