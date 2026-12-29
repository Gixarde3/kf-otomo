package store

// Change proposals (migration 00006). A proposal is a release, a promote or a rollback
// somebody without the right to do it directly asks an admin to do. The change itself is
// not new code: Approve runs publishTx, promoteTx or rollbackTx, the same bodies the
// direct routes run, inside the transaction that also marks the proposal applied, and
// submit runs them inside a savepoint it then rolls back to validate the payload and
// take the before/after snapshot. One implementation of "what would this release be"
// serves the direct route, the dry run and the approval.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/config/internal/blob"
)

// Proposal kinds and statuses, spelled as the column's CHECK constraints spell them.
const (
	KindRelease  = "release"
	KindPromote  = "promote"
	KindRollback = "rollback"
	// KindSchema is a change to a namespace's schema (migration 00010). It lives in
	// config_schema_proposal and carries a namespace and a base schema version where the
	// other kinds carry a channel and a base release.
	KindSchema = "schema"

	StatusPending   = "pending"
	StatusApproved  = "approved"
	StatusRejected  = "rejected"
	StatusWithdrawn = "withdrawn"
	StatusApplied   = "applied"
	StatusFailed    = "failed"
	StatusStale     = "stale"
)

// ValidProposalStatus reports whether s is one of the seven statuses.
func ValidProposalStatus(s string) bool {
	switch s {
	case StatusPending, StatusApproved, StatusRejected, StatusWithdrawn, StatusApplied, StatusFailed, StatusStale:
		return true
	}
	return false
}

// Proposal is one config_proposal or config_schema_proposal row. A schema proposal has
// Namespace, BaseSchemaVersion and AppliedSchemaVersion where the other kinds have
// Channel, BaseReleaseID and AppliedReleaseID; the other side's fields are zero.
type Proposal struct {
	ID                   int64
	Kind                 string
	Channel              string
	Namespace            string
	Payload              json.RawMessage
	BaseReleaseID        int64
	BaseSchemaVersion    int
	AppliedSchemaVersion *int
	DiffSummary          json.RawMessage
	AuthorID             string
	AuthorName           string
	AuthorKind           string // staff or service_account
	AuthorSA             string // the service account id when AuthorKind is service_account
	Status               string
	ReviewerID           string
	ReviewerName         string
	DecisionReason       string
	CreatedAt            time.Time
	DecidedAt            *time.Time
	AppliedReleaseID     *int64
	Error                string
}

// ApplySpec is a proposal's change in the store's terms: the API layer turns the stored
// payload into one with the same validation the direct route applies. Which fields matter
// depends on Kind: Publish for a release; From and Message for a promote; RollbackTo for
// a rollback. BaseReleaseID is the base for all three.
type ApplySpec struct {
	Kind          string
	Channel       string
	BaseReleaseID int64
	Publish       PublishRequest
	From          string
	Message       string
	RollbackTo    int64
}

// ErrProposalNotFound is returned for an id no row carries.
var ErrProposalNotFound = errors.New("proposal not found")

// ErrNotProposalAuthor is returned by Withdraw when the caller did not write the proposal.
var ErrNotProposalAuthor = errors.New("only the author may withdraw a proposal")

// ProposalStateError is returned when a transition needs a pending proposal and it is
// not: a concurrent approve, reject or withdraw won the row.
type ProposalStateError struct{ Status string }

func (e *ProposalStateError) Error() string {
	return "proposal is " + e.Status + ", not pending"
}

// StaleProposalError is returned by Approve when the channel head is no longer the
// proposal's base. The proposal has been marked stale before this is returned.
type StaleProposalError struct {
	Channel string
	Base    int64
	Current int64
}

func (e *StaleProposalError) Error() string {
	return fmt.Sprintf("channel %s has moved from release %d to %d since the proposal was written",
		e.Channel, e.Base, e.Current)
}

