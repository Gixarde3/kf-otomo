package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
)

// fakePatch is Patch's policy per channel. An error answers every fetch, which is an
// outage; a channel with no policy has no release.
type fakePatch struct {
	mu       sync.Mutex
	policies map[string]Policy
	err      error
	changed  chan struct{}
}

func newFakePatch() *fakePatch {
	return &fakePatch{policies: map[string]Policy{}, changed: make(chan struct{})}
}

func (f *fakePatch) set(p Policy, wake bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.policies[p.Channel] = p
	if wake {
		close(f.changed)
		f.changed = make(chan struct{})
	}
}

func (f *fakePatch) fail(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func tagOf(p Policy) string { return p.ManifestETag }

func (f *fakePatch) Fetch(ctx context.Context, channel, etag string, wait time.Duration) (Policy, string, error) {
	deadline := time.After(wait)
	for {
		f.mu.Lock()
		err, p, ok, changed := f.err, f.policies[channel], false, f.changed
		_, ok = f.policies[channel]
		f.mu.Unlock()
		switch {
		case err != nil:
			return Policy{}, "", err
		case ok && tagOf(p) != etag:
			return p, tagOf(p), nil
		}
		if wait == 0 {
			if !ok {
				return Policy{}, "", ErrNoRelease
			}
			return Policy{}, etag, ErrNotModified
		}
		select {
		case <-changed:
		case <-deadline:
			if !ok {
				return Policy{}, "", ErrNoRelease
			}
			return Policy{}, etag, ErrNotModified
		case <-ctx.Done():
			return Policy{}, "", ctx.Err()
		}
	}
}

// fakeStore is the cache in memory.
type fakeStore struct {
	mu     sync.Mutex
	rows   map[string]snapshot.ChannelRow
	source map[string]string
	writes int
	err    error
}

func newFakeStore() *fakeStore {
	return &fakeStore{rows: map[string]snapshot.ChannelRow{}, source: map[string]string{}}
}

func (s *fakeStore) ReadUpdateCache(context.Context) ([]snapshot.ChannelRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []snapshot.ChannelRow
	for _, r := range s.rows {
		out = append(out, r)
	}
	return out, nil
}

func (s *fakeStore) WriteUpdateCache(_ context.Context, row snapshot.ChannelRow, source string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.rows[row.Channel] = row
	s.source[row.Channel] = source
	s.writes++
	return nil
}

func (s *fakeStore) row(channel string) (snapshot.ChannelRow, string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rows[channel], s.source[channel], s.writes
}

func live(release int64) Policy {
	return Policy{Channel: "live", ReleaseID: release, ManifestETag: `"m` + string(rune('0'+release)) + `"`,
		MinClientVersion: "1.4.0", ClientUpdate: json.RawMessage(`{"latest_version":"1.4.2"}`)}
}

func newReconciler(t *testing.T, p Fetcher, s Store) (*Reconciler, *int) {
	t.Helper()
	rebuilds := new(int)
	r := New(p, s, func(context.Context) error { *rebuilds++; return nil },
		time.Hour, time.Second, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.wait = 50 * time.Millisecond
	r.grace = time.Millisecond
	return r, rebuilds
}

// A poll on a fresh cache writes each channel Patch has, and a channel with no release
// is left absent: that means no gate, not an error.
func TestPollCopiesWhatPatchHasLoaded(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	patch.set(live(42), false)
	r, rebuilds := newReconciler(t, patch, store)

	r.poll(t.Context(), false)

	row, source, writes := store.row("live")
	if row.ReleaseID != 42 || row.ManifestETag != live(42).ManifestETag || row.MinClientVersion != "1.4.0" ||
		string(row.ClientUpdate) != `{"latest_version":"1.4.2"}` || source != SourcePoll {
		t.Errorf("row = %+v from %s", row, source)
	}
	if writes != 1 {
		t.Errorf("writes = %d, want the one channel with a release", writes)
	}
	if *rebuilds != 1 {
		t.Errorf("rebuilds = %d, want 1", *rebuilds)
	}
	if got := testutil.ToFloat64(r.errors.WithLabelValues("dev", reasonStatus)); got != 0 {
		t.Errorf("a channel with no release counted as an error: %v", got)
	}
}

// R6: an unchanged policy does not move the revision, so no write and no rebuild.
func TestAnUnchangedPolicyWritesNothing(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	patch.set(live(42), false)
	r, rebuilds := newReconciler(t, patch, store)

	r.poll(t.Context(), false)
	r.poll(t.Context(), true)
	r.poll(t.Context(), true)
	if _, _, writes := store.row("live"); writes != 1 || *rebuilds != 1 {
		t.Errorf("writes = %d, rebuilds = %d, want 1 and 1", writes, *rebuilds)
	}
}

// A restart compares with what the cache holds instead of writing it again.
func TestARestartDoesNotRewriteTheCache(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	patch.set(live(42), false)
	first, _ := newReconciler(t, patch, store)
	first.poll(t.Context(), false)

	second, _ := newReconciler(t, patch, store)
	second.seed(t.Context())
	second.poll(t.Context(), false)
	if _, _, writes := store.row("live"); writes != 1 {
		t.Errorf("writes = %d, want the first process's one", writes)
	}
}

// The Done when: a release the watch never delivered is corrected by the poll, and it
// counts as drift, so a dropped notification is a metric.
func TestThePollCorrectsADroppedNotificationAndCountsIt(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	patch.set(live(42), false)
	r, _ := newReconciler(t, patch, store)
	r.poll(t.Context(), false)

	patch.set(live(43), false)
	r.poll(t.Context(), true)

	if row, source, _ := store.row("live"); row.ReleaseID != 43 || source != SourcePoll {
		t.Errorf("row = %+v from %s", row, source)
	}
	if got := testutil.ToFloat64(r.drift.WithLabelValues("live", SourcePoll)); got != 1 {
		t.Errorf("drift = %v, want 1", got)
	}
}

// A release the watch delivered is not drift, even though the poll sees it next.
func TestAWatchedReleaseIsNotDrift(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	patch.set(live(42), false)
	r, _ := newReconciler(t, patch, store)
	r.wait = 10 * time.Second
	r.poll(t.Context(), false)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.watch(ctx, "live")
	}()

	patch.set(live(43), true)
	waitFor(t, func() bool {
		row, source, _ := store.row("live")
		return row.ReleaseID == 43 && source == SourceNotify
	})
	r.poll(t.Context(), true)
	if got := testutil.ToFloat64(r.drift.WithLabelValues("live", SourcePoll)); got != 0 {
		t.Errorf("drift = %v, want 0", got)
	}
	cancel()
	<-done
}

// A poll that races a watch already holding the release gives it the grace to finish,
// so a publish does not look like drift.
func TestThePollLetsARunningWatchFinish(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	patch.set(live(42), false)
	r, _ := newReconciler(t, patch, store)
	r.grace = 200 * time.Millisecond
	r.poll(t.Context(), false)

	patch.set(live(43), false)
	go func() {
		time.Sleep(20 * time.Millisecond)
		r.apply(context.Background(), live(43), SourceNotify)
	}()
	r.poll(t.Context(), true)

	if got := testutil.ToFloat64(r.drift.WithLabelValues("live", SourcePoll)); got != 0 {
		t.Errorf("drift = %v, want 0", got)
	}
	if _, source, _ := store.row("live"); source != SourceNotify {
		t.Errorf("source = %s, want the watch's", source)
	}
}

// A rollback brings back an earlier id, so a lower id is a change, not a stale answer.
func TestARollbackIsApplied(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	patch.set(live(43), false)
	r, _ := newReconciler(t, patch, store)
	r.poll(t.Context(), false)

	patch.set(live(42), false)
	r.poll(t.Context(), true)
	if row, _, _ := store.row("live"); row.ReleaseID != 42 {
		t.Errorf("release = %d, want the rollback's 42", row.ReleaseID)
	}
}

// The Done when: a Patch outage does not reopen a closed gate. The row stays exactly as
// it was, and the outage is counted.
func TestAPatchOutageKeepsTheLastGoodPolicy(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	patch.set(live(42), false)
	r, rebuilds := newReconciler(t, patch, store)
	r.poll(t.Context(), false)
	before, _, _ := store.row("live")

	patch.fail(&FetchError{reasonUnreachable, errors.New("connection refused")})
	r.poll(t.Context(), true)
	r.poll(t.Context(), true)

	after, _, writes := store.row("live")
	if writes != 1 || after.ReleaseID != before.ReleaseID || string(after.ClientUpdate) != string(before.ClientUpdate) {
		t.Errorf("after an outage: row %+v, writes %d", after, writes)
	}
	if *rebuilds != 1 {
		t.Errorf("rebuilds = %d, want no more", *rebuilds)
	}
	if got := testutil.ToFloat64(r.errors.WithLabelValues("live", reasonUnreachable)); got != 2 {
		t.Errorf("fetch errors = %v, want 2", got)
	}
}

// The cache age climbs while Patch is away, which is what §15 says an operator sees.
func TestTheCacheAgeClimbsDuringAnOutage(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	patch.set(live(42), false)
	r, _ := newReconciler(t, patch, store)
	now := time.Now()
	r.now = func() time.Time { return now }
	r.poll(t.Context(), false)

	patch.fail(&FetchError{reasonStatus, errors.New("503")})
	now = now.Add(90 * time.Second)
	r.poll(t.Context(), true)
	if got := testutil.ToFloat64(r.age.WithLabelValues("live")); got != 90 {
		t.Errorf("age = %v, want 90", got)
	}
}

// A store that refuses the write leaves the policy unheld, so the next pass retries it.
func TestAFailedWriteIsRetried(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	patch.set(live(42), false)
	store.err = errors.New("postgres is down")
	r, _ := newReconciler(t, patch, store)

	r.poll(t.Context(), false)
	if got := testutil.ToFloat64(r.errors.WithLabelValues("live", reasonStore)); got != 1 {
		t.Errorf("store errors = %v, want 1", got)
	}
	store.err = nil
	r.poll(t.Context(), false)
	if row, _, _ := store.row("live"); row.ReleaseID != 42 {
		t.Errorf("row = %+v", row)
	}
}

// The watch backs off after a failure rather than spinning (R45), and recovers.
func TestTheWatchBacksOffAndRecovers(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	patch.fail(&FetchError{reasonUnreachable, errors.New("connection refused")})
	r, _ := newReconciler(t, patch, store)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.watch(ctx, "live")
	}()
	time.Sleep(300 * time.Millisecond)
	if got := testutil.ToFloat64(r.errors.WithLabelValues("live", reasonUnreachable)); got > 2 {
		t.Errorf("%v fetches in 300 ms: the watch is not backing off", got)
	}

	patch.fail(nil)
	patch.set(live(42), true)
	waitFor(t, func() bool {
		row, _, _ := store.row("live")
		return row.ReleaseID == 42
	})
	cancel()
	<-done
}

