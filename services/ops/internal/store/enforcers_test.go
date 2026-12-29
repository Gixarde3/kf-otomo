package store_test

import (
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/enforcers"
	"github.com/otomo-live/otomo/services/ops/internal/servicekey"
	"github.com/otomo-live/otomo/services/ops/internal/testdb"
)

// The enforcer record's rows here are years before any other test's, and named store-*,
// so tests of other packages that share the database neither see nor delete them.
var seenAt = time.Date(2020, 1, 2, 3, 0, 0, 0, time.UTC)

// TestTheEnforcerRecordKeepsTheLatestPoll: an upsert moves a row only forward, so a copy
// flushing an older poll late cannot undo the newer one another copy wrote; the read is
// newest first and bounded; the prune drops what is past retention.
func TestTheEnforcerRecordKeepsTheLatestPoll(t *testing.T) {
	db, ctx := testdb.Open(t)
	wipe := func() {
		if _, err := db.Pool.Exec(ctx, `DELETE FROM ops_enforcer_seen WHERE instance LIKE 'store-%'`); err != nil {
			t.Fatal(err)
		}
	}
	wipe()
	t.Cleanup(wipe)
	mine := func(since time.Time) []enforcers.Entry {
		t.Helper()
		rows, err := db.ReadEnforcers(ctx, since, enforcers.MaxEntries)
		if err != nil {
			t.Fatalf("ReadEnforcers: %v", err)
		}
		var out []enforcers.Entry
		for _, e := range rows {
			if strings.HasPrefix(e.Instance, "store-") && e.LastSeen.Before(seenAt.Add(time.Hour)) {
				out = append(out, e)
			}
		}
		return out
	}

	gw := enforcers.Entry{Role: servicekey.RoleGateway, Instance: "store-gw", HeldRevision: 9, LastSeen: seenAt.Add(10 * time.Second)}
	auth := enforcers.Entry{Role: servicekey.RoleAuth, Instance: "store-auth", HeldRevision: 8, LastSeen: seenAt}
	if err := db.WriteEnforcers(ctx, []enforcers.Entry{gw, auth}); err != nil {
		t.Fatalf("WriteEnforcers: %v", err)
	}
	// A late flush from another copy, of an older poll: ignored.
	late := gw
	late.HeldRevision, late.LastSeen = 7, seenAt.Add(5*time.Second)
	if err := db.WriteEnforcers(ctx, []enforcers.Entry{late}); err != nil {
		t.Fatalf("WriteEnforcers: %v", err)
	}
	got := mine(seenAt.Add(-time.Minute))
	if len(got) != 2 || got[0].Instance != "store-gw" || got[0].HeldRevision != 9 || got[0].Role != servicekey.RoleGateway ||
		!got[0].LastSeen.Equal(gw.LastSeen) || got[1].HeldRevision != 8 {
		t.Fatalf("after the late flush: %+v", got)
	}
	// A newer poll replaces it, even at a lower revision (an enforcer that restarted).
	newer := gw
	newer.HeldRevision, newer.LastSeen = 0, seenAt.Add(20*time.Second)
	if err := db.WriteEnforcers(ctx, []enforcers.Entry{newer}); err != nil {
		t.Fatalf("WriteEnforcers: %v", err)
	}
	if got := mine(seenAt.Add(15 * time.Second)); len(got) != 1 || got[0].HeldRevision != 0 {
		t.Fatalf("after the newer poll: %+v", got)
	}

	if err := db.PruneEnforcers(ctx, seenAt.Add(time.Second)); err != nil {
		t.Fatalf("PruneEnforcers: %v", err)
	}
	if got := mine(seenAt.Add(-time.Minute)); len(got) != 1 || got[0].Instance != "store-gw" {
		t.Fatalf("after the prune: %+v", got)
	}
}