// applyTx runs spec's change inside tx and returns the release it produced (for a
// rollback, the release the head moved to).
func applyTx(ctx context.Context, tx pgx.Tx, spec ApplySpec, actor Entry, blobs *blob.Store, extra map[string]any) (Release, error) {
	switch spec.Kind {
	case KindRelease:
		req := spec.Publish
		req.BaseReleaseID = spec.BaseReleaseID
		return publishTx(ctx, tx, spec.Channel, req, actor, blobs, extra)
	case KindPromote:
		return promoteTx(ctx, tx, spec.Channel, spec.From, spec.BaseReleaseID, spec.Message, actor, extra)
	case KindRollback:
		return rollbackTx(ctx, tx, spec.Channel, spec.RollbackTo, spec.BaseReleaseID, actor, extra)
	}
	return Release{}, fmt.Errorf("store: unknown proposal kind %q", spec.Kind)
}

// manifestSide is one half of a diff snapshot.
type manifestSide struct {
	ReleaseID      *int64          `json:"release_id,omitempty"`
	Manifest       json.RawMessage `json:"manifest"`
	ServerManifest json.RawMessage `json:"server_manifest"`
}

type diffCounts struct {
	ConfigsAdded   int `json:"configs_added"`
	ConfigsChanged int `json:"configs_changed"`
	ConfigsRemoved int `json:"configs_removed"`
	PacksAdded     int `json:"packs_added"`
	PacksRemoved   int `json:"packs_removed"`
	// AssetsAdded and AssetsRemoved are the same counts under the new name; the packs_*
	// pair stays for the deprecation window (design/02-config.md §4a).
	AssetsAdded       int  `json:"assets_added"`
	AssetsRemoved     int  `json:"assets_removed"`
	MinClientVersion  bool `json:"min_client_version_changed"`
	ClientUpdateTouch bool `json:"client_update_changed"`
}

type diffSnapshot struct {
	Before  manifestSide `json:"before"`
	After   manifestSide `json:"after"`
	Summary diffCounts   `json:"summary"`
	// SkippedArchived is what a promote would leave out because the namespace is archived
	// now; the reviewer sees it before approving. Absent for the other kinds.
	SkippedArchived []string `json:"skipped_archived,omitempty"`
}

func nullIfEmpty(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return json.RawMessage("null")
	}
	return raw
}

// buildDiffSnapshot records the head the change was written against and the release it
// would produce, as the two manifest documents the admin UI's own diff already reads,
// plus counts so a list row can say what moved without parsing them.
func buildDiffSnapshot(before, after Release) (json.RawMessage, error) {
	var b, a manifestDoc
	if err := json.Unmarshal(before.Manifest, &b); err != nil {
		return nil, fmt.Errorf("store: decode before manifest: %w", err)
	}
	if err := json.Unmarshal(after.Manifest, &a); err != nil {
		return nil, fmt.Errorf("store: decode after manifest: %w", err)
	}
	bs, as := before.ServerManifest, after.ServerManifest
	var bsRaw, asRaw *[]byte
	if len(bs) > 0 {
		x := []byte(bs)
		bsRaw = &x
	}
	if len(as) > 0 {
		x := []byte(as)
		asRaw = &x
	}
	bServer, err := serverConfig(bsRaw)
	if err != nil {
		return nil, err
	}
	aServer, err := serverConfig(asRaw)
	if err != nil {
		return nil, err
	}

	var c diffCounts
	for _, pair := range [][2]map[string]manifestConfig{{b.Config, a.Config}, {bServer, aServer}} {
		for ns, now := range pair[1] {
			was, ok := pair[0][ns]
			switch {
			case !ok:
				c.ConfigsAdded++
			case was != now:
				c.ConfigsChanged++
			}
		}
		for ns := range pair[0] {
			if _, ok := pair[1][ns]; !ok {
				c.ConfigsRemoved++
			}
		}
	}
	have := map[string]bool{}
	for _, p := range b.assetList() {
		have[p.SHA256] = true
	}
	want := map[string]bool{}
	for _, p := range a.assetList() {
		want[p.SHA256] = true
		if !have[p.SHA256] {
			c.AssetsAdded++
		}
	}
	for sha := range have {
		if !want[sha] {
			c.AssetsRemoved++
		}
	}
	c.PacksAdded, c.PacksRemoved = c.AssetsAdded, c.AssetsRemoved
	c.MinClientVersion = b.MinClientVersion != a.MinClientVersion
	c.ClientUpdateTouch = !SameJSON(b.ClientUpdate, a.ClientUpdate)

	bid := before.ReleaseID
	out, err := json.Marshal(diffSnapshot{
		Before:          manifestSide{ReleaseID: &bid, Manifest: before.Manifest, ServerManifest: nullIfEmpty(before.ServerManifest)},
		After:           manifestSide{Manifest: after.Manifest, ServerManifest: nullIfEmpty(after.ServerManifest)},
		Summary:         c,
		SkippedArchived: after.SkippedArchived,
	})
	if err != nil {
		return nil, fmt.Errorf("store: encode diff snapshot: %w", err)
	}
	return out, nil
}

