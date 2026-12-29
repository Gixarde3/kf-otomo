package store_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/chat/internal/store"
	"github.com/otomo-live/otomo/services/chat/internal/testdb"
)

// The translation queue is chat_message's pending rows, shared by every chat copy
// (design/38-replica-audit.md, risk 1). These tests run in a schema of their own: a claim takes
// any pending row in the table, so in the shared schema they would take each other's.

func newQueueStore(t *testing.T) (*store.Store, context.Context) {
	t.Helper()
	db, ctx := testdb.OpenSchema(t, 16)
	return store.New(db), ctx
}

// appendPending stores n pending messages in a fresh channel, oldest first.
func appendPending(t *testing.T, st *store.Store, ctx context.Context, n int) []store.Message {
	t.Helper()
	ch := newChannel(t, st, ctx, store.KindParty)
	out := make([]store.Message, 0, n)
	for i := 0; i < n; i++ {
		m, _, err := st.Append(ctx, store.Message{
			ChannelID: ch.ID, SenderID: uuid.NewString(), Body: fmt.Sprintf("message %d", i), Translation: store.TranslationPending,
		}, uuid.NewString(), 500, time.Hour)
		if err != nil {
			t.Fatalf("Append: %v", err)
		}
		out = append(out, m)
	}
	return out
}

// age moves a message's sent_at into the past, as if it had been waiting that long.
func age(t *testing.T, st *store.Store, ctx context.Context, m store.Message, by time.Duration) {
	t.Helper()
	if _, err := st.DB.Pool.Exec(ctx, `UPDATE chat_message SET sent_at = now() - $3::bigint * interval '1 microsecond' WHERE channel_id = $1 AND seq = $2`,
		m.ChannelID, m.Seq, by.Microseconds()); err != nil {
		t.Fatalf("age: %v", err)
	}
}

type key struct {
	ch  string
	seq int64
}

