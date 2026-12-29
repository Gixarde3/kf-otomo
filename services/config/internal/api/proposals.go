// Change proposals: live_ops propose a release, a promote or a rollback, an admin
// approves or rejects it (design/02-config.md §5 "Proposals").
//
// The payload of a proposal is the exact body the matching direct route takes, and the
// same validators check it (validatePublish, validatePromote, validateRollback and the
// update-gate rules); the store then runs the same transaction bodies the direct routes
// run, in a savepoint on submit and for real on approve. This file owns only the wire
// shape, the status codes and the approval-channel gate on the direct routes.

package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/otomo-live/otomo/services/config/internal/auth"
	"github.com/otomo-live/otomo/services/config/internal/store"
	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
)

const (
	proposalsPath        = "/api/admin/config/proposals"
	proposalPath         = "/api/admin/config/proposals/{id}"
	proposalWithdrawPath = "/api/admin/config/proposals/{id}/withdraw"
	proposalApprovePath  = "/api/admin/config/proposals/{id}/approve"
	proposalRejectPath   = "/api/admin/config/proposals/{id}/reject"
)

// maxProposalBody bounds a submit: a publish payload or a schema change set (which can be
// as large as a schema) inside an envelope.
const maxProposalBody = maxSchemaBody + 2*maxPublishBody

// maxDecisionReason is the longest reject reason.
const maxDecisionReason = 1000

// requireDirect refuses a non-admin's direct publish, promote or rollback on a channel
// that requires approval (CONFIG_APPROVAL_CHANNELS), pointing at POST /proposals. It
// writes the refusal and reports false when the request must stop. With no channels
// configured it never refuses, so a deployment that does not set the variable behaves
// exactly as before.
func (h *Handlers) requireDirect(w http.ResponseWriter, r *http.Request, ch string) bool {
	if !h.agentDirect(w, r, ch) {
		return false
	}
	listed := false
	for _, c := range h.ApprovalChannels {
		if c == ch {
			listed = true
		}
	}
	if !listed {
		return true
	}
	if claims := auth.ClaimsFrom(r.Context()); claims != nil && claims.HasRoleAtLeast(auth.RoleAdmin) {
		return true
	}
	WriteErrorDetails(w, r, http.StatusForbidden, "approval_required",
		"changes to "+ch+" need an admin's approval; propose the change with POST "+proposalsPath,
		map[string]string{"propose": proposalsPath, "channel": ch})
	return false
}

