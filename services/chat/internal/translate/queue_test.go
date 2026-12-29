package translate_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/chat/internal/rules"
	"github.com/otomo-live/otomo/services/chat/internal/store"
	"github.com/otomo-live/otomo/services/chat/internal/testdb"
	"github.com/otomo-live/otomo/services/chat/internal/translate"
)

// These tests run two worker "copies" against one real chat_message table, the way two chat
// replicas share the queue (design/38-replica-audit.md, risk 1). A killed copy is one whose
// context is cancelled while its engine call never returns, so it neither finishes nor
// releases its job. Each test has a schema of its own. They skip without CHAT_TEST_DATABASE_URL.

type queueFixture struct {
	t   *testing.T
	st  *store.Store
	ctx context.Context
	ch  store.Channel

	mu      sync.Mutex
	settled map[int64][]store.Message
}

func newQueue(t *testing.T) *queueFixture {
	t.Helper()
	db, ctx := testdb.OpenSchema(t, 16)
	st := store.New(db)
	ch, _, err := st.EnsureChannel(ctx, store.KindParty, uuid.NewString(), "test", time.Hour)
	if err != nil {
		t.Fatalf("EnsureChannel: %v", err)
	}
	return &queueFixture{t: t, st: st, ctx: ctx, ch: ch, settled: map[int64][]store.Message{}}
}

func (f *queueFixture) send(body string) store.Message {
	f.t.Helper()
	m, _, err := f.st.Append(f.ctx, store.Message{
		ChannelID: f.ch.ID, SenderID: uuid.NewString(), Body: body, Translation: store.TranslationPending,
	}, uuid.NewString(), 500, time.Hour)
	if err != nil {
		f.t.Fatalf("Append: %v", err)
	}
	return m
}

func (f *queueFixture) age(m store.Message, by time.Duration) {
	f.t.Helper()
	if _, err := f.st.DB.Pool.Exec(f.ctx, `UPDATE chat_message SET sent_at = now() - $3::bigint * interval '1 microsecond' WHERE channel_id = $1 AND seq = $2`,
		m.ChannelID, m.Seq, by.Microseconds()); err != nil {
		f.t.Fatalf("age: %v", err)
	}
}

// copy is one chat replica's worker on the shared table.
func (f *queueFixture) copy(eng translate.Engine, doc func() *rules.Rules, lease time.Duration, concurrency int) *translate.Worker {
	return &translate.Worker{
		Engine: eng, Store: f.st, Rules: doc, Concurrency: concurrency,
		Timeout: 10 * time.Second, RetryDelay: time.Millisecond,
		StaleAfter: time.Minute, Lease: lease, PollInterval: 50 * time.Millisecond,
		OnSettled: func(_ context.Context, m store.Message) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.settled[m.Seq] = append(f.settled[m.Seq], m)
		},
	}
}

func withRules() *rules.Rules { return &rules.Rules{Translation: &rule} }

// run starts w and returns a cancel (the "kill") and a channel closed when Run has returned.
func run(w *translate.Worker) (context.CancelFunc, <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.Run(ctx)
	}()
	return cancel, done
}

func (f *queueFixture) waitSettled(n int) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		got := len(f.settled)
		f.mu.Unlock()
		if got >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	f.t.Fatalf("settled %d messages, want %d", len(f.settled), n)
}

func (f *queueFixture) row(seq int64) (store.Message, bool) {
	f.t.Helper()
	msgs, err := f.st.Before(f.ctx, f.ch.ID, seq+1, 1) // the message at seq itself
	if err != nil || len(msgs) != 1 || msgs[0].Seq != seq {
		f.t.Fatalf("read message %d: %v %v", seq, msgs, err)
	}
	var claimed bool
	if err := f.st.DB.Pool.QueryRow(f.ctx, `SELECT translation_claimed_at IS NOT NULL FROM chat_message WHERE channel_id = $1 AND seq = $2`,
		f.ch.ID, seq).Scan(&claimed); err != nil {
		f.t.Fatalf("read claim: %v", err)
	}
	return msgs[0], claimed
}