// TestConcurrentClaimersNeverShareARow: eight copies claiming small batches at once take every
// pending row exactly once between them.
func TestConcurrentClaimersNeverShareARow(t *testing.T) {
	st, ctx := newQueueStore(t)
	const n = 200
	appendPending(t, st, ctx, n)

	var (
		mu    sync.Mutex
		seen  = map[key]int{}
		dupes []key
		wg    sync.WaitGroup
	)
	for copyN := 0; copyN < 8; copyN++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				claims, err := st.ClaimPending(ctx, time.Hour, time.Hour, 7)
				if err != nil {
					t.Errorf("ClaimPending: %v", err)
					return
				}
				if len(claims) == 0 {
					return
				}
				mu.Lock()
				for _, c := range claims {
					k := key{c.ChannelID, c.Seq}
					if seen[k]++; seen[k] > 1 {
						dupes = append(dupes, k)
					}
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(dupes) > 0 {
		t.Fatalf("rows claimed twice: %v", dupes)
	}
	if len(seen) != n {
		t.Fatalf("claimed %d rows, want %d", len(seen), n)
	}
}

// TestAnExpiredClaimIsReclaimedAndTheOldClaimantCannotWrite: a live claim is not taken again; an
// expired one is, with a new token; the old token's answer is refused and the new one's is
// written once.
func TestAnExpiredClaimIsReclaimedAndTheOldClaimantCannotWrite(t *testing.T) {
	st, ctx := newQueueStore(t)
	m := appendPending(t, st, ctx, 1)[0]
	const lease = 300 * time.Millisecond

	first, err := st.ClaimPending(ctx, lease, time.Hour, 10)
	if err != nil || len(first) != 1 {
		t.Fatalf("first claim: %+v %v", first, err)
	}
	if again, _ := st.ClaimPending(ctx, lease, time.Hour, 10); len(again) != 0 {
		t.Fatalf("a live claim was taken again: %+v", again)
	}
	time.Sleep(lease + 200*time.Millisecond)
	second, err := st.ClaimPending(ctx, lease, time.Hour, 10)
	if err != nil || len(second) != 1 || second[0].Claim == first[0].Claim {
		t.Fatalf("reclaim after the lease: %+v %v", second, err)
	}

	if _, changed, err := st.SetTranslation(ctx, m.ChannelID, m.Seq, first[0].Claim, store.TranslationDone, map[string]string{"en": "late"}); err != nil || changed {
		t.Fatalf("the expired claimant wrote its answer: changed=%v err=%v", changed, err)
	}
	if err := st.ReleaseClaim(ctx, m.ChannelID, m.Seq, first[0].Claim); err != nil {
		t.Fatal(err)
	}
	if again, _ := st.ClaimPending(ctx, lease, time.Hour, 10); len(again) != 0 {
		t.Fatal("the expired claimant's release freed the new claim")
	}
	got, changed, err := st.SetTranslation(ctx, m.ChannelID, m.Seq, second[0].Claim, store.TranslationDone, map[string]string{"en": "on time"})
	if err != nil || !changed || got.Translations["en"] != "on time" {
		t.Fatalf("the current claimant: %+v changed=%v err=%v", got, changed, err)
	}
	if _, changed, _ := st.SetTranslation(ctx, m.ChannelID, m.Seq, second[0].Claim, store.TranslationFailed, nil); changed {
		t.Fatal("a settled row was written twice")
	}
	if again, _ := st.ClaimPending(ctx, 0, time.Hour, 10); len(again) != 0 {
		t.Fatal("a settled row was claimed")
	}
}

// TestReleaseClaimHandsTheJobBack: a released row is claimable at once, by anyone.
func TestReleaseClaimHandsTheJobBack(t *testing.T) {
	st, ctx := newQueueStore(t)
	m := appendPending(t, st, ctx, 1)[0]
	c, _ := st.ClaimPending(ctx, time.Hour, time.Hour, 1)
	if len(c) != 1 {
		t.Fatal("not claimed")
	}
	if err := st.ReleaseClaim(ctx, m.ChannelID, m.Seq, c[0].Claim); err != nil {
		t.Fatal(err)
	}
	if again, _ := st.ClaimPending(ctx, time.Hour, time.Hour, 1); len(again) != 1 {
		t.Fatal("a released row was not claimable")
	}
}

// TestStaleMessagesAreFailedOnce: old pending rows are not claimed but failed, each by exactly
// one of several concurrent sweepers; an old row under a live lease is left to its claimer
// until the lease runs out.
func TestStaleMessagesAreFailedOnce(t *testing.T) {
	st, ctx := newQueueStore(t)
	const stale = time.Minute
	msgs := appendPending(t, st, ctx, 30)
	for _, m := range msgs[:20] {
		age(t, st, ctx, m, 2*stale)
	}
	held := msgs[20]
	age(t, st, ctx, held, 30*time.Second)
	c, err := st.ClaimPending(ctx, time.Hour, stale, 1)
	if err != nil || len(c) != 1 || c[0].Seq != held.Seq {
		t.Fatalf("claim the oldest fresh row: %+v %v", c, err)
	}
	age(t, st, ctx, held, 2*stale) // it went stale while claimed

	var (
		mu     sync.Mutex
		failed = map[key]int{}
		wg     sync.WaitGroup
	)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				got, err := st.FailStale(ctx, time.Hour, stale, 3)
				if err != nil {
					t.Errorf("FailStale: %v", err)
					return
				}
				if len(got) == 0 {
					return
				}
				mu.Lock()
				for _, m := range got {
					if m.Translation != store.TranslationFailed {
						t.Errorf("FailStale returned state %q", m.Translation)
					}
					failed[key{m.ChannelID, m.Seq}]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(failed) != 20 {
		t.Fatalf("failed %d rows, want the 20 stale unclaimed ones", len(failed))
	}
	for k, n := range failed {
		if n != 1 || k.seq > msgs[19].Seq {
			t.Errorf("row %v failed %d times", k, n)
		}
	}
	// The claimed row is spared while its lease lives, failed once it has run out.
	if got, _ := st.FailStale(ctx, time.Hour, stale, 100); len(got) != 0 {
		t.Fatalf("a live claim was failed: %+v", got)
	}
	if got, _ := st.FailStale(ctx, 0, stale, 100); len(got) != 1 || got[0].Seq != held.Seq {
		t.Fatalf("the expired stale claim: %+v", got)
	}
	// The fresh rows are untouched and still claimable.
	rest, _ := st.ClaimPending(ctx, time.Hour, stale, 100)
	if len(rest) != 9 {
		t.Fatalf("claimable after the sweep: %d, want 9", len(rest))
	}
}
