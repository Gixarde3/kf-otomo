package store

// Schema proposals (migration 00010): a live_ops member's change to a namespace's schema,
// which an admin approves into the next schema_version. Like the release proposals in
// proposals.go, the change is not new code: submit runs applySchemaChangesTx, the body
// PATCH /namespaces/{ns}/schema runs, inside a savepoint it then rolls back, and approve
// runs it for real inside the transaction that marks the proposal applied. Withdraw and
// Reject are the shared ones in proposals.go; lockPending and decide handle both tables.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// StaleSchemaProposalError is returned by ApproveSchema when the change set no longer
// merges onto the schema: a save made since the proposal was written changed an element
// it changes too. The proposal has been marked stale before this is returned.
type StaleSchemaProposalError struct {
	Namespace string
	Base      int
	Current   int
	Conflicts []ConflictReport
}

func (e *StaleSchemaProposalError) Error() string {
	return fmt.Sprintf("the %s schema has moved from version %d to %d since the proposal was written, and part of it changed the same elements",
		e.Namespace, e.Base, e.Current)
}

// schemaSide is one half of a schema proposal's snapshot.
type schemaSide struct {
	SchemaVersion int             `json:"schema_version,omitempty"`
	Schema        json.RawMessage `json:"schema"`
}

type schemaSnapshot struct {
	Before  schemaSide     `json:"before"`
	After   schemaSide     `json:"after"`
	Summary map[string]any `json:"summary"`
}

// CreateSchemaProposal validates a schema change set by applying it inside a savepoint,
// with check, exactly as PATCH /namespaces/{ns}/schema would (so every error that route
// returns is returned here, with the same type, and a conflicting change set returns
// ErrConflict with the ApplyResult the PATCH would answer with). It snapshots the schema
// before and after, rolls the savepoint back, and stores the proposal and its
// proposal.submit audit entry.
//
// notes, when non-nil, is called after check has run and its members are added to the
// snapshot's summary: what the check warned about and what it let through, which only the
// caller can describe.
func (d *DB) CreateSchemaProposal(ctx context.Context, ns string, cs *ChangeSet, payload json.RawMessage,
	check SchemaCheck, notes func() map[string]any, author Entry) (Proposal, ApplyResult, error) {
	var (
		out    Proposal
		result ApplyResult
	)
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return fmt.Errorf("store: savepoint: %w", err)
		}
		var previous Schema
		result, previous, err = applySchemaChangesTx(ctx, sp, ns, cs, check,
			Entry{ActorID: author.ActorID, ActorName: author.ActorName}, nil)
		var diff json.RawMessage
		if err == nil {
			summary := map[string]any{"changes": len(cs.Changes)}
			if notes != nil {
				for k, v := range notes() {
					summary[k] = v
				}
			}
			diff, err = json.Marshal(schemaSnapshot{
				Before:  schemaSide{SchemaVersion: previous.SchemaVersion, Schema: previous.Body},
				After:   schemaSide{Schema: result.Schema.Body},
				Summary: summary,
			})
			if err != nil {
				err = fmt.Errorf("store: encode schema snapshot: %w", err)
			}
		}
		if rbErr := sp.Rollback(ctx); rbErr != nil && err == nil {
			err = fmt.Errorf("store: roll back dry run: %w", rbErr)
		}
		if err != nil {
			return err
		}

		out, err = scanProposal(tx.QueryRow(ctx,
			`INSERT INTO config_schema_proposal (namespace, payload, base_schema_version, diff_summary, author_id, author_name, author_kind, author_sa)
			 VALUES ($1, $2, $3, $4, $5, $6, COALESCE(NULLIF($7::text, ''), 'staff'), NULLIF($8::text, '')) RETURNING `+schemaProposalColumns,
			ns, []byte(payload), cs.BaseSchemaVersion, []byte(diff), author.ActorID, author.ActorName, author.ActorKind, author.ServiceAccountID))
		if err != nil {
			return fmt.Errorf("store: insert schema proposal: %w", err)
		}
		audit := author
		audit.Action = "proposal.submit"
		audit.Target = ns
		audit.Details = map[string]any{"proposal_id": out.ID, "kind": KindSchema, "base_schema_version": cs.BaseSchemaVersion}
		return WriteAudit(ctx, tx, audit)
	})
	if err != nil {
		return Proposal{}, result, err
	}
	return out, ApplyResult{}, nil
}

