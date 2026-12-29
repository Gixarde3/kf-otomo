package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/otomo-live/otomo/services/config/internal/blob"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// These tests need Postgres (CONFIG_TEST_DATABASE_URL) like the rest of the package and
// use the dev channel under the same advisory lock the release tests take.

type proposalFixture struct {
	db     *store.DB
	blobs  *blob.Store
	base   int64
	ns     string
	ver    int
	author store.Entry
	admin  store.Entry
}

func newProposalFixture(t *testing.T, prefix string) proposalFixture {
	t.Helper()
	db := testDB(t)
	lockChannel(t, db, "dev")
	original := channelHead(t, db, "dev")
	t.Cleanup(func() { restoreChannelHead(t, db, "dev", original) })

	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	ns, _, ver := publishFixture(t, db, blobs, prefix)
	return proposalFixture{
		db: db, blobs: blobs, base: original, ns: ns, ver: ver,
		author: store.Entry{ActorID: "ops-1", ActorName: "Ops One"},
		admin:  store.Entry{ActorID: "admin-1", ActorName: "Admin One"},
	}
}

func (f proposalFixture) spec() store.ApplySpec {
	return store.ApplySpec{
		Kind: store.KindRelease, Channel: "dev", BaseReleaseID: f.base,
		Publish: store.PublishRequest{
			Versions:         []store.PublishVersion{{Namespace: f.ns, Version: f.ver}},
			MinClientVersion: "1.0.0", Message: "proposed",
		},
	}
}

func (f proposalFixture) propose(t *testing.T) store.Proposal {
	t.Helper()
	p, err := f.db.CreateProposal(context.Background(), f.spec(), json.RawMessage(`{"message":"proposed"}`), f.author, f.blobs)
	if err != nil {
		t.Fatalf("CreateProposal: %v", err)
	}
	return p
}

func auditCount(t *testing.T, db *store.DB, action, target string) int {
	t.Helper()
	var n int
	if err := db.Pool.QueryRow(context.Background(),
		`SELECT count(*) FROM audit_log WHERE action = $1 AND target = $2`, action, target).Scan(&n); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	return n
}

// TestCreateProposalDryRunWritesNoRelease: submitting validates and snapshots but never
// moves the channel or leaves a release behind, and audits the submit.
func TestCreateProposalDryRunWritesNoRelease(t *testing.T) {
	f := newProposalFixture(t, "test.prop_submit")
	releases := countChannelReleases(t, f.db, "dev")
	submits := auditCount(t, f.db, "proposal.submit", "dev")

	p := f.propose(t)
	if p.Status != store.StatusPending || p.BaseReleaseID != f.base || p.AuthorID != "ops-1" {
		t.Errorf("proposal = %+v", p)
	}
	if got := countChannelReleases(t, f.db, "dev"); got != releases {
		t.Errorf("release count = %d, want %d: a dry run must not publish", got, releases)
	}
	if got := channelHead(t, f.db, "dev"); got != f.base {
		t.Errorf("head = %d, want %d", got, f.base)
	}
	if got := auditCount(t, f.db, "proposal.submit", "dev"); got != submits+1 {
		t.Errorf("proposal.submit audit entries = %d, want %d", got, submits+1)
	}
	var diff struct {
		Before struct {
			ReleaseID int64 `json:"release_id"`
		} `json:"before"`
		Summary struct {
			Added int `json:"configs_added"`
		} `json:"summary"`
	}
	if err := json.Unmarshal(p.DiffSummary, &diff); err != nil {
		t.Fatalf("diff snapshot: %v", err)
	}
	if diff.Before.ReleaseID != f.base || diff.Summary.Added != 1 {
		t.Errorf("diff = %s, want before release %d with one config added", p.DiffSummary, f.base)
	}
}