// claim reads a message's claim token and when it was claimed, by the database's clock.
func (f *queueFixture) claim(seq int64) (string, time.Time) {
	f.t.Helper()
	var (
		token *string
		at    *time.Time
	)
	if err := f.st.DB.Pool.QueryRow(f.ctx, `SELECT translation_claim::text, translation_claimed_at FROM chat_message WHERE channel_id = $1 AND seq = $2`,
		f.ch.ID, seq).Scan(&token, &at); err != nil {
		f.t.Fatalf("read claim: %v", err)
	}
	if token == nil || at == nil {
		return "", time.Time{}
	}
	return *token, *at
}

// hangEngine never answers until released, and ignores its context: a copy stuck in an engine
// call, or killed in the middle of one.
type hangEngine struct {
	started chan struct{}
	release chan struct{}
}

func (h *hangEngine) Name() string { return "hang" }

func (h *hangEngine) Translate(_ context.Context, req translate.Request) (map[string]string, error) {
	h.started <- struct{}{}
	<-h.release
	return map[string]string{"en": "from the killed copy"}, nil
}

// TestAKilledCopysJobIsFinishedByAnotherOnceAfterTheLease: copy A claims a job and is killed
// mid-call. Copy B does not touch the job while A's lease lives, then claims and finishes it.
// When A's engine call finally returns, its answer is refused: one result, written by B.
func TestAKilledCopysJobIsFinishedByAnotherOnceAfterTheLease(t *testing.T) {
	f := newQueue(t)
	const lease = 800 * time.Millisecond
	m := f.send("hola")

	hang := &hangEngine{started: make(chan struct{}, 1), release: make(chan struct{})}
	a := f.copy(hang, withRules, lease, 1)
	killA, aDone := run(a)
	a.Enqueue(m, rule)
	select {
	case <-hang.started:
	case <-time.After(5 * time.Second):
		t.Fatal("copy A never started the job")
	}
	killA()
	claimA, claimedAt := f.claim(m.Seq)

	engB := &fakeEngine{}
	b := f.copy(engB, withRules, lease, 1)
	stopB, bDone := run(b)
	defer func() { stopB(); <-bDone }()

	// While A's lease lives, B polls but leaves the job alone.
	time.Sleep(time.Until(claimedAt.Add(lease - 250*time.Millisecond)))
	if c, _ := f.claim(m.Seq); c != claimA || len(engB.seen()) != 0 {
		t.Fatalf("copy B took the job inside A's lease (claim %q, A's %q, B's calls %d)", c, claimA, len(engB.seen()))
	}

	f.waitSettled(1)
	if n := len(engB.seen()); n != 1 {
		t.Errorf("copy B called its engine %d times, want 1", n)
	}

	close(hang.release) // A's call returns now, long after its lease
	select {
	case <-aDone:
	case <-time.After(5 * time.Second):
		t.Fatal("copy A's Run did not return")
	}
	time.Sleep(200 * time.Millisecond)

	got, claimed := f.row(m.Seq)
	if got.Translation != store.TranslationDone || got.Translations["en"] != "[en] hola" || claimed {
		t.Errorf("row after both copies: %+v (claimed %v)", got, claimed)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if n := len(f.settled[m.Seq]); n != 1 {
		t.Errorf("settled %d times, want once", n)
	}
}

// ctxEngine blocks until its context ends: an engine call cut short by a graceful shutdown.
type ctxEngine struct{ started chan struct{} }

func (c *ctxEngine) Name() string { return "ctx" }

func (c *ctxEngine) Translate(ctx context.Context, _ translate.Request) (map[string]string, error) {
	c.started <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

// TestAShutdownHandsTheJobBack: a copy stopped gracefully mid-job releases its claim, so another
// copy takes the job at once instead of waiting out an hour's lease.
func TestAShutdownHandsTheJobBack(t *testing.T) {
	f := newQueue(t)
	m := f.send("hola")
	eng := &ctxEngine{started: make(chan struct{}, 1)}
	a := f.copy(eng, withRules, time.Hour, 1)
	stopA, aDone := run(a)
	<-eng.started
	stopA()
	<-aDone
	if got, claimed := f.row(m.Seq); got.Translation != store.TranslationPending || claimed {
		t.Fatalf("after the shutdown: %+v (claimed %v)", got, claimed)
	}
	b := f.copy(&fakeEngine{}, withRules, time.Hour, 1)
	stopB, bDone := run(b)
	defer func() { stopB(); <-bDone }()
	f.waitSettled(1)
	if got, _ := f.row(m.Seq); got.Translation != store.TranslationDone {
		t.Errorf("copy B settled %+v", got)
	}
}

// TestACopyWithoutRulesLeavesTheQueueAlone: a copy whose chat.rules has not loaded neither claims
// a job nor fails one, not even a stale one. A copy with rules then does both.
func TestACopyWithoutRulesLeavesTheQueueAlone(t *testing.T) {
	f := newQueue(t)
	fresh := f.send("fresh")
	old := f.send("old")
	f.age(old, 2*time.Minute)

	eng := &fakeEngine{}
	a := f.copy(eng, func() *rules.Rules { return nil }, time.Second, 2)
	stopA, aDone := run(a)
	a.Enqueue(fresh, rule)
	time.Sleep(400 * time.Millisecond) // several polls
	stopA()
	<-aDone
	for _, m := range []store.Message{fresh, old} {
		if got, claimed := f.row(m.Seq); got.Translation != store.TranslationPending || claimed {
			t.Errorf("message %d after a copy without rules: %q (claimed %v)", m.Seq, got.Translation, claimed)
		}
	}
	if n := len(eng.seen()); n != 0 {
		t.Errorf("a copy without rules called its engine %d times", n)
	}

	b := f.copy(&fakeEngine{}, withRules, time.Second, 2)
	stopB, bDone := run(b)
	defer func() { stopB(); <-bDone }()
	f.waitSettled(2)
	if got, _ := f.row(fresh.Seq); got.Translation != store.TranslationDone {
		t.Errorf("fresh message: %q", got.Translation)
	}
	if got, _ := f.row(old.Seq); got.Translation != store.TranslationFailed {
		t.Errorf("stale message: %q", got.Translation)
	}
}

// TestTwoCopiesShareABacklogExactlyOnce: two copies draining one backlog call the engine once
// per message between them and settle each message once.
func TestTwoCopiesShareABacklogExactlyOnce(t *testing.T) {
	f := newQueue(t)
	const n = 40
	for i := 0; i < n; i++ {
		f.send(fmt.Sprintf("message %d", i))
	}
	engA, engB := &fakeEngine{}, &fakeEngine{}
	stopA, aDone := run(f.copy(engA, withRules, time.Minute, 3))
	stopB, bDone := run(f.copy(engB, withRules, time.Minute, 3))
	defer func() { stopA(); stopB(); <-aDone; <-bDone }()
	f.waitSettled(n)
	time.Sleep(200 * time.Millisecond)

	if calls := len(engA.seen()) + len(engB.seen()); calls != n {
		t.Errorf("engine calls = %d (A %d, B %d), want %d", calls, len(engA.seen()), len(engB.seen()), n)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for seq, ms := range f.settled {
		if len(ms) != 1 || ms[0].Translation != store.TranslationDone {
			t.Errorf("message %d settled %d times: %+v", seq, len(ms), ms)
		}
	}
}

// TestStaleJobsAreFailedOnceAcrossCopies: messages that waited past StaleAfter are failed, once
// each, by whichever copy sweeps first, and never sent to an engine.
func TestStaleJobsAreFailedOnceAcrossCopies(t *testing.T) {
	f := newQueue(t)
	const n = 10
	for i := 0; i < n; i++ {
		f.age(f.send(fmt.Sprintf("old %d", i)), 2*time.Minute)
	}
	engA, engB := &fakeEngine{}, &fakeEngine{}
	stopA, aDone := run(f.copy(engA, withRules, time.Second, 2))
	stopB, bDone := run(f.copy(engB, withRules, time.Second, 2))
	defer func() { stopA(); stopB(); <-aDone; <-bDone }()
	f.waitSettled(n)
	time.Sleep(300 * time.Millisecond)

	if calls := len(engA.seen()) + len(engB.seen()); calls != 0 {
		t.Errorf("stale messages reached an engine %d times", calls)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for seq, ms := range f.settled {
		if len(ms) != 1 || ms[0].Translation != store.TranslationFailed {
			t.Errorf("message %d settled %d times: %+v", seq, len(ms), ms)
		}
	}
}
