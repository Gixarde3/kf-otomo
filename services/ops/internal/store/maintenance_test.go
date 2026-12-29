package store_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ops/internal/store"
	"github.com/otomo-live/otomo/services/ops/internal/testdb"
)

// The maintenance write against Postgres (OG-2, R25, R56): one row replaced with a new
// revision from the shared sequence, and one audit row carrying the before and after
// images of it.

func writeFixture() store.MaintenanceWrite {
	from := time.Date(2026, 10, 28, 2, 0, 0, 0, time.UTC)
	to := from.Add(30 * time.Minute)
	return store.MaintenanceWrite{
		Mode:            "hard",
		BlockLogin:      true,
		StartsAt:        &from,
		EndsAt:          &to,
		WarnLeadSeconds: 300,
		ExemptClasses:   []string{"session.read", "patch.read"},
		Title:           map[string]string{"en": "Maintenance"},
		Message:         map[string]string{"en": "Back shortly."},
		ActorID:         "staff-7",
		ActorName:       "Ada Operator",
		Reason:          "a platform upgrade",
	}
}

func TestMaintenanceWriteReplacesTheRowAndAuditsIt(t *testing.T) {
	db, ctx := testdb.Open(t)
	t.Cleanup(func() {
		// Leave the one row off for every other test in the package.
		_, _ = db.Pool.Exec(ctx, `UPDATE ops_maintenance SET mode = 'off', block_login = false,
			starts_at = NULL, ends_at = NULL, exempt_classes = '{}', title = '{}', message = '{}',
			updated_by = 'system' WHERE id = 1`)
	})

	before, err := db.ReadMaintenance(ctx)
	if err != nil {
		t.Fatalf("ReadMaintenance: %v", err)
	}

	var auditBefore int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM ops_audit`).Scan(&auditBefore); err != nil {
		t.Fatal(err)
	}

	after, err := db.WriteMaintenance(ctx, writeFixture())
	if err != nil {
		t.Fatalf("WriteMaintenance: %v", err)
	}

	if after.Revision <= before.Revision {
		t.Errorf("revision %d did not advance past %d", after.Revision, before.Revision)
	}
	if after.Mode != "hard" || !after.BlockLogin || after.WarnLeadSeconds != 300 {
		t.Errorf("stored %+v", after)
	}
	if after.UpdatedBy != "staff-7" {
		t.Errorf("updated_by = %q, want staff-7", after.UpdatedBy)
	}
	if after.StartsAt == nil || !after.StartsAt.Equal(*writeFixture().StartsAt) {
		t.Errorf("starts_at = %v, want the window's start", after.StartsAt)
	}
	// Exemptions are stored sorted, so the snapshot's bytes for one policy are stable.
	if got := strings.Join(after.ExemptClasses, ","); got != "patch.read,session.read" {
		t.Errorf("exempt_classes = %q, want them sorted", got)
	}
	// jsonb re-encodes what was written (key order, spacing), so the stored policy is
	// read back rather than compared as bytes.
	var storedMessage map[string]string
	if err := json.Unmarshal(after.Message, &storedMessage); err != nil {
		t.Fatalf("message is not JSON: %v", err)
	}
	if storedMessage["en"] != "Back shortly." {
		t.Errorf("message = %v, want the text that was written", storedMessage)
	}

	// Exactly one new audit row, naming the actor and both images of the record.
	var auditAfter int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM ops_audit`).Scan(&auditAfter); err != nil {
		t.Fatal(err)
	}
	if auditAfter != auditBefore+1 {
		t.Errorf("ops_audit grew by %d, want 1", auditAfter-auditBefore)
	}

	var (
		action, actorID, actorName, reason string
		beforeJSON, afterJSON              []byte
	)
	err = db.Pool.QueryRow(ctx,
		`SELECT action, actor_id, actor_name, reason, before, after FROM ops_audit ORDER BY id DESC LIMIT 1`).
		Scan(&action, &actorID, &actorName, &reason, &beforeJSON, &afterJSON)
	if err != nil {
		t.Fatalf("read the audit row: %v", err)
	}
	if action != store.AuditAction || actorID != "staff-7" || actorName != "Ada Operator" || reason != "a platform upgrade" {
		t.Errorf("audit row = %s %s %q %q", action, actorID, actorName, reason)
	}

	var beforeBody, afterBody map[string]any
	if err := json.Unmarshal(beforeJSON, &beforeBody); err != nil {
		t.Fatalf("audit before is not JSON: %v", err)
	}
	if err := json.Unmarshal(afterJSON, &afterBody); err != nil {
		t.Fatalf("audit after is not JSON: %v", err)
	}
	if beforeBody["mode"] != "off" || beforeBody["revision"].(float64) != float64(before.Revision) {
		t.Errorf("audit before = %v, want the row as it was (mode off, revision %d)", beforeBody, before.Revision)
	}
	if afterBody["mode"] != "hard" || afterBody["revision"].(float64) != float64(after.Revision) {
		t.Errorf("audit after = %v, want mode hard at revision %d", afterBody, after.Revision)
	}
	if afterBody["title"].(map[string]any)["en"] != "Maintenance" {
		t.Errorf("audit after title = %v", afterBody["title"])
	}

	// The snapshot the enforcers read carries the same policy as the admin API.
	snapshotNow, err := db.ReadSnapshot(ctx)
	if err != nil {
		t.Fatalf("ReadSnapshot: %v", err)
	}
	if snapshotNow.Maintenance.Mode != "hard" || snapshotNow.Revision != after.Revision {
		t.Errorf("snapshot = mode %s revision %d, want hard at %d",
			snapshotNow.Maintenance.Mode, snapshotNow.Revision, after.Revision)
	}
}