// TestCreateProposalReportsTheDirectRouteErrors: the validation is the publish's own, so
// a stale base and an unknown version fail with the same error types.
func TestCreateProposalReportsTheDirectRouteErrors(t *testing.T) {
	f := newProposalFixture(t, "test.prop_errors")
	ctx := context.Background()

	stale := f.spec()
	stale.BaseReleaseID = f.base + 1000000
	if _, err := f.db.CreateProposal(ctx, stale, json.RawMessage(`{}`), f.author, f.blobs); !errors.Is(err, store.ErrStaleRelease) {
		t.Errorf("stale base: err = %v, want ErrStaleRelease", err)
	}
	unknown := f.spec()
	unknown.Publish.Versions = []store.PublishVersion{{Namespace: f.ns, Version: 999}}
	if _, err := f.db.CreateProposal(ctx, unknown, json.RawMessage(`{}`), f.author, f.blobs); !errors.Is(err, store.ErrReleaseTargetUnknown) {
		t.Errorf("unknown version: err = %v, want ErrReleaseTargetUnknown", err)
	}
	list, _, _, err := f.db.ListProposals(ctx, "", "dev", nil, 200)
	if err != nil {
		t.Fatalf("ListProposals: %v", err)
	}
	for _, p := range list {
		if p.BaseReleaseID == stale.BaseReleaseID {
			t.Errorf("a refused submit left proposal %d behind", p.ID)
		}
	}
}

// TestApproveAppliesAsApproverAndRecordsTheProposer covers self-approval (the author is
// an admin and approves their own proposal) and both ids in the audit entries.
func TestApproveAppliesAsApproverAndRecordsTheProposer(t *testing.T) {
	f := newProposalFixture(t, "test.prop_approve")
	ctx := context.Background()

	// The proposer is the same admin who approves.
	f.author = f.admin
	p := f.propose(t)
	done, rel, err := f.db.Approve(ctx, p.ID, f.admin, f.spec(), f.blobs)
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if done.Status != store.StatusApplied || done.AppliedReleaseID == nil || *done.AppliedReleaseID != rel.ReleaseID {
		t.Errorf("proposal after approve = %+v, release %d", done, rel.ReleaseID)
	}
	if rel.CreatedBy != "admin-1" {
		t.Errorf("release created_by = %q, want the approver", rel.CreatedBy)
	}
	if got := channelHead(t, f.db, "dev"); got != rel.ReleaseID {
		t.Errorf("head = %d, want %d", got, rel.ReleaseID)
	}

	var details []byte
	if err := f.db.Pool.QueryRow(ctx,
		`SELECT details FROM audit_log WHERE action = 'proposal.approve' ORDER BY id DESC LIMIT 1`).Scan(&details); err != nil {
		t.Fatalf("read approve audit: %v", err)
	}
	var d map[string]any
	_ = json.Unmarshal(details, &d)
	if d["author_id"] != "admin-1" || d["reviewer_id"] != "admin-1" || d["self_approved"] != true {
		t.Errorf("approve audit details = %v, want author, reviewer and self_approved", d)
	}
	if err := f.db.Pool.QueryRow(ctx,
		`SELECT details FROM audit_log WHERE action = 'release.publish' AND target = 'dev' ORDER BY id DESC LIMIT 1`).Scan(&details); err != nil {
		t.Fatalf("read publish audit: %v", err)
	}
	d = nil
	_ = json.Unmarshal(details, &d)
	if d["proposer_id"] != "admin-1" || d["proposal_id"] != float64(p.ID) {
		t.Errorf("release.publish audit details = %v, want proposal_id and proposer_id", d)
	}

	// A second approval of the same proposal is refused, not applied twice.
	var state *store.ProposalStateError
	if _, _, err := f.db.Approve(ctx, p.ID, f.admin, f.spec(), f.blobs); !errors.As(err, &state) || state.Status != store.StatusApplied {
		t.Errorf("second Approve err = %v, want a ProposalStateError(applied)", err)
	}
}

// TestApproveStaleMarksTheProposal: the head moved after the proposal was written.
func TestApproveStaleMarksTheProposal(t *testing.T) {
	f := newProposalFixture(t, "test.prop_stale")
	ctx := context.Background()
	p := f.propose(t)

	other, _ := publishOne(t, f.db, f.blobs, "dev", f.base, "test.prop_stale_other", "moves the head")
	releases := countChannelReleases(t, f.db, "dev")

	_, _, err := f.db.Approve(ctx, p.ID, f.admin, f.spec(), f.blobs)
	var stale *store.StaleProposalError
	if !errors.As(err, &stale) || stale.Base != f.base || stale.Current != other.ReleaseID {
		t.Fatalf("Approve err = %v, want StaleProposalError %d -> %d", err, f.base, other.ReleaseID)
	}
	got, err := f.db.GetProposal(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetProposal: %v", err)
	}
	if got.Status != store.StatusStale || got.ReviewerID != "admin-1" {
		t.Errorf("proposal = %+v, want stale, decided by the approver", got)
	}
	if n := countChannelReleases(t, f.db, "dev"); n != releases {
		t.Errorf("release count = %d, want %d: a stale approval must not publish", n, releases)
	}
	if auditCount(t, f.db, "proposal.stale", "dev") == 0 {
		t.Error("no proposal.stale audit entry")
	}
}