// proposalColumns reads a config_proposal row, schemaProposalColumns a
// config_schema_proposal row and allProposalColumns the config_proposal_all view, all in
// the one order scanProposal takes.
const (
	proposalColumns = `id, kind, channel, NULL::text, payload, base_release_id, NULL::integer, diff_summary,
	author_id, author_name, author_kind, COALESCE(author_sa, ''), status, reviewer_id, reviewer_name, decision_reason,
	created_at, decided_at, applied_release_id, NULL::integer, error`
	schemaProposalColumns = `id, 'schema'::text, NULL::text, namespace, payload, NULL::bigint, base_schema_version, diff_summary,
	author_id, author_name, author_kind, COALESCE(author_sa, ''), status, reviewer_id, reviewer_name, decision_reason,
	created_at, decided_at, NULL::bigint, applied_schema_version, error`
	allProposalColumns = `id, kind, channel, namespace, payload, base_release_id, base_schema_version, diff_summary,
	author_id, author_name, author_kind, COALESCE(author_sa, ''), status, reviewer_id, reviewer_name, decision_reason,
	created_at, decided_at, applied_release_id, applied_schema_version, error`
)

func scanProposal(row pgx.Row) (Proposal, error) {
	var (
		p                           Proposal
		payload, diff               []byte
		channel, namespace          *string
		baseRelease                 *int64
		baseSchema                  *int
		reviewerID, reviewerName    *string
		decisionReason, proposalErr *string
	)
	err := row.Scan(&p.ID, &p.Kind, &channel, &namespace, &payload, &baseRelease, &baseSchema, &diff,
		&p.AuthorID, &p.AuthorName, &p.AuthorKind, &p.AuthorSA, &p.Status, &reviewerID, &reviewerName, &decisionReason,
		&p.CreatedAt, &p.DecidedAt, &p.AppliedReleaseID, &p.AppliedSchemaVersion, &proposalErr)
	if err != nil {
		return Proposal{}, err
	}
	p.Payload, p.DiffSummary = payload, diff
	deref := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	p.Channel, p.Namespace = deref(channel), deref(namespace)
	if baseRelease != nil {
		p.BaseReleaseID = *baseRelease
	}
	if baseSchema != nil {
		p.BaseSchemaVersion = *baseSchema
	}
	p.ReviewerID, p.ReviewerName = deref(reviewerID), deref(reviewerName)
	p.DecisionReason, p.Error = deref(decisionReason), deref(proposalErr)
	return p, nil
}