// decodePayload decodes a proposal payload strictly into dst: no unknown members, one
// value. The direct routes decode their bodies the same way.
func decodePayload(raw json.RawMessage, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

func invalid(field, message string) *problem {
	return &problem{http.StatusBadRequest, "validation_failed", message, fieldDetails{field}}
}

// specFromPayload validates a payload exactly as the direct route validates its body and
// converts it for the store. For a release it also returns the parsed update gate and
// preview id so submit can apply the gate rules.
func specFromPayload(kind, ch string, payload json.RawMessage) (store.ApplySpec, *publishGate, *problem) {
	if !validChannel(ch) {
		return store.ApplySpec{}, nil, invalid("channel", "channel must be one of dev, staging or live")
	}
	spec := store.ApplySpec{Kind: kind, Channel: ch}
	switch kind {
	case store.KindRelease:
		var req publishRequest
		if err := decodePayload(payload, &req); err != nil {
			return spec, nil, invalid("payload", "payload is not a valid publish body")
		}
		if ve := validatePublish(ch, req); ve != nil {
			return spec, nil, invalid(ve.field, ve.message)
		}
		cu, ref := parseGate(req.ClientUpdate, req.MinClientVersion)
		if ref != nil {
			return spec, nil, ref
		}
		versions := make([]store.PublishVersion, 0, len(*req.Versions))
		for _, v := range *req.Versions {
			versions = append(versions, store.PublishVersion{Namespace: v.Namespace, Version: v.Version})
		}
		pr := store.PublishRequest{
			BaseReleaseID: *req.BaseReleaseID, Versions: versions, AssetSHA256: packSHAs(req.selection()),
			MinClientVersion: req.MinClientVersion, Message: req.Message,
		}
		if cu != nil {
			pr.ClientUpdate = cu.Canonical()
		}
		spec.BaseReleaseID, spec.Publish = *req.BaseReleaseID, pr
		return spec, &publishGate{cu: cu, previewID: req.PreviewID, confirmRemovals: req.ConfirmRemovals}, nil
	case store.KindPromote:
		source, ok := channelSource[ch]
		if !ok {
			return spec, nil, invalid("channel", "channel "+ch+" has no lower channel to promote from")
		}
		var req promoteRequest
		if err := decodePayload(payload, &req); err != nil {
			return spec, nil, invalid("payload", "payload is not a valid promote body")
		}
		if ve := validatePromote(req); ve != nil {
			return spec, nil, invalid(ve.field, ve.message)
		}
		spec.BaseReleaseID, spec.From = *req.BaseReleaseID, source
		if strings.TrimSpace(req.Message) != "" {
			spec.Message = req.Message
		}
		return spec, nil, nil
	case store.KindRollback:
		var req rollbackRequest
		if err := decodePayload(payload, &req); err != nil {
			return spec, nil, invalid("payload", "payload is not a valid rollback body")
		}
		if ve := validateRollback(req); ve != nil {
			return spec, nil, invalid(ve.field, ve.message)
		}
		spec.BaseReleaseID, spec.RollbackTo = *req.BaseReleaseID, *req.ReleaseID
		return spec, nil, nil
	}
	return spec, nil, invalid("kind", "kind must be one of release, promote, rollback or schema")
}

// publishGate carries what a release payload needs for the update-gate rules.
type publishGate struct {
	cu        *clientgate.ClientUpdate
	previewID string
	// confirmRemovals is the payload's confirm_removals: a proposal is held to the
	// removal guard as a publish is (removals.go).
	confirmRemovals bool
}

// applyRefusal maps the errors a change can fail with onto the direct routes' status
// codes and codes. It reports false for an error it does not know (a server fault).
func applyRefusal(err error) (*problem, bool) {
	var stale *store.StaleReleaseError
	var unknown *store.UnknownTargetError
	var notIn *store.ReleaseNotInChannelError
	var archived *store.ArchivedTargetError
	var dangling *store.DanglingRefsError
	switch {
	case errors.As(err, &dangling):
		first := dangling.Issues[0]
		return &problem{http.StatusUnprocessableEntity, "validation_failed",
			fmt.Sprintf("%d reference(s) in this release match no row in it; first, %s at %s: %s",
				len(dangling.Issues), first.Namespace, first.Pointer, first.Message),
			map[string]any{"errors": dangling.Issues}}, true
	case errors.Is(err, store.ErrNamespaceArchived):
		msg := "this namespace is archived; unarchive it to release it"
		if errors.As(err, &archived) {
			msg = "namespace " + archived.Namespace + " is archived; unarchive it to release it"
		}
		return &problem{http.StatusConflict, "namespace_archived", msg, nil}, true
	case errors.As(err, &stale):
		return &problem{http.StatusConflict, "stale_release",
			fmt.Sprintf("channel %s has moved from release %d to %d", stale.Channel, stale.Base, stale.Current), nil}, true
	case errors.As(err, &unknown):
		return &problem{http.StatusNotFound, "not_found", "no such " + unknown.Kind + ": " + unknown.Name, nil}, true
	case errors.As(err, &notIn):
		return &problem{http.StatusNotFound, "not_found",
			fmt.Sprintf("release %d is not a release of channel %s", notIn.ReleaseID, notIn.Channel), nil}, true
	case errors.Is(err, store.ErrNoReleaseChanges):
		return &problem{http.StatusConflict, "no_changes", "the change would not alter the channel", nil}, true
	case errors.Is(err, store.ErrChannelNotFound):
		return &problem{http.StatusBadRequest, "validation_failed", "no such channel", nil}, true
	}
	return nil, false
}

// proposalItem is one proposal on the wire. Summary is the diff's counts; the full
// before/after snapshot is DiffSummary and is carried only by the single-proposal read.
type proposalItem struct {
	ID               int64           `json:"id"`
	Kind             string          `json:"kind"`
	Channel          string          `json:"channel"`
	Status           string          `json:"status"`
	Message          string          `json:"message"`
	Payload          json.RawMessage `json:"payload"`
	BaseReleaseID    int64           `json:"base_release_id"`
	Summary          json.RawMessage `json:"summary"`
	AuthorID         string          `json:"author_id"`
	AuthorName       string          `json:"author_name"`
	AuthorKind       string          `json:"author_kind"` // staff or service_account: the review screen marks agents
	ReviewerID       *string         `json:"reviewer_id"`
	ReviewerName     *string         `json:"reviewer_name"`
	DecisionReason   *string         `json:"decision_reason"`
	CreatedAt        time.Time       `json:"created_at"`
	DecidedAt        *time.Time      `json:"decided_at"`
	AppliedReleaseID *int64          `json:"applied_release_id"`
	Error            *string         `json:"error"`

	// A schema proposal names a namespace and schema versions where the other kinds name
	// a channel and releases; its channel is "" and its base_release_id 0, and these
	// three are null on the other kinds.
	Namespace            *string `json:"namespace"`
	BaseSchemaVersion    *int    `json:"base_schema_version"`
	AppliedSchemaVersion *int    `json:"applied_schema_version"`
}

// proposalDetail is the single-proposal read: the item plus the stored diff and where the
// channel head (or, for a schema proposal, the schema) is now, so a reviewer sees whether
// the world has moved since the proposal was written.
type proposalDetail struct {
	proposalItem
	DiffSummary          json.RawMessage `json:"diff_summary"`
	CurrentHeadReleaseID int64           `json:"current_head_release_id"`
	CurrentSchemaVersion *int            `json:"current_schema_version,omitempty"`
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func proposalItemFrom(p store.Proposal) proposalItem {
	var diff struct {
		Summary json.RawMessage `json:"summary"`
	}
	_ = json.Unmarshal(p.DiffSummary, &diff)
	var body struct {
		Message string `json:"message"`
		Release *int64 `json:"release_id"`
	}
	_ = json.Unmarshal(p.Payload, &body)
	message := strings.TrimSpace(body.Message)
	if message == "" && p.Kind == store.KindRollback && body.Release != nil {
		message = "roll back to release " + strconv.FormatInt(*body.Release, 10)
	}
	item := proposalItem{
		ID: p.ID, Kind: p.Kind, Channel: p.Channel, Status: p.Status, Message: message,
		Payload: p.Payload, BaseReleaseID: p.BaseReleaseID, Summary: nullable(diff.Summary),
		AuthorID: p.AuthorID, AuthorName: p.AuthorName, AuthorKind: orStaff(p.AuthorKind),
		ReviewerID: strPtr(p.ReviewerID), ReviewerName: strPtr(p.ReviewerName),
		DecisionReason: strPtr(p.DecisionReason), CreatedAt: p.CreatedAt, DecidedAt: p.DecidedAt,
		AppliedReleaseID: p.AppliedReleaseID, Error: strPtr(p.Error),
	}
	if p.Kind == store.KindSchema {
		base := p.BaseSchemaVersion
		item.Namespace, item.BaseSchemaVersion, item.AppliedSchemaVersion = strPtr(p.Namespace), &base, p.AppliedSchemaVersion
	}
	return item
}

// createProposalRequest is the POST /proposals body. A schema proposal names a namespace
// and no channel; the other kinds name a channel and no namespace.
type createProposalRequest struct {
	Kind      string          `json:"kind"`
	Channel   string          `json:"channel"`
	Namespace string          `json:"namespace"`
	Payload   json.RawMessage `json:"payload"`
}

// createProposal serves POST /proposals.
func (h *Handlers) createProposal(w http.ResponseWriter, r *http.Request) {
	var req createProposalRequest
	if !readStrictBody(w, r, &req, maxProposalBody) {
		return
	}
	if isNull(req.Payload) || !bytes.HasPrefix(bytes.TrimSpace(req.Payload), []byte("{")) {
		invalid("payload", "payload must be the JSON object the matching direct route takes").write(w, r)
		return
	}
	if req.Kind == store.KindSchema {
		h.createSchemaProposal(w, r, req)
		return
	}
	if req.Namespace != "" {
		invalid("namespace", "only a schema proposal names a namespace").write(w, r)
		return
	}
	spec, gate, ref := specFromPayload(req.Kind, req.Channel, req.Payload)
	if ref != nil {
		ref.write(w, r)
		return
	}
	if !h.agentProposal(w, r, spec) {
		return
	}
	if h.Store == nil {
		h.internalError(w, r, errors.New("no store configured"))
		return
	}
	if spec.Kind == store.KindRelease && !h.agentRelease(w, r, spec.Channel, spec.Publish) {
		return
	}
	if spec.Kind == store.KindRelease && gate != nil {
		fail, err := h.gateRefusal(r, spec.Channel, gate.cu, spec.Publish.MinClientVersion, spec.BaseReleaseID, gate.previewID, false)
		if err != nil {
			h.internalError(w, r, err)
			return
		}
		if fail != nil {
			fail.write(w, r)
			return
		}
		if !h.removalsConfirmed(w, r, spec.Channel, spec.BaseReleaseID, spec.Publish.AssetSHA256,
			spec.Publish.ClientUpdate, gate.confirmRemovals) {
			return
		}
	}

	p, err := h.Store.CreateProposal(r.Context(), spec, req.Payload, actorFrom(r), h.Blobs)
	if err != nil {
		if ref, ok := applyRefusal(err); ok {
			ref.write(w, r)
			return
		}
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, proposalItemFrom(p))
}

// proposalListResponse wraps a page. ApprovalChannels is the CONFIG_APPROVAL_CHANNELS
// list, so the console can tell a live_ops user which channels need a proposal without a
// route of its own; PendingCount is across all channels and filters.
type proposalListResponse struct {
	Proposals        []proposalItem `json:"proposals"`
	NextBefore       *int64         `json:"next_before"`
	PendingCount     int            `json:"pending_count"`
	ApprovalChannels []string       `json:"approval_channels"`
}

func (h *Handlers) approvalChannels() []string {
	if h.ApprovalChannels == nil {
		return []string{}
	}
	return h.ApprovalChannels
}

// listProposals serves GET /proposals?status=&channel=&kind=&namespace=&before=&limit=.
func (h *Handlers) listProposals(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	status, ch, kind, ns := q.Get("status"), q.Get("channel"), q.Get("kind"), q.Get("namespace")
	if status != "" && !store.ValidProposalStatus(status) {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "status is not a proposal status")
		return
	}
	switch kind {
	case "", store.KindRelease, store.KindPromote, store.KindRollback, store.KindSchema:
	default:
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "kind must be one of release, promote, rollback or schema")
		return
	}
	if ch != "" && !validChannel(ch) {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "channel must be one of dev, staging or live")
		return
	}
	before, ok := parseReleaseBefore(q.Get("before"))
	if !ok {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "before must be a positive integer")
		return
	}
	limit, ok := parseVersionLimit(q.Get("limit"))
	if !ok {
		WriteError(w, r, http.StatusBadRequest, "validation_failed",
			fmt.Sprintf("limit must be an integer between 1 and %d", maxVersionLimit))
		return
	}
	if h.Store == nil {
		h.internalError(w, r, errors.New("no store configured"))
		return
	}
	list, next, pending, err := h.Store.ListProposalsBy(r.Context(),
		store.ProposalFilter{Status: status, Channel: ch, Kind: kind, Namespace: ns}, before, limit)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	items := make([]proposalItem, 0, len(list))
	for _, p := range list {
		items = append(items, proposalItemFrom(p))
	}
	writeJSON(w, http.StatusOK, proposalListResponse{
		Proposals: items, NextBefore: next, PendingCount: pending, ApprovalChannels: h.approvalChannels(),
	})
}