// TestApproveFailureMarksTheProposalFailed: the change can no longer be made (here a
// rollback target that is the head), the transaction rolls back and the reason is kept.
func TestApproveFailureMarksTheProposalFailed(t *testing.T) {
	f := newProposalFixture(t, "test.prop_fail")
	ctx := context.Background()
	spec := store.ApplySpec{Kind: store.KindRollback, Channel: "dev", BaseReleaseID: f.base, RollbackTo: f.base}
	// Rolling back to the head is refused on submit with the direct route's error.
	if _, err := f.db.CreateProposal(ctx, spec, json.RawMessage(`{}`), f.author, f.blobs); !errors.Is(err, store.ErrNoReleaseChanges) {
		t.Fatalf("CreateProposal(no-op rollback) err = %v, want ErrNoReleaseChanges", err)
	}

	// A release proposal whose version vanishes between submit and approve cannot be built
	// in a test, so approve with a spec naming an unknown version stands in for it.
	p := f.propose(t)
	bad := f.spec()
	bad.Publish.Versions = []store.PublishVersion{{Namespace: f.ns, Version: 999}}
	_, _, err := f.db.Approve(ctx, p.ID, f.admin, bad, f.blobs)
	if !errors.Is(err, store.ErrReleaseTargetUnknown) {
		t.Fatalf("Approve err = %v, want ErrReleaseTargetUnknown", err)
	}
	got, _ := f.db.GetProposal(ctx, p.ID)
	if got.Status != store.StatusFailed || got.Error == "" {
		t.Errorf("proposal = %+v, want failed with the error recorded", got)
	}
	if h := channelHead(t, f.db, "dev"); h != f.base {
		t.Errorf("head = %d, want %d: a failed approval changes nothing", h, f.base)
	}
}

func TestRejectAndWithdraw(t *testing.T) {
	f := newProposalFixture(t, "test.prop_reject")
	ctx := context.Background()

	p := f.propose(t)
	got, err := f.db.Reject(ctx, p.ID, f.admin, "not this week")
	if err != nil {
		t.Fatalf("Reject: %v", err)
	}
	if got.Status != store.StatusRejected || got.DecisionReason != "not this week" || got.ReviewerName != "Admin One" || got.DecidedAt == nil {
		t.Errorf("rejected = %+v", got)
	}
	var state *store.ProposalStateError
	if _, err := f.db.Withdraw(ctx, p.ID, f.author); !errors.As(err, &state) {
		t.Errorf("Withdraw after reject err = %v, want ProposalStateError", err)
	}

	q := f.propose(t)
	if _, err := f.db.Withdraw(ctx, q.ID, f.admin); !errors.Is(err, store.ErrNotProposalAuthor) {
		t.Errorf("Withdraw by a stranger err = %v, want ErrNotProposalAuthor", err)
	}
	w, err := f.db.Withdraw(ctx, q.ID, f.author)
	if err != nil {
		t.Fatalf("Withdraw: %v", err)
	}
	if w.Status != store.StatusWithdrawn || w.ReviewerID != "" {
		t.Errorf("withdrawn = %+v, want no reviewer", w)
	}
	if _, _, err := f.db.Approve(ctx, q.ID, f.admin, f.spec(), f.blobs); !errors.As(err, &state) {
		t.Errorf("Approve after withdraw err = %v, want ProposalStateError", err)
	}
	if _, err := f.db.GetProposal(ctx, 1<<60); !errors.Is(err, store.ErrProposalNotFound) {
		t.Errorf("GetProposal(missing) err = %v", err)
	}
}