// Run starts from the cache, so a restart with Patch unchanged writes nothing and moves
// no revision.
func TestRunSeedsFromTheCacheAndWritesNothing(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	p := live(42)
	patch.set(p, false)
	store.rows["live"] = snapshot.ChannelRow{Channel: "live", ReleaseID: 42, ManifestETag: p.ManifestETag}
	r, rebuilds := newReconciler(t, patch, store)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	if _, _, writes := store.row("live"); writes != 0 || *rebuilds != 0 {
		t.Errorf("writes = %d, rebuilds = %d, want none", writes, *rebuilds)
	}
}

func TestRunStopsWithItsContext(t *testing.T) {
	patch, store := newFakePatch(), newFakeStore()
	patch.set(live(42), true)
	r, _ := newReconciler(t, patch, store)
	r.interval = 10 * time.Millisecond

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()
	waitFor(t, func() bool {
		row, _, _ := store.row("live")
		return row.ReleaseID == 42
	})
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// patchServer answers one fixed response, recording the request.
func patchServer(t *testing.T, status int, etag, body string) (*Client, *http.Request) {
	t.Helper()
	seen := &http.Request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seen = *r
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &Client{BaseURL: srv.URL + "/", Key: "the-key", HTTP: srv.Client()}, seen
}

func TestFetchSendsTheKeyTheETagAndTheWait(t *testing.T) {
	c, seen := patchServer(t, http.StatusNotModified, `"tag"`, "")
	_, _, err := c.Fetch(t.Context(), "live", `"tag"`, 20*time.Second)
	if !errors.Is(err, ErrNotModified) {
		t.Fatalf("Fetch = %v", err)
	}
	if seen.URL.Path != "/internal/patch/client/live" || seen.URL.Query().Get("wait") != "20" ||
		seen.Header.Get("Authorization") != "Bearer the-key" || seen.Header.Get("If-None-Match") != `"tag"` {
		t.Errorf("request = %s %v", seen.URL, seen.Header)
	}
}

// A document that does not say what it is must not replace a gate.
func TestFetchRefusesABodyThatDoesNotSayWhatItIs(t *testing.T) {
	cases := map[string]struct{ etag, body string }{
		"not JSON":        {`"t"`, `<html>`},
		"another channel": {`"t"`, `{"channel":"dev","release_id":1,"manifest_etag":"m"}`},
		"no release":      {`"t"`, `{"channel":"live","manifest_etag":"m"}`},
		"no manifest tag": {`"t"`, `{"channel":"live","release_id":1}`},
		"no ETag":         {``, `{"channel":"live","release_id":1,"manifest_etag":"m"}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			c, _ := patchServer(t, http.StatusOK, tc.etag, tc.body)
			_, _, err := c.Fetch(t.Context(), "live", "", 0)
			var fe *FetchError
			if !errors.As(err, &fe) || fe.Reason != reasonBadBody {
				t.Errorf("Fetch = %v, want a bad_json FetchError", err)
			}
		})
	}
}

func TestFetchNamesWhatWentWrong(t *testing.T) {
	c, _ := patchServer(t, http.StatusNotFound, "", "")
	if _, _, err := c.Fetch(t.Context(), "live", "", 0); !errors.Is(err, ErrNoRelease) {
		t.Errorf("404 = %v", err)
	}
	c, _ = patchServer(t, http.StatusInternalServerError, "", "")
	var fe *FetchError
	if _, _, err := c.Fetch(t.Context(), "live", "", 0); !errors.As(err, &fe) || fe.Reason != reasonStatus {
		t.Errorf("500 = %v", err)
	}
	c = &Client{BaseURL: "http://127.0.0.1:1", Key: "the-key", HTTP: http.DefaultClient}
	_, _, err := c.Fetch(t.Context(), "live", "", 0)
	if !errors.As(err, &fe) || fe.Reason != reasonUnreachable {
		t.Errorf("a closed port = %v", err)
	}
	if strings.Contains(err.Error(), "the-key") {
		t.Errorf("the error carries the key: %v", err)
	}
}
