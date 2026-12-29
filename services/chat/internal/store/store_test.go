package store_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/chat/internal/store"
	"github.com/otomo-live/otomo/services/chat/internal/testdb"
)

// These tests need real Postgres, because everything they assert is a property of the schema and
// of one transaction: the sequence is a counter on the channel row, retention is a DELETE, and
// the expiry sweep is a cascading DELETE. They skip without CHAT_TEST_DATABASE_URL.

func newStore(t *testing.T) (*store.Store, context.Context) {
	t.Helper()
	db, ctx := testdb.Open(t)
	return store.New(db), ctx
}

// newChannel creates a channel with a fresh scope so tests never meet each other's rows. A global
// channel takes no lifetime and is the instance's single row, so it is shared by every test in this
// package; a test that asserts about sequence numbers or retention therefore uses a scoped channel
// with a fresh scope, and gets a row of its own.
func newChannel(t *testing.T, st *store.Store, ctx context.Context, kind store.Kind) store.Channel {
	t.Helper()
	scope, ttl := "", time.Duration(0)
	if kind.Scoped() {
		scope, ttl = uuid.NewString(), time.Hour
	} else {
		kind = store.KindParty
		scope, ttl = uuid.NewString(), time.Hour
	}
	ch, _, err := st.EnsureChannel(ctx, kind, scope, "test", ttl)
	if err != nil {
		t.Fatalf("EnsureChannel: %v", err)
	}
	return ch
}

// newGlobal returns the instance's global channel, creating it if this run is the first.
func newGlobal(t *testing.T, st *store.Store, ctx context.Context) store.Channel {
	t.Helper()
	ch, _, err := st.EnsureChannel(ctx, store.KindGlobal, "", "global", 0)
	if err != nil {
		t.Fatalf("EnsureChannel(global): %v", err)
	}
	return ch
}

// append1 stores one message with a fresh key. A global channel is given no lifetime, because it
// has none.
func append1(t *testing.T, st *store.Store, ctx context.Context, ch store.Channel, sender, body string, retention int) store.Message {
	t.Helper()
	ttl := time.Duration(0)
	if ch.Kind.Scoped() {
		ttl = time.Hour
	}
	m, _, err := st.Append(ctx, store.Message{ChannelID: ch.ID, SenderID: sender, Body: body}, uuid.NewString(), retention, ttl)
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	return m
}