func TestListProposalsFiltersAndCountsPending(t *testing.T) {
	f := newProposalFixture(t, "test.prop_list")
	ctx := context.Background()
	a := f.propose(t)
	b := f.propose(t)
	if _, err := f.db.Reject(ctx, a.ID, f.admin, "no"); err != nil {
		t.Fatalf("Reject: %v", err)
	}

	rejected, _, _, err := f.db.ListProposals(ctx, store.StatusRejected, "dev", nil, 200)
	if err != nil {
		t.Fatalf("ListProposals: %v", err)
	}
	foundA := false
	for _, p := range rejected {
		if p.Status != store.StatusRejected || p.Channel != "dev" {
			t.Errorf("filter leaked %+v", p)
		}
		foundA = foundA || p.ID == a.ID
	}
	if !foundA {
		t.Error("rejected proposal missing from the filtered list")
	}
	page, _, pending, err := f.db.ListProposals(ctx, store.StatusPending, "", nil, 1)
	if err != nil {
		t.Fatalf("ListProposals: %v", err)
	}
	if len(page) != 1 || page[0].ID < b.ID || pending < 1 {
		t.Errorf("page = %+v pending = %d", page, pending)
	}
}

// TestConcurrentDecisionsOnOneProposalHaveOneWinner races approve against reject, and
// approvals against each other, on one proposal. The row lock must let exactly one
// decision through: the proposal ends in a single terminal status, at most one release
// is published, and every loser sees a ProposalStateError.
func TestConcurrentDecisionsOnOneProposalHaveOneWinner(t *testing.T) {
	f := newProposalFixture(t, "test.prop_race")
	ctx := context.Background()
	p := f.propose(t)
	releases := countChannelReleases(t, f.db, "dev")

	const racers = 6
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, racers)
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if i%2 == 0 {
				_, _, errs[i] = f.db.Approve(ctx, p.ID, store.Entry{ActorID: "admin-1", ActorName: "Admin One"}, f.spec(), f.blobs)
			} else {
				_, errs[i] = f.db.Reject(ctx, p.ID, store.Entry{ActorID: "admin-2", ActorName: "Admin Two"}, "race")
			}
		}(i)
	}
	close(start)
	wg.Wait()

	wins := 0
	for i, err := range errs {
		var state *store.ProposalStateError
		switch {
		case err == nil:
			wins++
		case errors.As(err, &state):
		default:
			t.Errorf("racer %d: %v", i, err)
		}
	}
	if wins != 1 {
		t.Fatalf("%d decisions succeeded, want exactly 1", wins)
	}
	got, err := f.db.GetProposal(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetProposal: %v", err)
	}
	released := countChannelReleases(t, f.db, "dev") - releases
	switch got.Status {
	case store.StatusApplied:
		if released != 1 || got.AppliedReleaseID == nil {
			t.Errorf("applied with %d new releases, applied_release_id %v; want exactly 1", released, got.AppliedReleaseID)
		}
	case store.StatusRejected:
		if released != 0 {
			t.Errorf("rejected but %d releases were published", released)
		}
	default:
		t.Errorf("final status %q, want applied or rejected", got.Status)
	}
	if n := auditCount(t, f.db, "proposal.approve", "dev") + auditCount(t, f.db, "proposal.reject", "dev"); n < 1 {
		t.Error("the winning decision wrote no audit entry")
	}
}

// TestTwoProposalsOnOneBaseApproveOnce: the second approval finds the head moved.
func TestTwoProposalsOnOneBaseApproveOnce(t *testing.T) {
	f := newProposalFixture(t, "test.prop_two")
	ctx := context.Background()
	a, b := f.propose(t), f.propose(t)

	var wg sync.WaitGroup
	results := make([]error, 2)
	for i, id := range []int64{a.ID, b.ID} {
		wg.Add(1)
		go func(i int, id int64) {
			defer wg.Done()
			_, _, results[i] = f.db.Approve(ctx, id, f.admin, f.spec(), f.blobs)
		}(i, id)
	}
	wg.Wait()

	applied, stale := 0, 0
	for _, err := range results {
		var st *store.StaleProposalError
		switch {
		case err == nil:
			applied++
		case errors.As(err, &st):
			stale++
		default:
			t.Errorf("Approve: %v", err)
		}
	}
	if applied != 1 || stale != 1 {
		t.Errorf("outcomes = %d applied / %d stale, want 1 / 1", applied, stale)
	}
}

