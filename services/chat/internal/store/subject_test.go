package store_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/chat/internal/store"
)

// TestSubjectExportAndErase: the export is the player's own messages across channels, and the
// erase deletes exactly those, idempotently, leaving another player's messages in place.
func TestSubjectExportAndErase(t *testing.T) {
	st, ctx := newStore(t)
	a, b := newChannel(t, st, ctx, store.KindParty), newChannel(t, st, ctx, store.KindMatch)
	me, other := uuid.NewString(), uuid.NewString()
	append1(t, st, ctx, a, me, "one", 100)
	append1(t, st, ctx, b, me, "two", 100)
	append1(t, st, ctx, a, other, "theirs", 100)

	got, truncated, err := st.ExportSubject(ctx, me)
	if err != nil || truncated || len(got) != 2 {
		t.Fatalf("export = %d rows, truncated %v, %v", len(got), truncated, err)
	}
	for _, m := range got {
		if m.Body != "one" && m.Body != "two" {
			t.Errorf("exported someone else's message %+v", m)
		}
	}

	n, err := st.EraseSubject(ctx, me)
	if err != nil || n != 2 {
		t.Fatalf("erase = %d, %v; want 2", n, err)
	}
	if n, err := st.EraseSubject(ctx, me); err != nil || n != 0 {
		t.Fatalf("repeat erase = %d, %v; want 0", n, err)
	}
	if got, _, _ := st.ExportSubject(ctx, me); len(got) != 0 {
		t.Fatalf("export after erase has %d rows", len(got))
	}
	left, err := st.Messages(ctx, a.ID, 0, 10)
	if err != nil || len(left) != 1 || left[0].SenderID != other {
		t.Fatalf("channel after erase = %+v, %v", left, err)
	}
}

// TestSweepOldMessages deletes what is older than the cut-off in batches, keeps the rest, and
// skips while another copy holds the lock.
func TestSweepOldMessages(t *testing.T) {
	st, ctx := newStore(t)
	ch := newChannel(t, st, ctx, store.KindParty)
	sender := uuid.NewString()
	for i := 0; i < 5; i++ {
		append1(t, st, ctx, ch, sender, "old", 100)
	}
	fresh := append1(t, st, ctx, ch, sender, "new", 100)
	if _, err := st.DB.Pool.Exec(ctx, `UPDATE chat_message SET sent_at = '2000-01-01T00:00:00Z' WHERE channel_id = $1 AND seq <> $2`, ch.ID, fresh.Seq); err != nil {
		t.Fatal(err)
	}
	cut := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)

	// Another copy holds the lock: this one sweeps nothing.
	conn, err := st.DB.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, store.RetentionLockKey); err != nil {
		t.Fatal(err)
	}
	n, locked, err := st.SweepOldMessages(ctx, cut, 2)
	if err != nil || locked || n != 0 {
		t.Fatalf("sweep under another's lock = %d, %v, %v", n, locked, err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, store.RetentionLockKey); err != nil {
		t.Fatal(err)
	}
	conn.Release()

	n, locked, err = st.SweepOldMessages(ctx, cut, 2)
	if err != nil || !locked || n < 5 {
		t.Fatalf("sweep = %d, %v, %v; want at least 5", n, locked, err)
	}
	left, err := st.Messages(ctx, ch.ID, 0, 10)
	if err != nil || len(left) != 1 || left[0].Seq != fresh.Seq {
		t.Fatalf("left = %+v, %v", left, err)
	}
}

// TestSubjectSettingIsExportedAndErased: the translation consent is part of the player's data.
func TestSubjectSettingIsExportedAndErased(t *testing.T) {
	st, ctx := newStore(t)
	player := "0193a000-0000-7000-8000-00000000c0de"
	if got, err := st.SubjectSetting(ctx, player); err != nil || got != nil {
		t.Fatalf("before a choice: %+v, %v", got, err)
	}
	if err := st.SetTranslationConsent(ctx, player, true); err != nil {
		t.Fatal(err)
	}
	got, err := st.SubjectSetting(ctx, player)
	if err != nil || got == nil || !got.TranslateMessages {
		t.Fatalf("after a choice: %+v, %v", got, err)
	}
	if n, err := st.EraseSubjectSetting(ctx, player); err != nil || n != 1 {
		t.Fatalf("erase = %d, %v", n, err)
	}
	if n, _ := st.EraseSubjectSetting(ctx, player); n != 0 {
		t.Errorf("a second erase removed %d", n)
	}
	if got, _ := st.SubjectSetting(ctx, player); got != nil {
		t.Errorf("after the erase: %+v", got)
	}
}