// TestSequenceIsPerChannelAndIndependent is the sequence contract: strictly increasing inside one
// channel, and starting at one in every other channel whatever has happened in the first.
func TestSequenceIsPerChannelAndIndependent(t *testing.T) {
	st, ctx := newStore(t)
	sender := uuid.NewString()

	busy := newChannel(t, st, ctx, store.KindParty)
	quiet := newChannel(t, st, ctx, store.KindParty)

	var busySeqs []int64
	for range 3 {
		m := append1(t, st, ctx, busy, sender, "busy", 500)
		busySeqs = append(busySeqs, m.Seq)
	}
	for i, seq := range busySeqs {
		if want := int64(i + 1); seq != want {
			t.Errorf("busy message %d has seq %d, want %d", i+1, seq, want)
		}
	}

	for i := range 2 {
		m := append1(t, st, ctx, quiet, sender, "quiet", 500)
		if want := int64(i + 1); m.Seq != want {
			t.Errorf("quiet message %d has seq %d, want %d: a busy channel renumbered a quiet one", i+1, m.Seq, want)
		}
	}

	// And the read returns them ascending, with `after` exclusive.
	msgs, err := st.Messages(ctx, busy.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != 3 {
		t.Fatalf("read %d messages, want 3", len(msgs))
	}
	for i := 1; i < len(msgs); i++ {
		if msgs[i].Seq <= msgs[i-1].Seq {
			t.Errorf("messages are not ascending: %d then %d", msgs[i-1].Seq, msgs[i].Seq)
		}
	}
	tail, err := st.Messages(ctx, busy.ID, msgs[1].Seq, 10)
	if err != nil {
		t.Fatalf("Messages after a cursor: %v", err)
	}
	if len(tail) != 1 || tail[0].Seq != msgs[2].Seq {
		t.Errorf("read after seq %d = %v, want just seq %d", msgs[1].Seq, tail, msgs[2].Seq)
	}
}

// TestRetentionKeepsTheLastFiveHundred is the retention rule: the chapter of a channel's history a
// deployment keeps is bounded, and the bound is the newest messages, not the oldest.
func TestRetentionKeepsTheLastFiveHundred(t *testing.T) {
	st, ctx := newStore(t)
	sender := uuid.NewString()
	ch := newChannel(t, st, ctx, store.KindParty)

	const keep = 500
	for i := range keep + 1 {
		if _, _, err := st.Append(ctx, store.Message{ChannelID: ch.ID, SenderID: sender, Body: "m"}, uuid.NewString(), keep, time.Hour); err != nil {
			t.Fatalf("Append %d: %v", i+1, err)
		}
	}

	msgs, err := st.Messages(ctx, ch.ID, 0, keep+100)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != keep {
		t.Fatalf("%d messages retained, want %d", len(msgs), keep)
	}
	if first := msgs[0].Seq; first != 2 {
		t.Errorf("the oldest retained message has seq %d, want 2: trimming a channel of 501 must drop seq 1", first)
	}
	if last := msgs[len(msgs)-1].Seq; last != keep+1 {
		t.Errorf("the newest message has seq %d, want %d", last, keep+1)
	}

	// A shorter window is honoured too, and it is what an instance configures.
	short := newChannel(t, st, ctx, store.KindParty)
	for range 4 {
		append1(t, st, ctx, short, sender, "m", 2)
	}
	got, err := st.Messages(ctx, short.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(got) != 2 {
		t.Errorf("%d messages retained with a window of 2, want 2", len(got))
	}
}

// TestAppendIsIdempotentOnTheSenderKey: the same key from the same sender is one message, and a
// different sender choosing the same key is a different one.
func TestAppendIsIdempotentOnTheSenderKey(t *testing.T) {
	st, ctx := newStore(t)
	alice, bob := uuid.NewString(), uuid.NewString()
	ch := newChannel(t, st, ctx, store.KindParty)

	first, created, err := st.Append(ctx, store.Message{ChannelID: ch.ID, SenderID: alice, Body: "hello"}, "the-key", 500, time.Hour)
	if err != nil || !created {
		t.Fatalf("first append: created=%v err=%v", created, err)
	}
	again, created, err := st.Append(ctx, store.Message{ChannelID: ch.ID, SenderID: alice, Body: "hello"}, "the-key", 500, time.Hour)
	if err != nil {
		t.Fatalf("replayed append: %v", err)
	}
	if created {
		t.Error("the replay reported a new message")
	}
	if again.Seq != first.Seq {
		t.Errorf("replay seq = %d, first seq = %d", again.Seq, first.Seq)
	}
	msgs, err := st.Messages(ctx, ch.ID, 0, 10)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("%d messages stored, want 1", len(msgs))
	}

	// The key is scoped by sender: bob reusing it writes his own message.
	his, created, err := st.Append(ctx, store.Message{ChannelID: ch.ID, SenderID: bob, Body: "mine"}, "the-key", 500, time.Hour)
	if err != nil || !created {
		t.Fatalf("another sender's append: created=%v err=%v", created, err)
	}
	if his.Seq == first.Seq {
		t.Error("two senders' messages share a sequence number")
	}
}

// TestSweepExpiredTakesTheMessagesWithIt: an expiring channel is deleted, and its history goes with
// it rather than being left for a scope that no longer exists.
func TestSweepExpiredTakesTheMessagesWithIt(t *testing.T) {
	st, ctx := newStore(t)
	sender := uuid.NewString()

	scoped := newChannel(t, st, ctx, store.KindParty)
	permanent := newGlobal(t, st, ctx)
	append1(t, st, ctx, scoped, sender, "goodbye", 500)
	kept := append1(t, st, ctx, permanent, sender, "still here", 500)

	// Nothing this test created is due yet.
	swept, err := st.SweepExpired(ctx, time.Now())
	if err != nil {
		t.Fatalf("SweepExpired: %v", err)
	}
	if slices.Contains(swept, scoped.ID) {
		t.Fatalf("swept %s before its deadline", scoped.ID)
	}

	swept, err = st.SweepExpired(ctx, time.Now().Add(2*time.Hour))
	if err != nil {
		t.Fatalf("SweepExpired: %v", err)
	}
	if !slices.Contains(swept, scoped.ID) {
		t.Fatalf("swept %v, want it to include %s", swept, scoped.ID)
	}
	if _, err := st.Channel(ctx, scoped.ID); err == nil {
		t.Error("the expired channel is still there")
	}
	// The global channel is not swept and keeps its message: it has no deadline, and "forever" is
	// the one lifetime nothing may configure for a scoped channel and the only one global has.
	if _, err := st.Channel(ctx, permanent.ID); err != nil {
		t.Errorf("the global channel was swept: %v", err)
	}
	// The global channel is one row shared by every test and every run against this database, so
	// it holds whatever they left there too: assert about the message this test wrote, read after
	// the sweep, not about how many there are. The limit is the retention this test appended with,
	// so the read cannot window past it.
	msgs, err := st.Messages(ctx, permanent.ID, kept.Seq-1, 500)
	if err != nil {
		t.Fatalf("Messages on the global channel: %v", err)
	}
	if !slices.ContainsFunc(msgs, func(m store.Message) bool {
		return m.Seq == kept.Seq && m.SenderID == sender && m.Body == "still here"
	}) {
		t.Errorf("the global channel lost the message this test wrote (seq %d); it holds %+v", kept.Seq, msgs)
	}
}

// TestEnsureChannelIsOneRowPerScope: the id is derived from the kind and the scope, so asking twice
// is one channel, and a new title replaces the old one without moving the channel.
func TestEnsureChannelIsOneRowPerScope(t *testing.T) {
	st, ctx := newStore(t)
	scope := uuid.NewString()

	first, created, err := st.EnsureChannel(ctx, store.KindParty, scope, "Old name", time.Hour)
	if err != nil || !created {
		t.Fatalf("first EnsureChannel: created=%v err=%v", created, err)
	}
	second, created, err := st.EnsureChannel(ctx, store.KindParty, scope, "New name", time.Hour)
	if err != nil {
		t.Fatalf("second EnsureChannel: %v", err)
	}
	if created {
		t.Error("the second call reported a new channel")
	}
	if second.ID != first.ID || second.CreatedAt != first.CreatedAt {
		t.Errorf("the channel moved: %+v then %+v", first, second)
	}
	if second.Title != "New name" {
		t.Errorf("title = %q, want the new one", second.Title)
	}
	if !first.ExpiresAt.Equal(second.ExpiresAt) {
		t.Errorf("a resolve changed the expiry: %v then %v", first.ExpiresAt, second.ExpiresAt)
	}
	if first.ID != store.ChannelID(store.KindParty, scope) {
		t.Errorf("id = %q, want %q", first.ID, store.ChannelID(store.KindParty, scope))
	}
}

// TestSchemaRefusesAScopedChannelWithoutALifetime is the database's own rule, checked directly
// because it is what stops a future code path from creating a channel that outlives its scope:
// every scoped channel carries an expiry, and the global one never does.
func TestSchemaRefusesAScopedChannelWithoutALifetime(t *testing.T) {
	db, ctx := testdb.Open(t)

	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	_, err = tx.Exec(ctx, `
		INSERT INTO chat_channel (id, kind, scope_ref, title) VALUES ($1, 'party', $2, 'no lifetime')`,
		store.ChannelID(store.KindParty, uuid.NewString()), uuid.NewString())
	if err == nil {
		t.Fatal("a party channel with no expires_at was accepted")
	}
	if !strings.Contains(err.Error(), "chat_channel_check") && !strings.Contains(err.Error(), "check constraint") {
		t.Errorf("error does not name a check constraint: %v", err)
	}
}

// TestSchemaAllowsOneGlobalChannel: the global channel is the instance's, so a second row is
// refused by the partial unique index — and NULL scope_ref means the plain UNIQUE over
// (kind, scope_ref) would not have refused it.
func TestSchemaAllowsOneGlobalChannel(t *testing.T) {
	db, ctx := testdb.Open(t)

	tx, err := db.Pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `INSERT INTO chat_channel (id, kind) VALUES ('global', 'global') ON CONFLICT (id) DO NOTHING`); err != nil {
		t.Fatalf("insert the global channel: %v", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO chat_channel (id, kind) VALUES ('global-second', 'global')`); err == nil {
		t.Fatal("a second global channel was accepted")
	}
}