// TestProposalWithAnArchivedNamespaceIsRefusedAtSubmit: the dry run is the publish's own, so
// an archived namespace in the selection is the publish's ErrNamespaceArchived, not a
// proposal that can never be applied.
func TestProposalWithAnArchivedNamespaceIsRefusedAtSubmit(t *testing.T) {
	f := newProposalFixture(t, "test.prop_arch_submit")
	ctx := context.Background()
	if _, _, err := f.db.ArchiveNamespace(ctx, f.ns, "", f.admin); err != nil {
		t.Fatalf("ArchiveNamespace: %v", err)
	}
	_, err := f.db.CreateProposal(ctx, f.spec(), json.RawMessage(`{}`), f.author, f.blobs)
	if !errors.Is(err, store.ErrNamespaceArchived) {
		t.Fatalf("CreateProposal err = %v, want ErrNamespaceArchived", err)
	}
}

// TestApproveAfterArchiveMarksTheProposalFailed: a namespace archived after submission makes
// the change impossible; the approval rolls back, the proposal is failed with the reason, and
// it does not stay pending for every later approve to trip over.
func TestApproveAfterArchiveMarksTheProposalFailed(t *testing.T) {
	f := newProposalFixture(t, "test.prop_arch_approve")
	ctx := context.Background()
	p := f.propose(t)
	if _, _, err := f.db.ArchiveNamespace(ctx, f.ns, "", f.admin); err != nil {
		t.Fatalf("ArchiveNamespace: %v", err)
	}
	releases := countChannelReleases(t, f.db, "dev")

	_, _, err := f.db.Approve(ctx, p.ID, f.admin, f.spec(), f.blobs)
	if !errors.Is(err, store.ErrNamespaceArchived) {
		t.Fatalf("Approve err = %v, want ErrNamespaceArchived", err)
	}
	got, _ := f.db.GetProposal(ctx, p.ID)
	if got.Status != store.StatusFailed || got.Error == "" {
		t.Errorf("proposal = %+v, want failed with the reason", got)
	}
	if n := countChannelReleases(t, f.db, "dev"); n != releases {
		t.Errorf("release count = %d, want %d", n, releases)
	}
	var state *store.ProposalStateError
	if _, _, err := f.db.Approve(ctx, p.ID, f.admin, f.spec(), f.blobs); !errors.As(err, &state) {
		t.Errorf("second Approve err = %v, want ProposalStateError", err)
	}
}

// TestPromoteProposalSkipsArchivedAndSaysSo: the dry run shows the reviewer what a promote
// would leave out, and approving behaves like the direct promote.
func TestPromoteProposalSkipsArchivedAndSaysSo(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	lockChannel(t, db, "dev")
	lockChannel(t, db, "staging")
	origDev, origStaging := channelHead(t, db, "dev"), channelHead(t, db, "staging")
	t.Cleanup(func() {
		restoreChannelHead(t, db, "dev", origDev)
		restoreChannelHead(t, db, "staging", origStaging)
	})
	blobs, err := blob.NewStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	archivedNS, otherNS, actor, _, stagingHead := promoteFixture(t, db, blobs)
	if _, _, err := db.ArchiveNamespace(ctx, archivedNS, "", actor); err != nil {
		t.Fatal(err)
	}
	spec := store.ApplySpec{Kind: store.KindPromote, Channel: "staging", From: "dev", BaseReleaseID: stagingHead}
	author := store.Entry{ActorID: "ops-1", ActorName: "Ops One"}
	admin := store.Entry{ActorID: "admin-1", ActorName: "Admin One"}

	p, err := db.CreateProposal(ctx, spec, json.RawMessage(`{}`), author, blobs)
	if err != nil {
		t.Fatalf("CreateProposal: %v", err)
	}
	var snap struct {
		Skipped []string `json:"skipped_archived"`
	}
	if err := json.Unmarshal(p.DiffSummary, &snap); err != nil || len(snap.Skipped) != 1 || snap.Skipped[0] != archivedNS {
		t.Fatalf("diff_summary = %s, want skipped_archived [%s]", p.DiffSummary, archivedNS)
	}

	done, rel, err := db.Approve(ctx, p.ID, admin, spec, blobs)
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	if done.Status != store.StatusApplied || len(rel.SkippedArchived) != 1 || rel.SkippedArchived[0] != archivedNS {
		t.Errorf("approved = %+v skipped %v", done, rel.SkippedArchived)
	}
	if got := manifestNames(t, rel.Manifest); contains(got, archivedNS) || !contains(got, otherNS) {
		t.Errorf("promoted namespaces = %v, want %s without %s", got, otherNS, archivedNS)
	}
}
