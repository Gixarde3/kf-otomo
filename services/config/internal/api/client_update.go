package api

// The update gate on releases (design/25-ops-gates.md;
// design/23-update-gate.md UG-1, UG-5).
//
//   - A publish may carry client_update. It is validated with the field path that failed
//     (R9), its default minimum must equal min_client_version (R10), and it goes into the
//     client manifest only.
//   - Changing a block's minimum or latest version is admin (R14, R15); a live_ops caller
//     gets 403 insufficient_role naming client_update.min_version.
//   - A block that raises any platform's minimum must carry the preview_id of a preview of
//     exactly that block against exactly that base release (06-admin-webui §7.6); without
//     it the publish is 422 preview_required. Lowering a minimum or removing a block needs
//     no preview, so an incident is never slowed by one.
//   - POST .../client_update/preview renders what a client would receive, with the same
//     clientgate code Session and Auth answer with.
//   - POST .../client_update republishes the head with a new block only (R14).

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/otomo-live/otomo/services/config/internal/auth"
	"github.com/otomo-live/otomo/services/config/internal/store"
	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
)

const (
	clientUpdatePath        = "/api/admin/config/channels/{ch}/client_update"
	clientUpdatePreviewPath = "/api/admin/config/channels/{ch}/client_update/preview"
)

// fieldDetails is the details object of a refusal that names one field (R9).
type fieldDetails struct {
	Field string `json:"field"`
}

// isNull reports whether a raw JSON member is absent or null.
func isNull(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == "" || s == "null"
}

// PreviewID is the token a preview hands back and a restricting publish must return. It is
// clientgate's, so ops's update preview (02-ops-gates §14) mints the same one and a
// publish accepts a preview from either.
func PreviewID(cu *clientgate.ClientUpdate, minClientVersion string, baseReleaseID int64) string {
	return clientgate.PreviewID(cu, minClientVersion, baseReleaseID)
}

// candidateGate validates a request's block. It writes the refusal itself and reports
// false when the request must stop. A null or absent block is no gate.
func candidateGate(w http.ResponseWriter, r *http.Request, raw json.RawMessage, minClientVersion string) (*clientgate.ClientUpdate, bool) {
	cu, ref := parseGate(raw, minClientVersion)
	if ref != nil {
		ref.write(w, r)
		return nil, false
	}
	return cu, true
}

// problem is a request refused with a COM-5 body, held as a value so the proposal
// routes can reuse the direct routes' checks and decide where the refusal is written.
type problem struct {
	status  int
	code    string
	message string
	details any
}

func (f *problem) write(w http.ResponseWriter, r *http.Request) {
	WriteErrorDetails(w, r, f.status, f.code, f.message, f.details)
}

// parseGate is candidateGate without the writer: a null or absent block is no gate.
func parseGate(raw json.RawMessage, minClientVersion string) (*clientgate.ClientUpdate, *problem) {
	if isNull(raw) {
		return nil, nil
	}
	cu, fe := clientgate.Validate(raw)
	if fe != nil {
		return nil, &problem{http.StatusBadRequest, "invalid_client_update", fe.Message, fieldDetails{fe.Field}}
	}
	if minClientVersion != cu.MinVersion["default"] {
		return nil, &problem{http.StatusBadRequest, "invalid_client_update",
			"min_client_version must equal client_update.min_version.default", fieldDetails{"min_client_version"}}
	}
	return cu, nil
}

// gateRules applies the role split and the preview requirement to a candidate against
// the channel head. It writes the refusal and reports false when the request must stop.
func (h *Handlers) gateRules(w http.ResponseWriter, r *http.Request, ch string, next *clientgate.ClientUpdate,
	nextMin string, baseReleaseID int64, previewID string) bool {
	ref, err := h.gateRefusal(r, ch, next, nextMin, baseReleaseID, previewID, true)
	if err != nil {
		h.internalError(w, r, err)
		return false
	}
	if ref != nil {
		ref.write(w, r)
		return false
	}
	return true
}