func proposalID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", "id must be a positive integer")
		return 0, false
	}
	return id, true
}

// proposalError maps the store's proposal errors; the rest fall through to applyRefusal
// and then to a 500.
func (h *Handlers) proposalError(w http.ResponseWriter, r *http.Request, err error) {
	var state *store.ProposalStateError
	var stale *store.StaleProposalError
	var staleSchema *store.StaleSchemaProposalError
	switch {
	case errors.As(err, &staleSchema):
		WriteErrorDetails(w, r, http.StatusConflict, "stale_revision", err.Error(), map[string]any{
			"base_schema_version": staleSchema.Base, "current_schema_version": staleSchema.Current,
			"conflicts": conflictEntries(staleSchema.Conflicts),
		})
	case errors.Is(err, store.ErrNamespaceNotFound):
		WriteError(w, r, http.StatusNotFound, "not_found", "no such namespace")
	case errors.Is(err, store.ErrProposalNotFound):
		WriteError(w, r, http.StatusNotFound, "not_found", "no such proposal")
	case errors.Is(err, store.ErrNotProposalAuthor):
		WriteError(w, r, http.StatusForbidden, "not_author", "only the author may withdraw a proposal")
	case errors.As(err, &state):
		WriteErrorDetails(w, r, http.StatusConflict, "proposal_not_pending", err.Error(), map[string]string{"status": state.Status})
	case errors.As(err, &stale):
		WriteErrorDetails(w, r, http.StatusConflict, "stale_revision", err.Error(),
			map[string]int64{"base_release_id": stale.Base, "head_release_id": stale.Current})
	default:
		if ref, ok := applyRefusal(err); ok {
			ref.write(w, r)
			return
		}
		h.internalError(w, r, err)
	}
}