// ApproveSchema applies a pending schema proposal as reviewer. In one transaction it
// locks the proposal row, applies cs (the proposal's change set, decoded by the caller)
// with check, the way PATCH /namespaces/{ns}/schema does, attributed to reviewer and
// naming the proposer in the schema.replace audit entry, and marks the proposal applied.
//
// If the change set no longer merges (a save since has changed the same elements), the
// proposal is marked stale (and audited) and a *StaleSchemaProposalError is returned. If
// failed reports true for the error (the caller's refusals: the schema no longer
// compiles, or its references are broken now) or the namespace is archived or gone, the
// proposal is marked failed with the reason and the original error is returned. Any other
// error, such as the check refusing data the change would break, leaves it pending, so
// the reviewer can fix the data or approve again accepting the breakage.
func (d *DB) ApproveSchema(ctx context.Context, id int64, reviewer Entry, cs *ChangeSet, check SchemaCheck,
	failed func(error) bool) (Proposal, Schema, error) {
	var (
		out   Proposal
		saved Schema
		stale *StaleSchemaProposalError
	)
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		p, err := lockPending(ctx, tx, id)
		if err != nil {
			return err
		}
		if p.Kind != KindSchema {
			return fmt.Errorf("store: proposal %d is a %s proposal, not a schema proposal", p.ID, p.Kind)
		}

		sp, err := tx.Begin(ctx)
		if err != nil {
			return fmt.Errorf("store: savepoint: %w", err)
		}
		result, _, err := applySchemaChangesTx(ctx, sp, p.Namespace, cs, check, reviewer, map[string]any{
			"proposal_id":   p.ID,
			"proposer_id":   p.AuthorID,
			"proposer_name": p.AuthorName,
		})
		if errors.Is(err, ErrConflict) || errors.Is(err, ErrStaleSchema) {
			if rbErr := sp.Rollback(ctx); rbErr != nil {
				return fmt.Errorf("store: roll back approval: %w", rbErr)
			}
			stale = &StaleSchemaProposalError{
				Namespace: p.Namespace, Base: p.BaseSchemaVersion,
				Current: result.Schema.SchemaVersion, Conflicts: result.Conflicts,
			}
			out, err = decide(ctx, tx, p, StatusStale, reviewer, "", stale.Error(), nil, "proposal.stale",
				map[string]any{"reviewer_id": reviewer.ActorID, "reviewer_name": reviewer.ActorName,
					"current_schema_version": result.Schema.SchemaVersion})
			return err
		}
		if err != nil {
			return err
		}
		if err := sp.Commit(ctx); err != nil {
			return fmt.Errorf("store: release savepoint: %w", err)
		}
		saved = result.Schema
		applied := int64(saved.SchemaVersion)
		out, err = decide(ctx, tx, p, StatusApplied, reviewer, "", "", &applied, "proposal.approve", map[string]any{
			"reviewer_id": reviewer.ActorID, "reviewer_name": reviewer.ActorName,
			"self_approved": reviewer.ActorID == p.AuthorID, "schema_version": saved.SchemaVersion,
		})
		return err
	})
	if err == nil && stale != nil {
		return out, Schema{}, stale
	}
	if err == nil {
		return out, saved, nil
	}
	if errors.Is(err, ErrNamespaceArchived) || errors.Is(err, ErrNamespaceNotFound) || (failed != nil && failed(err)) {
		if mark := d.markFailed(ctx, id, reviewer, err); mark != nil {
			return Proposal{}, Schema{}, mark
		}
	}
	return Proposal{}, Schema{}, err
}
