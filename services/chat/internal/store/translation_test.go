package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/chat/internal/store"
)

// TestTranslationIsStoredWithTheMessageAndSettledOnce: the state is written by the append, a
// read returns it, SetTranslation writes the texts once, for the claim holder only, and refuses
// to overwrite a settled row, and Before returns the earlier messages oldest first.
func TestTranslationIsStoredWithTheMessageAndSettledOnce(t *testing.T) {
	st, ctx := newQueueStore(t)
	ch := newChannel(t, st, ctx, store.KindParty)
	sender := uuid.NewString()

	first := append1(t, st, ctx, ch, sender, "first", 100)
	m, created, err := st.Append(ctx, store.Message{
		ChannelID: ch.ID, SenderID: sender, Body: "hello", Translation: store.TranslationPending,
	}, uuid.NewString(), 100, time.Hour)
	if err != nil || !created {
		t.Fatalf("Append: %v (created %v)", err, created)
	}
	if m.Translation != store.TranslationPending {
		t.Fatalf("appended state %q", m.Translation)
	}

	if _, changed, _ := st.SetTranslation(ctx, ch.ID, m.Seq, uuid.NewString(), store.TranslationDone, nil); changed {
		t.Error("a translation was recorded without the claim")
	}
	claim := claimOne(t, st, ctx, ch.ID, m.Seq)
	updated, changed, err := st.SetTranslation(ctx, ch.ID, m.Seq, claim, store.TranslationDone, map[string]string{"en": "hello", "ja": "こんにちは"})
	if err != nil || !changed || updated.Translations["ja"] != "こんにちは" {
		t.Fatalf("SetTranslation: %+v changed=%v err=%v", updated, changed, err)
	}
	if _, changed, _ := st.SetTranslation(ctx, ch.ID, m.Seq, claim, store.TranslationFailed, nil); changed {
		t.Error("a settled translation was overwritten")
	}

	msgs, err := st.Messages(ctx, ch.ID, 0, 10)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("Messages: %v %v", msgs, err)
	}
	if msgs[0].Translation != "" || msgs[1].Translation != store.TranslationDone || msgs[1].Translations["en"] != "hello" {
		t.Errorf("read back %+v", msgs)
	}

	earlier, err := st.Before(ctx, ch.ID, m.Seq, 5)
	if err != nil || len(earlier) != 1 || earlier[0].Seq != first.Seq {
		t.Errorf("Before: %+v %v", earlier, err)
	}
}

// claimOne claims the queue's pending messages and returns the token for the one at
// (channelID, seq). The test runs in a schema of its own, so the queue holds only its rows.
func claimOne(t *testing.T, st *store.Store, ctx context.Context, channelID string, seq int64) string {
	t.Helper()
	claims, err := st.ClaimPending(ctx, time.Hour, time.Hour, 50)
	if err != nil {
		t.Fatalf("ClaimPending: %v", err)
	}
	for _, c := range claims {
		if c.ChannelID == channelID && c.Seq == seq {
			return c.Claim
		}
	}
	t.Fatalf("message %s/%d was not claimed (claims %+v)", channelID, seq, claims)
	return ""
}