// TestMaintenanceWritesAreSerialised is the concurrency claim the FOR UPDATE and the
// sequence are for: two operators saving at once get two revisions, and neither write
// is lost. Run under -race, which is how CI runs this package.
func TestMaintenanceWritesAreSerialised(t *testing.T) {
	db, ctx := testdb.Open(t)
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(ctx, `UPDATE ops_maintenance SET mode = 'off', block_login = false,
			starts_at = NULL, ends_at = NULL, exempt_classes = '{}', title = '{}', message = '{}',
			updated_by = 'system' WHERE id = 1`)
	})

	const writers = 8
	revisions := make([]int64, writers)
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mode := "off"
			if i%2 == 1 {
				mode = "warning"
			}
			row, err := db.WriteMaintenance(ctx, store.MaintenanceWrite{
				Mode:    mode,
				Title:   map[string]string{"en": "Concurrent"},
				Message: map[string]string{"en": fmt.Sprintf("Saved by writer %d.", i)},
				ActorID: "staff-concurrent",
				Reason:  "concurrency test",
			})
			revisions[i], errs[i] = row.Revision, err
		}()
	}
	wg.Wait()

	seen := map[int64]bool{}
	for i, err := range errs {
		if err != nil {
			t.Fatalf("writer %d: %v", i, err)
		}
		if seen[revisions[i]] {
			t.Errorf("two writers share revision %d", revisions[i])
		}
		seen[revisions[i]] = true
	}

	final, err := db.ReadMaintenance(ctx)
	if err != nil {
		t.Fatalf("ReadMaintenance: %v", err)
	}
	highest := revisions[0]
	for _, rev := range revisions {
		if rev > highest {
			highest = rev
		}
	}
	if final.Revision != highest {
		t.Errorf("stored revision %d, want the highest written %d", final.Revision, highest)
	}
}

// TestReadMaintenanceOnAFreshSchemaIsOff: the seed the migration plants.
func TestReadMaintenanceOnAFreshSchemaIsOff(t *testing.T) {
	db, ctx := testdb.Open(t)
	row, err := db.ReadMaintenance(ctx)
	if err != nil {
		t.Fatalf("ReadMaintenance: %v", err)
	}
	if row.Mode != "off" || row.BlockLogin {
		t.Errorf("seed row = %+v, want mode off without block_login", row)
	}
	if row.Revision <= 0 {
		t.Errorf("seed revision = %d, want one from the sequence", row.Revision)
	}
}

// TestLocalesReadsWhatTheColumnHolds: the decoder the admin API renders with.
func TestLocalesReadsWhatTheColumnHolds(t *testing.T) {
	cases := map[string]map[string]string{
		`{}`:                    {},
		"":                      {},
		`{"en":"Hi","ja":"やあ"}`: {"en": "Hi", "ja": "やあ"},
		`{"en":""}`:             {},
		`{"en":42}`:             {},
		`not json`:              {},
	}
	for raw, want := range cases {
		got := store.Locales([]byte(raw))
		if len(got) != len(want) {
			t.Errorf("Locales(%q) = %v, want %v", raw, got, want)
			continue
		}
		for key, value := range want {
			if got[key] != value {
				t.Errorf("Locales(%q)[%s] = %q, want %q", raw, key, got[key], value)
			}
		}
	}
}
