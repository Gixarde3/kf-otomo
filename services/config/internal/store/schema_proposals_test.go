package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/store"
)

// These tests need Postgres (CONFIG_TEST_DATABASE_URL) like the rest of the package.

type schemaProposalFixture struct {
	db     *store.DB
	ns     string
	admin  store.Entry
	author store.Entry
}

// newSchemaProposalFixture makes a namespace at schema v2 {"type":"object","properties":{"level":...}}.
func newSchemaProposalFixture(t *testing.T, prefix string) schemaProposalFixture {
	t.Helper()
	db := testDB(t)
	ns, admin := createTestNamespace(t, db, prefix)
	expected := 1
	if _, err := db.ReplaceSchema(context.Background(), ns,
		[]byte(`{"type":"object","properties":{"level":{"type":"integer"}}}`), &expected, admin); err != nil {
		t.Fatalf("ReplaceSchema: %v", err)
	}
	return schemaProposalFixture{db: db, ns: ns, admin: admin, author: store.Entry{ActorID: "ops-1", ActorName: "Ops One"}}
}

const addTitle = `{"op":"add","path":["properties","title"],"value":{"type":"string"}}`

func (f schemaProposalFixture) propose(t *testing.T, changes ...string) store.Proposal {
	t.Helper()
	cs := schemaChangeSet(t, 2, changes...)
	payload, _ := json.Marshal(map[string]any{"base_schema_version": 2, "changes": cs.Changes, "message": "add a title"})
	p, _, err := f.db.CreateSchemaProposal(context.Background(), f.ns, cs, payload, nil,
		func() map[string]any { return map[string]any{"breaking": []string{}} }, f.author)
	if err != nil {
		t.Fatalf("CreateSchemaProposal: %v", err)
	}
	return p
}

func (f schemaProposalFixture) latest(t *testing.T) store.Schema {
	t.Helper()
	s, err := f.db.LatestSchema(context.Background(), f.ns)
	if err != nil {
		t.Fatalf("LatestSchema: %v", err)
	}
	return s
}