// CreateProposal validates spec by running its change inside a savepoint (so every error
// the direct route would return is returned here, with the same type), takes the
// before/after snapshot, rolls the savepoint back, and stores the proposal and its
// proposal.submit audit entry. spec.BaseReleaseID must be the channel head.
func (d *DB) CreateProposal(ctx context.Context, spec ApplySpec, payload json.RawMessage, author Entry, blobs *blob.Store) (Proposal, error) {
	var out Proposal
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		sp, err := tx.Begin(ctx)
		if err != nil {
			return fmt.Errorf("store: savepoint: %w", err)
		}
		after, err := applyTx(ctx, sp, spec, Entry{ActorID: author.ActorID, ActorName: author.ActorName}, blobs, nil)
		var diff json.RawMessage
		if err == nil {
			var before Release
			before, err = readReleaseTx(ctx, sp, spec.BaseReleaseID)
			if err == nil {
				diff, err = buildDiffSnapshot(before, after)
			}
		}
		if rbErr := sp.Rollback(ctx); rbErr != nil && err == nil {
			err = fmt.Errorf("store: roll back dry run: %w", rbErr)
		}
		if err != nil {
			return err
		}

		out, err = scanProposal(tx.QueryRow(ctx,
			`INSERT INTO config_proposal (kind, channel, payload, base_release_id, diff_summary, author_id, author_name, author_kind, author_sa)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, COALESCE(NULLIF($8::text, ''), 'staff'), NULLIF($9::text, '')) RETURNING `+proposalColumns,
			spec.Kind, spec.Channel, []byte(payload), spec.BaseReleaseID, []byte(diff), author.ActorID, author.ActorName, author.ActorKind, author.ServiceAccountID))
		if err != nil {
			return fmt.Errorf("store: insert proposal: %w", err)
		}
		audit := author
		audit.Action = "proposal.submit"
		audit.Target = spec.Channel
		audit.Details = map[string]any{"proposal_id": out.ID, "kind": spec.Kind, "base_release_id": spec.BaseReleaseID}
		return WriteAudit(ctx, tx, audit)
	})
	if err != nil {
		return Proposal{}, err
	}
	return out, nil
}