// gateRefusal is gateRules' decision as a value. checkRole is false for a proposal: a
// live_ops author may propose a change to a minimum or latest version, and the admin who
// approves it is the one the role rule exists to put in the loop. The preview rule
// applies to the proposal as it does to a publish.
func (h *Handlers) gateRefusal(r *http.Request, ch string, next *clientgate.ClientUpdate,
	nextMin string, baseReleaseID int64, previewID string, checkRole bool) (*problem, error) {
	head, err := h.Store.HeadGate(r.Context(), ch)
	if err != nil {
		return nil, err
	}
	prev, err := clientgate.Decode(head.ClientUpdate)
	if err != nil {
		return nil, fmt.Errorf("decode head client_update: %w", err)
	}
	if checkRole && clientgate.ChangesVersions(prev, next) {
		if claims := auth.ClaimsFrom(r.Context()); claims == nil || !claims.HasRoleAtLeast(auth.RoleAdmin) {
			return &problem{http.StatusForbidden, "insufficient_role",
				"changing a client_update minimum or latest version needs the admin role", fieldDetails{"client_update.min_version"}}, nil
		}
	}
	if next != nil && clientgate.Raises(prev, head.MinClientVersion, next, nextMin) &&
		previewID != PreviewID(next, nextMin, baseReleaseID) {
		return &problem{http.StatusUnprocessableEntity, "preview_required",
			"raising a minimum needs a preview of exactly this client_update against this base release", fieldDetails{"preview_id"}}, nil
	}
	return nil, nil
}

// clientUpdateOf is a release's block as the API returns it: the manifest's member, or
// JSON null (R51).
func clientUpdateOf(manifest json.RawMessage) json.RawMessage {
	var doc struct {
		ClientUpdate json.RawMessage `json:"client_update"`
	}
	if json.Unmarshal(manifest, &doc) != nil || isNull(doc.ClientUpdate) {
		return json.RawMessage("null")
	}
	return doc.ClientUpdate
}

func nullable(raw json.RawMessage) json.RawMessage {
	if isNull(raw) {
		return json.RawMessage("null")
	}
	return raw
}

// previewClient is the sample client a preview renders for.
type previewClient struct {
	Platform string `json:"platform"`
	Version  string `json:"version"`
	Launcher string `json:"launcher"`
	Locale   string `json:"locale"`
}

type previewRequest struct {
	BaseReleaseID    *int64          `json:"base_release_id"`
	MinClientVersion string          `json:"min_client_version"`
	ClientUpdate     json.RawMessage `json:"client_update"`
	Client           previewClient   `json:"client"`
}

// previewBody is the error body the client would receive, without the request_id a real
// response carries.
type previewBody struct {
	Error struct {
		Code    string             `json:"code"`
		Message string             `json:"message"`
		Details clientgate.Details `json:"details"`
	} `json:"error"`
}

type previewResponse struct {
	Decision  string       `json:"decision"`
	Reason    *string      `json:"reason"`
	Result    string       `json:"result"`
	Status    int          `json:"status"`
	Body      *previewBody `json:"body"`
	PreviewID string       `json:"preview_id"`
}