// getProposal serves GET /proposals/{id}.
func (h *Handlers) getProposal(w http.ResponseWriter, r *http.Request) {
	id, ok := proposalID(w, r)
	if !ok {
		return
	}
	if h.Store == nil {
		h.internalError(w, r, errors.New("no store configured"))
		return
	}
	p, err := h.Store.GetProposal(r.Context(), id)
	if err != nil {
		h.proposalError(w, r, err)
		return
	}
	if p.Kind == store.KindSchema {
		detail := proposalDetail{proposalItem: proposalItemFrom(p), DiffSummary: p.DiffSummary}
		latest, err := h.Store.LatestSchema(r.Context(), p.Namespace)
		switch {
		case err == nil:
			detail.CurrentSchemaVersion = &latest.SchemaVersion
		case !errors.Is(err, store.ErrNamespaceNotFound):
			h.internalError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, detail)
		return
	}
	head, err := h.Store.HeadRelease(r.Context(), p.Channel)
	if err != nil {
		h.internalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, proposalDetail{
		proposalItem: proposalItemFrom(p), DiffSummary: p.DiffSummary, CurrentHeadReleaseID: head,
	})
}

// withdrawProposal serves POST /proposals/{id}/withdraw: the author, pending only.
func (h *Handlers) withdrawProposal(w http.ResponseWriter, r *http.Request) {
	id, ok := proposalID(w, r)
	if !ok {
		return
	}
	if h.Store == nil {
		h.internalError(w, r, errors.New("no store configured"))
		return
	}
	if claims := auth.ClaimsFrom(r.Context()); claims != nil && claims.IsServiceAccount() {
		// An agent shares its owner's subject, so the author check alone would let it
		// withdraw the owner's own proposals. It may take back only what an agent wrote.
		cur, err := h.Store.GetProposal(r.Context(), id)
		if err != nil {
			h.proposalError(w, r, err)
			return
		}
		if !agentMayWithdraw(claims, cur) {
			WriteError(w, r, http.StatusForbidden, "agent_cannot_withdraw",
				"a service account may withdraw only proposals it wrote itself")
			return
		}
	}
	p, err := h.Store.Withdraw(r.Context(), id, actorFrom(r))
	if err != nil {
		h.proposalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, proposalItemFrom(p))
}