// GetProposal reads one proposal.
func (d *DB) GetProposal(ctx context.Context, id int64) (Proposal, error) {
	p, err := scanProposal(d.Pool.QueryRow(ctx,
		`SELECT `+allProposalColumns+` FROM config_proposal_all WHERE id = $1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return Proposal{}, ErrProposalNotFound
	}
	if err != nil {
		return Proposal{}, fmt.Errorf("store: read proposal: %w", err)
	}
	return p, nil
}

// ProposalFilter narrows a proposal listing; an empty field matches anything. Channel
// matches only release, promote and rollback proposals, and Namespace only schema ones.
type ProposalFilter struct {
	Status    string
	Channel   string
	Kind      string
	Namespace string
}

// ListProposals returns proposals newest first, optionally filtered by status and
// channel (empty means any), paged by an id cursor like the release history. It also
// returns the number of pending proposals of every kind, for the console's badge.
func (d *DB) ListProposals(ctx context.Context, status, channel string, before *int64, limit int) ([]Proposal, *int64, int, error) {
	return d.ListProposalsBy(ctx, ProposalFilter{Status: status, Channel: channel}, before, limit)
}

// ListProposalsBy is ListProposals with every filter.
func (d *DB) ListProposalsBy(ctx context.Context, f ProposalFilter, before *int64, limit int) ([]Proposal, *int64, int, error) {
	rows, err := d.Pool.Query(ctx,
		`SELECT `+allProposalColumns+` FROM config_proposal_all
		  WHERE ($1 = '' OR status = $1) AND ($2 = '' OR channel = $2)
		    AND ($3 = '' OR kind = $3) AND ($4 = '' OR namespace = $4)
		    AND ($5::bigint IS NULL OR id < $5)
		  ORDER BY id DESC LIMIT $6`, f.Status, f.Channel, f.Kind, f.Namespace, before, limit+1)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("store: list proposals: %w", err)
	}
	defer rows.Close()
	var list []Proposal
	for rows.Next() {
		p, err := scanProposal(rows)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("store: scan proposal: %w", err)
		}
		list = append(list, p)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, fmt.Errorf("store: list proposals: %w", err)
	}
	var next *int64
	if len(list) > limit {
		list = list[:limit]
		last := list[len(list)-1].ID
		next = &last
	}
	var pending int
	if err := d.Pool.QueryRow(ctx,
		`SELECT count(*) FROM config_proposal_all WHERE status = 'pending'`).Scan(&pending); err != nil {
		return nil, nil, 0, fmt.Errorf("store: count pending proposals: %w", err)
	}
	return list, next, pending, nil
}

// lockPending reads the proposal FOR UPDATE and requires it to be pending, so two
// concurrent decisions on one proposal serialise on the row and the loser sees the
// winner's status. The id may name a row of either table; both draw from one sequence.
func lockPending(ctx context.Context, tx pgx.Tx, id int64) (Proposal, error) {
	p, err := scanProposal(tx.QueryRow(ctx,
		`SELECT `+proposalColumns+` FROM config_proposal WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		p, err = scanProposal(tx.QueryRow(ctx,
			`SELECT `+schemaProposalColumns+` FROM config_schema_proposal WHERE id = $1 FOR UPDATE`, id))
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return Proposal{}, ErrProposalNotFound
	}
	if err != nil {
		return Proposal{}, fmt.Errorf("store: lock proposal: %w", err)
	}
	if p.Status != StatusPending {
		return Proposal{}, &ProposalStateError{Status: p.Status}
	}
	return p, nil
}

// decide records a terminal status on a locked proposal and its audit entry. applied is
// the release a release, promote or rollback produced, or the schema version a schema
// proposal produced.
func decide(ctx context.Context, tx pgx.Tx, p Proposal, status string, actor Entry, reason, errText string,
	applied *int64, action string, details map[string]any) (Proposal, error) {
	table, columns, appliedColumn, target := "config_proposal", proposalColumns, "applied_release_id", p.Channel
	if p.Kind == KindSchema {
		table, columns, appliedColumn, target = "config_schema_proposal", schemaProposalColumns, "applied_schema_version", p.Namespace
	}
	out, err := scanProposal(tx.QueryRow(ctx,
		`UPDATE `+table+`
		    SET status = $2, reviewer_id = CASE WHEN $2::text = 'withdrawn' THEN NULL ELSE $3::text END,
		        reviewer_name = CASE WHEN $2::text = 'withdrawn' THEN NULL ELSE $4::text END, decision_reason = NULLIF($5, ''),
		        decided_at = now(), `+appliedColumn+` = $6, error = NULLIF($7, '')
		  WHERE id = $1 RETURNING `+columns,
		p.ID, status, actor.ActorID, actor.ActorName, reason, applied, errText))
	if err != nil {
		return Proposal{}, fmt.Errorf("store: update proposal: %w", err)
	}
	audit := actor
	audit.Action = action
	audit.Target = target
	d := map[string]any{
		"proposal_id": p.ID, "kind": p.Kind,
		"author_id": p.AuthorID, "author_name": p.AuthorName,
	}
	if p.Kind == KindSchema {
		d["base_schema_version"] = p.BaseSchemaVersion
	} else {
		d["base_release_id"] = p.BaseReleaseID
	}
	for k, v := range details {
		d[k] = v
	}
	audit.Details = d
	if err := WriteAudit(ctx, tx, audit); err != nil {
		return Proposal{}, err
	}
	return out, nil
}

// Withdraw lets the author take back a pending proposal.
func (d *DB) Withdraw(ctx context.Context, id int64, actor Entry) (Proposal, error) {
	var out Proposal
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		p, err := lockPending(ctx, tx, id)
		if err != nil {
			return err
		}
		if p.AuthorID != actor.ActorID {
			return ErrNotProposalAuthor
		}
		out, err = decide(ctx, tx, p, StatusWithdrawn, actor, "", "", nil, "proposal.withdraw", nil)
		return err
	})
	return out, err
}

// Reject records an admin's refusal; reason is required by the API layer.
func (d *DB) Reject(ctx context.Context, id int64, reviewer Entry, reason string) (Proposal, error) {
	var out Proposal
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		p, err := lockPending(ctx, tx, id)
		if err != nil {
			return err
		}
		out, err = decide(ctx, tx, p, StatusRejected, reviewer, reason, "", nil, "proposal.reject",
			map[string]any{"reviewer_id": reviewer.ActorID, "reviewer_name": reviewer.ActorName, "reason": reason})
		return err
	})
	return out, err
}

