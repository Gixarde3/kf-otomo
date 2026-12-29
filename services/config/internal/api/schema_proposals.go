// Schema proposals: a live_ops member proposes a change to a namespace's schema and an
// admin approves it into the next schema version (design/02-config.md §5c, "Schema
// proposals"). Saving a schema directly stays an admin act (PUT and PATCH
// /namespaces/{ns}/schema); this is how the rest of the team asks for one.
//
// A schema proposal goes through the same /proposals routes as a release proposal, with
// kind "schema" and a namespace in place of a channel. Its payload is the PATCH body (a
// change set against base_schema_version) plus an optional message, and the store runs the
// PATCH's own save on it: in a savepoint on submit, for real on approve. So a proposal is
// refused on submit for exactly what the PATCH would refuse, with the same answer, except
// for breaking existing data: that is recorded on the proposal for the reviewer, who
// accepts it (approve?accept_breaking=true) or sends it back.

package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"unicode/utf8"

	"github.com/otomo-live/otomo/services/config/internal/auth"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// schemaProposalPayload is a schema proposal's payload: the PATCH /namespaces/{ns}/schema
// body, plus a message telling the reviewer what the change is for.
type schemaProposalPayload struct {
	BaseSchemaVersion *int           `json:"base_schema_version"`
	Changes           []store.Change `json:"changes"`
	Message           string         `json:"message"`
}

// schemaChangeSetFromPayload validates a schema proposal's payload as the PATCH validates
// its body and returns the change set.
func schemaChangeSetFromPayload(raw json.RawMessage) (*store.ChangeSet, *problem) {
	var p schemaProposalPayload
	if err := decodePayload(raw, &p); err != nil {
		return nil, invalid("payload", "payload is not a valid schema change set (base_schema_version, changes and an optional message)")
	}
	if utf8.RuneCountInString(p.Message) > maxPublishMessage {
		return nil, invalid("message", fmt.Sprintf("message must be at most %d characters", maxPublishMessage))
	}
	cs, ve := changeSetRequest{BaseSchemaVersion: p.BaseSchemaVersion, Changes: p.Changes}.schemaChangeSet()
	if ve != nil {
		return nil, invalid(ve.field, ve.message)
	}
	return cs, nil
}

// orEmpty makes a nil finding list encode as [] rather than null.
func orEmpty(f []schemaFinding) []schemaFinding {
	if f == nil {
		return []schemaFinding{}
	}
	return f
}

// createSchemaProposal serves POST /proposals for kind "schema".
func (h *Handlers) createSchemaProposal(w http.ResponseWriter, r *http.Request, req createProposalRequest) {
	switch {
	case req.Channel != "":
		invalid("channel", "a schema proposal names a namespace, not a channel").write(w, r)
		return
	case req.Namespace == "":
		invalid("namespace", "namespace is required for a schema proposal").write(w, r)
		return
	}
	cs, ref := schemaChangeSetFromPayload(req.Payload)
	if ref != nil {
		ref.write(w, r)
		return
	}
	if !h.agentSchemaProposal(w, r, req.Namespace) {
		return
	}
	if h.Store == nil {
		h.internalError(w, r, errors.New("no store configured"))
		return
	}

	// Breakage is let through and recorded: whether to accept it is the reviewer's call.
	guard := &schemaGuard{h: h, acceptBreaking: true}
	notes := func() map[string]any {
		return map[string]any{
			"warnings": orEmpty(guard.plainWarnings()),
			"breaking": orEmpty(guard.accepted),
		}
	}
	p, result, err := h.Store.CreateSchemaProposal(r.Context(), req.Namespace, cs, req.Payload, guard.check, notes, actorFrom(r))
	if err != nil {
		h.writeSchemaChangeError(w, r, req.Namespace, cs, result, err, guard.warnings)
		return
	}
	writeJSON(w, http.StatusCreated, proposalItemFrom(p))
}

// agentSchemaProposal refuses a service account a schema proposal for a namespace outside
// its scope. Proposing is what a propose-only account is for, so that does not refuse it.
func (h *Handlers) agentSchemaProposal(w http.ResponseWriter, r *http.Request, ns string) bool {
	claims := auth.ClaimsFrom(r.Context())
	if claims == nil || !claims.IsServiceAccount() {
		return true
	}
	if reason := claims.ScopeDenial("", ns); reason != "" {
		WriteErrorDetails(w, r, http.StatusForbidden, "scope_denied", reason, map[string]string{"namespace": ns})
		return false
	}
	return true
}

// isSchemaRefusal reports whether err is the schema itself being refused (it does not
// compile, or its keys or references are broken). Approval marks the proposal failed for
// it: the proposal as written can no longer be applied.
func isSchemaRefusal(err error) bool {
	var refused *errSchemaRefused
	return errors.As(err, &refused)
}

// approveSchemaResponse is a successful schema approval: the proposal as it now stands,
// the schema version it produced, and what the save warned about (including any breakage
// the admin accepted).
type approveSchemaResponse struct {
	Proposal proposalItem    `json:"proposal"`
	Schema   schemaResponse  `json:"schema"`
	Warnings []schemaFinding `json:"warnings"`
}

// approveSchemaProposal serves POST /proposals/{id}/approve for a schema proposal. The
// change set is merged onto the schema as it is now, as a PATCH would merge it, and the
// save's checks run again: data may have changed since the proposal was written.
//
//   - 409 stale_revision: a save since changed the same elements; the proposal is stale.
//   - 400 validation_failed: the schema is refused now; the proposal is failed.
//   - 409 breaking_change: it would break existing data; the proposal stays pending, and
//     approving again with accept_breaking=true applies it anyway.
func (h *Handlers) approveSchemaProposal(w http.ResponseWriter, r *http.Request, p store.Proposal) {
	acceptBreaking, problem := readAcceptBreaking(r)
	if problem != "" {
		WriteError(w, r, http.StatusBadRequest, "validation_failed", problem)
		return
	}
	cs, ref := schemaChangeSetFromPayload(p.Payload)
	if ref != nil {
		// The payload was validated on submit; one that no longer is came from outside.
		h.internalError(w, r, fmt.Errorf("stored proposal %d payload: %s", p.ID, ref.message))
		return
	}
	guard := &schemaGuard{h: h, acceptBreaking: acceptBreaking}
	done, saved, err := h.Store.ApproveSchema(r.Context(), p.ID, actorFrom(r), cs, guard.check, isSchemaRefusal)
	if err != nil {
		if writeSchemaGuardError(w, r, err, guard.warnings) {
			return
		}
		h.proposalError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, approveSchemaResponse{
		Proposal: proposalItemFrom(done), Schema: schemaResponseFrom(saved), Warnings: orEmpty(guard.warnings),
	})
}