type rejectProposalRequest struct {
	Reason string `json:"reason"`
}

// rejectProposal serves POST /proposals/{id}/reject: an admin, with a reason.
func (h *Handlers) rejectProposal(w http.ResponseWriter, r *http.Request) {
	if !h.agentCannotDecide(w, r) {
		return
	}
	id, ok := proposalID(w, r)
	if !ok {
		return
	}
	var req rejectProposalRequest
	if !readStrictBody(w, r, &req, maxReleaseBody) {
		return
	}
	reason := strings.TrimSpace(req.Reason)
	switch {
	case reason == "":
		invalid("reason", "reason is required").write(w, r)
		return
	case utf8.RuneCountInString(reason) > maxDecisionReason:
		invalid("reason", fmt.Sprintf("reason must be at most %d characters", maxDecisionReason)).write(w, r)
		return
	}
	if h.Store == nil {
		h.internalError(w, r, errors.New("no store configured"))
		return
	}
	p, err := h.Store.Reject(r.Context(), id, actorFrom(r), reason)
	if err != nil {
		h.proposalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, proposalItemFrom(p))
}

// approveResponse is a successful approval: the proposal as it now stands and the release
// the change produced (for a rollback, the release the head moved back to).
type approveResponse struct {
	Proposal proposalItem    `json:"proposal"`
	Release  releaseResponse `json:"release"`
}

// approveProposal serves POST /proposals/{id}/approve: an admin. The self-approval of an
// admin's own proposal is allowed and is recorded as such in the audit entry.
func (h *Handlers) approveProposal(w http.ResponseWriter, r *http.Request) {
	if !h.agentCannotDecide(w, r) {
		return
	}
	id, ok := proposalID(w, r)
	if !ok {
		return
	}
	if h.Store == nil {
		h.internalError(w, r, errors.New("no store configured"))
		return
	}
	p, err := h.Store.GetProposal(r.Context(), id)
	if err != nil {
		h.proposalError(w, r, err)
		return
	}
	if p.Kind == store.KindSchema {
		h.approveSchemaProposal(w, r, p)
		return
	}
	spec, _, ref := specFromPayload(p.Kind, p.Channel, p.Payload)
	if ref != nil {
		// The payload was validated on submit; one that no longer is came from outside.
		h.internalError(w, r, fmt.Errorf("stored proposal %d payload: %s", p.ID, ref.message))
		return
	}
	done, rel, err := h.Store.Approve(r.Context(), id, actorFrom(r), spec, h.Blobs)
	if err != nil {
		h.proposalError(w, r, err)
		return
	}
	if p.Kind == store.KindRelease && h.Published != nil {
		h.Published(p.Channel)
	}
	writeJSON(w, http.StatusOK, approveResponse{Proposal: proposalItemFrom(done), Release: releaseResponseFrom(rel)})
}