// isApplyRefusal reports whether err is the change itself being impossible, as opposed
// to a database fault: those mark the proposal failed, the rest leave it pending so the
// approver can retry.
func isApplyRefusal(err error) bool {
	var unknown *UnknownTargetError
	var notIn *ReleaseNotInChannelError
	return errors.As(err, &unknown) || errors.As(err, &notIn) ||
		errors.Is(err, ErrNamespaceArchived) || errors.Is(err, ErrNoReleaseChanges) || errors.Is(err, ErrChannelNotFound)
}

// Approve applies a pending proposal as reviewer. In one transaction it locks the
// proposal row, locks the channel head and checks it is still the proposal's base, runs
// the change attributed to reviewer, and marks the proposal applied. The audit entry the
// change writes names the proposer too, and so does the proposal.approve entry, which
// also says whether the two are the same person.
//
// If the head has moved, the proposal is marked stale (and audited) and a
// *StaleProposalError is returned. If the change itself can no longer be made (a version
// is gone, nothing would change), the transaction is rolled back, the proposal is marked
// failed with the reason, and the original error is returned. Any other error leaves the
// proposal pending.
func (d *DB) Approve(ctx context.Context, id int64, reviewer Entry, spec ApplySpec, blobs *blob.Store) (Proposal, Release, error) {
	var (
		out   Proposal
		rel   Release
		stale *StaleProposalError
	)
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		p, err := lockPending(ctx, tx, id)
		if err != nil {
			return err
		}
		if p.Kind == KindSchema {
			return fmt.Errorf("store: proposal %d is a schema proposal; approve it with ApproveSchema", p.ID)
		}

		var current int64
		if err := tx.QueryRow(ctx,
			`SELECT release_id FROM channel_head WHERE channel = $1 FOR UPDATE`, p.Channel).Scan(&current); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrChannelNotFound
			}
			return fmt.Errorf("store: lock channel head: %w", err)
		}
		if current != p.BaseReleaseID {
			stale = &StaleProposalError{Channel: p.Channel, Base: p.BaseReleaseID, Current: current}
			out, err = decide(ctx, tx, p, StatusStale, reviewer, "", stale.Error(), nil, "proposal.stale",
				map[string]any{"reviewer_id": reviewer.ActorID, "reviewer_name": reviewer.ActorName, "head_release_id": current})
			return err
		}

		rel, err = applyTx(ctx, tx, spec, reviewer, blobs, map[string]any{
			"proposal_id":   p.ID,
			"proposer_id":   p.AuthorID,
			"proposer_name": p.AuthorName,
		})
		if err != nil {
			return err
		}
		applied := rel.ReleaseID
		out, err = decide(ctx, tx, p, StatusApplied, reviewer, "", "", &applied, "proposal.approve", map[string]any{
			"reviewer_id": reviewer.ActorID, "reviewer_name": reviewer.ActorName,
			"self_approved": reviewer.ActorID == p.AuthorID, "release_id": applied,
		})
		return err
	})
	if err == nil && stale != nil {
		return out, Release{}, stale
	}
	if err == nil {
		return out, rel, nil
	}
	var staleRel *StaleReleaseError
	if isApplyRefusal(err) || errors.As(err, &staleRel) {
		if mark := d.markFailed(ctx, id, reviewer, err); mark != nil {
			return Proposal{}, Release{}, mark
		}
	}
	return Proposal{}, Release{}, err
}

// markFailed records, in a transaction of its own, that approval could not apply the
// change. The conditional lock means a proposal someone else decided in the meantime is
// left alone.
func (d *DB) markFailed(ctx context.Context, id int64, reviewer Entry, cause error) error {
	return pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		p, err := lockPending(ctx, tx, id)
		if err != nil {
			var st *ProposalStateError
			if errors.As(err, &st) {
				return nil
			}
			return err
		}
		_, err = decide(ctx, tx, p, StatusFailed, reviewer, "", cause.Error(), nil, "proposal.fail",
			map[string]any{"reviewer_id": reviewer.ActorID, "reviewer_name": reviewer.ActorName, "error": cause.Error()})
		return err
	})
}