// previewClientUpdate serves POST .../client_update/preview: the decision an enforcer in
// enforce mode would make for the sample client, and the exact 426 body. Viewer, no side
// effects.
func (h *Handlers) previewClientUpdate(w http.ResponseWriter, r *http.Request) {
	ch := r.PathValue("ch")
	var req previewRequest
	if !readStrictBody(w, r, &req, maxPublishBody) {
		return
	}
	switch {
	case !validChannel(ch):
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "channel must be one of dev, staging or live", fieldDetails{"channel"})
		return
	case req.BaseReleaseID == nil || *req.BaseReleaseID < 1:
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "base_release_id is required", fieldDetails{"base_release_id"})
		return
	}
	minimum := req.MinClientVersion
	if minimum == "" && !isNull(req.ClientUpdate) {
		var probe struct {
			MinVersion map[string]string `json:"min_version"`
		}
		_ = json.Unmarshal(req.ClientUpdate, &probe)
		minimum = probe.MinVersion["default"]
	}
	cu, ok := candidateGate(w, r, req.ClientUpdate, minimum)
	if !ok {
		return
	}
	policy := &clientgate.Policy{Channel: ch, ReleaseID: *req.BaseReleaseID, MinClientVersion: minimum, ClientUpdate: cu}
	facts := clientgate.Facts{Version: req.Client.Version, Platform: req.Client.Platform,
		Launcher: req.Client.Launcher, Locale: req.Client.Locale}
	d := clientgate.Decide(policy, facts)
	resp := previewResponse{Decision: "allow", Result: d.Result, Status: http.StatusOK,
		PreviewID: PreviewID(cu, minimum, *req.BaseReleaseID)}
	if d.Blocked() {
		out := clientgate.Render(d, policy, facts)
		reason := clientgate.Code
		body := &previewBody{}
		body.Error.Code, body.Error.Message, body.Error.Details = clientgate.Code, out.Message, out.Details
		resp.Decision, resp.Reason, resp.Status, resp.Body = "block", &reason, http.StatusUpgradeRequired, body
	}
	writeJSON(w, http.StatusOK, resp)
}

type clientUpdateRequest struct {
	BaseReleaseID *int64          `json:"base_release_id"`
	ClientUpdate  json.RawMessage `json:"client_update"`
	PreviewID     string          `json:"preview_id"`
	Message       string          `json:"message"`
}

// republishClientUpdate serves POST .../client_update (R14): a new release whose
// versions and packs are the head's and whose client_update is the body's, audited as
// release.client_update. A null client_update removes the gate. live_ops may change the
// wording, links and action; minimums and the latest version stay admin.
func (h *Handlers) republishClientUpdate(w http.ResponseWriter, r *http.Request) {
	ch := r.PathValue("ch")
	if !h.agentDirect(w, r, ch) {
		return
	}
	var req clientUpdateRequest
	if !readStrictBody(w, r, &req, maxPublishBody) {
		return
	}
	switch {
	case !validChannel(ch):
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "channel must be one of dev, staging or live", fieldDetails{"channel"})
		return
	case req.BaseReleaseID == nil || *req.BaseReleaseID < 1:
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "base_release_id is required", fieldDetails{"base_release_id"})
		return
	case len([]rune(req.Message)) > maxPublishMessage:
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed",
			fmt.Sprintf("message must be at most %d characters", maxPublishMessage), fieldDetails{"message"})
		return
	}
	head, err := h.Store.HeadGate(r.Context(), ch)
	if errors.Is(err, store.ErrChannelNotFound) {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "no such channel", fieldDetails{"channel"})
		return
	}
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	minimum := head.MinClientVersion
	if !isNull(req.ClientUpdate) {
		var probe struct {
			MinVersion map[string]string `json:"min_version"`
		}
		_ = json.Unmarshal(req.ClientUpdate, &probe)
		minimum = probe.MinVersion["default"]
	}
	cu, ok := candidateGate(w, r, req.ClientUpdate, minimum)
	if !ok {
		return
	}
	if !h.gateRules(w, r, ch, cu, minimum, *req.BaseReleaseID, req.PreviewID) {
		return
	}
	message := strings.TrimSpace(req.Message)
	if message == "" {
		message = "client_update change"
	}
	var raw json.RawMessage
	if cu != nil {
		raw = cu.Canonical()
	}
	actor := actorFrom(r)
	rel, err := h.Store.Publish(r.Context(), ch, store.PublishRequest{
		BaseReleaseID: *req.BaseReleaseID, Versions: head.Versions, AssetSHA256: head.AssetSHA256,
		MinClientVersion: minimum, Message: message, ClientUpdate: raw, AuditAction: "release.client_update", KeepArchived: true,
	}, actor, h.Blobs)
	h.finishPublish(w, r, ch, rel, err)
}