// TestCreateSchemaProposalIsADryRun: submitting snapshots the before and after schema and
// audits the submit, and writes no schema version.
func TestCreateSchemaProposalIsADryRun(t *testing.T) {
	f := newSchemaProposalFixture(t, "test.sprop_submit")
	p := f.propose(t, addTitle)

	if p.Kind != store.KindSchema || p.Namespace != f.ns || p.Channel != "" || p.Status != store.StatusPending {
		t.Errorf("proposal = %+v, want a pending schema proposal for %s", p, f.ns)
	}
	if p.BaseSchemaVersion != 2 || p.AppliedSchemaVersion != nil {
		t.Errorf("base = %d applied = %v, want 2 and nil", p.BaseSchemaVersion, p.AppliedSchemaVersion)
	}
	if got := f.latest(t).SchemaVersion; got != 2 {
		t.Errorf("schema version = %d, want 2: the dry run wrote a version", got)
	}
	var snap struct {
		Before struct {
			SchemaVersion int             `json:"schema_version"`
			Schema        json.RawMessage `json:"schema"`
		} `json:"before"`
		After struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"after"`
		Summary map[string]any `json:"summary"`
	}
	if err := json.Unmarshal(p.DiffSummary, &snap); err != nil {
		t.Fatalf("decode snapshot: %v", err)
	}
	if snap.Before.SchemaVersion != 2 {
		t.Errorf("before version = %d, want 2", snap.Before.SchemaVersion)
	}
	if !reflectJSONEqual(mustDecode(t, snap.After.Schema),
		`{"type":"object","properties":{"level":{"type":"integer"},"title":{"type":"string"}}}`) {
		t.Errorf("after = %s, want the title added", snap.After.Schema)
	}
	if snap.Summary["changes"] != float64(1) || snap.Summary["breaking"] == nil {
		t.Errorf("summary = %v, want the change count and the notes", snap.Summary)
	}
	if n := auditCount(t, f.db, "proposal.submit", f.ns); n != 1 {
		t.Errorf("proposal.submit audits = %d, want 1", n)
	}

	got, err := f.db.GetProposal(context.Background(), p.ID)
	if err != nil || got.Kind != store.KindSchema || got.Namespace != f.ns {
		t.Errorf("GetProposal = %+v, %v; want the schema proposal", got, err)
	}
	list, _, pending, err := f.db.ListProposalsBy(context.Background(),
		store.ProposalFilter{Kind: store.KindSchema, Namespace: f.ns}, nil, 50)
	if err != nil || len(list) != 1 || list[0].ID != p.ID || pending < 1 {
		t.Errorf("ListProposalsBy = %d rows (%v), pending %d; want this one", len(list), err, pending)
	}
	if list, _, _, _ := f.db.ListProposals(context.Background(), "", "dev", nil, 200); containsProposal(list, p.ID) {
		t.Errorf("a channel filter listed the schema proposal")
	}
}

func containsProposal(list []store.Proposal, id int64) bool {
	for _, p := range list {
		if p.ID == id {
			return true
		}
	}
	return false
}

func mustDecode(t *testing.T, raw json.RawMessage) any {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return v
}

// TestCreateSchemaProposalRefusesWhatThePatchWould: a check error and a conflict come back
// unchanged, and nothing is stored.
func TestCreateSchemaProposalRefusesWhatThePatchWould(t *testing.T) {
	f := newSchemaProposalFixture(t, "test.sprop_refuse")
	ctx := context.Background()
	refused := errors.New("refused by the check")
	cs := schemaChangeSet(t, 2, addTitle)
	if _, _, err := f.db.CreateSchemaProposal(ctx, f.ns, cs, json.RawMessage(`{}`),
		func(*store.SchemaEnv, []byte) error { return refused }, nil, f.author); !errors.Is(err, refused) {
		t.Errorf("err = %v, want the check's error", err)
	}

	// An admin changes level's type; a proposal written against v2 that changes it too
	// conflicts, like the PATCH would.
	if _, err := f.db.ApplySchemaChanges(ctx, f.ns, schemaChangeSet(t, 2,
		`{"op":"set","path":["properties","level","type"],"was":"integer","value":"number"}`), nil, f.admin); err != nil {
		t.Fatalf("admin save: %v", err)
	}
	_, result, err := f.db.CreateSchemaProposal(ctx, f.ns, schemaChangeSet(t, 2,
		`{"op":"set","path":["properties","level","type"],"was":"integer","value":"string"}`), json.RawMessage(`{}`), nil, nil, f.author)
	if !errors.Is(err, store.ErrConflict) || len(result.Conflicts) == 0 {
		t.Errorf("err = %v conflicts = %v, want ErrConflict with the conflict", err, result.Conflicts)
	}
	if n := auditCount(t, f.db, "proposal.submit", f.ns); n != 0 {
		t.Errorf("proposal.submit audits = %d, want 0", n)
	}
}

// TestApproveSchemaWritesTheNextVersion: approval applies the change set as the reviewer,
// naming the proposer, and marks the proposal applied with the version it produced.
func TestApproveSchemaWritesTheNextVersion(t *testing.T) {
	f := newSchemaProposalFixture(t, "test.sprop_approve")
	ctx := context.Background()
	p := f.propose(t, addTitle)

	done, saved, err := f.db.ApproveSchema(ctx, p.ID, f.admin, schemaChangeSet(t, 2, addTitle), nil, nil)
	if err != nil {
		t.Fatalf("ApproveSchema: %v", err)
	}
	if saved.SchemaVersion != 3 || saved.CreatedBy != f.admin.ActorID {
		t.Errorf("saved = v%d by %s, want v3 by the reviewer", saved.SchemaVersion, saved.CreatedBy)
	}
	if done.Status != store.StatusApplied || done.AppliedSchemaVersion == nil || *done.AppliedSchemaVersion != 3 {
		t.Errorf("proposal = %s applied %v, want applied as v3", done.Status, done.AppliedSchemaVersion)
	}
	if done.ReviewerID != f.admin.ActorID {
		t.Errorf("reviewer = %q, want %q", done.ReviewerID, f.admin.ActorID)
	}

	var details map[string]any
	if err := f.db.Pool.QueryRow(ctx,
		`SELECT details FROM audit_log WHERE action = 'schema.replace' AND target = $1 ORDER BY id DESC LIMIT 1`, f.ns).Scan(&details); err != nil {
		t.Fatalf("read schema.replace audit: %v", err)
	}
	if details["proposal_id"] != float64(p.ID) || details["proposer_id"] != f.author.ActorID {
		t.Errorf("schema.replace details = %v, want the proposal and proposer", details)
	}
	if n := auditCount(t, f.db, "proposal.approve", f.ns); n != 1 {
		t.Errorf("proposal.approve audits = %d, want 1", n)
	}

	// Deciding it again is refused: it is no longer pending.
	var state *store.ProposalStateError
	if _, _, err := f.db.ApproveSchema(ctx, p.ID, f.admin, schemaChangeSet(t, 2, addTitle), nil, nil); !errors.As(err, &state) {
		t.Errorf("second approve err = %v, want ProposalStateError", err)
	}
}

// TestApproveSchemaMergesOntoANewerSchema: a save since that touched other elements does
// not stop the approval; the change set merges onto it.
func TestApproveSchemaMergesOntoANewerSchema(t *testing.T) {
	f := newSchemaProposalFixture(t, "test.sprop_merge")
	ctx := context.Background()
	p := f.propose(t, addTitle)
	if _, err := f.db.ApplySchemaChanges(ctx, f.ns, schemaChangeSet(t, 2,
		`{"op":"add","path":["description"],"value":"levels"}`), nil, f.admin); err != nil {
		t.Fatalf("admin save: %v", err)
	}
	_, saved, err := f.db.ApproveSchema(ctx, p.ID, f.admin, schemaChangeSet(t, 2, addTitle), nil, nil)
	if err != nil {
		t.Fatalf("ApproveSchema: %v", err)
	}
	if saved.SchemaVersion != 4 {
		t.Errorf("saved v%d, want v4", saved.SchemaVersion)
	}
	if !reflectJSONEqual(mustDecode(t, saved.Body),
		`{"type":"object","description":"levels","properties":{"level":{"type":"integer"},"title":{"type":"string"}}}`) {
		t.Errorf("schema = %s, want both changes", saved.Body)
	}
}

// TestApproveSchemaGoesStaleOnAConflict: a save since that changed the same element makes
// the proposal stale instead of overwriting it.
func TestApproveSchemaGoesStaleOnAConflict(t *testing.T) {
	f := newSchemaProposalFixture(t, "test.sprop_stale")
	ctx := context.Background()
	change := `{"op":"set","path":["properties","level","type"],"was":"integer","value":"string"}`
	p := f.propose(t, change)
	if _, err := f.db.ApplySchemaChanges(ctx, f.ns, schemaChangeSet(t, 2,
		`{"op":"set","path":["properties","level","type"],"was":"integer","value":"number"}`), nil, f.admin); err != nil {
		t.Fatalf("admin save: %v", err)
	}

	_, _, err := f.db.ApproveSchema(ctx, p.ID, f.admin, schemaChangeSet(t, 2, change), nil, nil)
	var stale *store.StaleSchemaProposalError
	if !errors.As(err, &stale) || stale.Base != 2 || stale.Current != 3 || len(stale.Conflicts) == 0 {
		t.Fatalf("err = %v, want StaleSchemaProposalError 2 -> 3 with the conflict", err)
	}
	got, _ := f.db.GetProposal(ctx, p.ID)
	if got.Status != store.StatusStale {
		t.Errorf("status = %s, want stale", got.Status)
	}
	if v := f.latest(t).SchemaVersion; v != 3 {
		t.Errorf("schema version = %d, want 3: the stale approval wrote one", v)
	}
}

// TestApproveSchemaFailedOrPending: a refusal the caller names failed marks the proposal
// failed; any other check error leaves it pending for another try.
func TestApproveSchemaFailedOrPending(t *testing.T) {
	f := newSchemaProposalFixture(t, "test.sprop_fail")
	ctx := context.Background()
	refused, breaking := errors.New("schema refused"), errors.New("breaks data")
	failed := func(err error) bool { return errors.Is(err, refused) }

	p := f.propose(t, addTitle)
	_, _, err := f.db.ApproveSchema(ctx, p.ID, f.admin, schemaChangeSet(t, 2, addTitle),
		func(*store.SchemaEnv, []byte) error { return breaking }, failed)
	if !errors.Is(err, breaking) {
		t.Fatalf("err = %v, want the breaking error", err)
	}
	if got, _ := f.db.GetProposal(ctx, p.ID); got.Status != store.StatusPending {
		t.Errorf("after a breaking refusal status = %s, want pending", got.Status)
	}

	_, _, err = f.db.ApproveSchema(ctx, p.ID, f.admin, schemaChangeSet(t, 2, addTitle),
		func(*store.SchemaEnv, []byte) error { return refused }, failed)
	if !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	got, _ := f.db.GetProposal(ctx, p.ID)
	if got.Status != store.StatusFailed || got.Error == "" {
		t.Errorf("status = %s error = %q, want failed with the reason", got.Status, got.Error)
	}
	if v := f.latest(t).SchemaVersion; v != 2 {
		t.Errorf("schema version = %d, want 2", v)
	}
}

// TestSchemaProposalWithdrawAndReject: the shared transitions work on a schema proposal,
// and the release approval refuses one.
func TestSchemaProposalWithdrawAndReject(t *testing.T) {
	f := newSchemaProposalFixture(t, "test.sprop_decide")
	ctx := context.Background()

	a := f.propose(t, addTitle)
	if _, err := f.db.Withdraw(ctx, a.ID, f.admin); !errors.Is(err, store.ErrNotProposalAuthor) {
		t.Errorf("withdraw by another = %v, want ErrNotProposalAuthor", err)
	}
	w, err := f.db.Withdraw(ctx, a.ID, f.author)
	if err != nil || w.Status != store.StatusWithdrawn || w.Kind != store.KindSchema {
		t.Errorf("Withdraw = %+v, %v; want a withdrawn schema proposal", w, err)
	}

	b := f.propose(t, addTitle)
	r, err := f.db.Reject(ctx, b.ID, f.admin, "not this week")
	if err != nil || r.Status != store.StatusRejected || r.DecisionReason != "not this week" {
		t.Errorf("Reject = %+v, %v; want rejected with the reason", r, err)
	}
	if n := auditCount(t, f.db, "proposal.reject", f.ns); n != 1 {
		t.Errorf("proposal.reject audits on the namespace = %d, want 1", n)
	}

	c := f.propose(t, addTitle)
	if _, _, err := f.db.Approve(ctx, c.ID, f.admin, store.ApplySpec{Kind: store.KindRelease, Channel: "dev"}, nil); err == nil {
		t.Errorf("release Approve of a schema proposal succeeded")
	}
	if got, _ := f.db.GetProposal(ctx, c.ID); got.Status != store.StatusPending {
		t.Errorf("status = %s after a refused release approve, want pending", got.Status)
	}
}
