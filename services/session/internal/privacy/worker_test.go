package privacy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/store"
)

// memStore is the store's request half in memory, with the same rules the SQL has: a claim
// takes a due request whose lease is free, a failed step counts attempts, and a finished
// export keeps only sizes in its steps.
type memStore struct {
	mu     sync.Mutex
	req    *store.DataRequest
	lease  time.Time
	bundle []byte
}

func newMem(kind string, steps ...string) *memStore {
	r := &store.DataRequest{ID: uuid.New(), PlayerID: uuid.New(), Kind: kind, State: store.RequestQueued, NotBefore: time.Now().Add(-time.Second)}
	for i, s := range steps {
		r.Steps = append(r.Steps, store.DataRequestStep{Service: s, Position: i, State: store.StepPending})
	}
	return &memStore{req: r}
}

func (m *memStore) ClaimDataRequest(_ context.Context, now time.Time, lease time.Duration) (*store.DataRequest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.req
	if (r.State != store.RequestQueued && r.State != store.RequestRunning) || r.NotBefore.After(now) || m.lease.After(now) {
		return nil, nil
	}
	r.State, r.Attempts, m.lease = store.RequestRunning, r.Attempts+1, now.Add(lease)
	c := *r
	c.Steps = slices.Clone(r.Steps)
	return &c, nil
}

func (m *memStore) step(service string) *store.DataRequestStep {
	for i := range m.req.Steps {
		if m.req.Steps[i].Service == service {
			return &m.req.Steps[i]
		}
	}
	panic("no step " + service)
}

func (m *memStore) FinishStep(_ context.Context, _ uuid.UUID, service, state string, outcome json.RawMessage, errText string, failAfter int) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.step(service)
	s.Attempts++
	if state == store.StepDone || state == store.StepSkipped {
		s.State, s.Outcome = state, outcome
	} else if s.Attempts >= failAfter {
		s.State, s.LastError = store.StepFailed, errText
	} else {
		s.LastError = errText
	}
	return s.State, nil
}

func (m *memStore) PostponeDataRequest(_ context.Context, _ uuid.UUID, next time.Time, errText string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lease, m.req.NotBefore, m.req.LastError = time.Time{}, next, errText
	return nil
}

func (m *memStore) FinishDataRequest(_ context.Context, _ uuid.UUID, state string, bundle []byte, _ *time.Time, errText string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.req.State, m.bundle, m.req.LastError, m.lease = state, bundle, errText, time.Time{}
	return nil
}

// fakeSubject records calls and fails while failures > 0.
type fakeSubject struct {
	name     string
	calls    *[]string
	failures int
	mu       sync.Mutex
}

func (f *fakeSubject) answer(kind string, player uuid.UUID) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*f.calls = append(*f.calls, f.name+":"+kind)
	if f.failures > 0 {
		f.failures--
		return nil, errors.New(f.name + " is down")
	}
	return json.Marshal(map[string]any{"schema_version": 1, "service": f.name, "player_id": player.String(), "data": map[string]any{"rows": []int{1}}})
}

func (f *fakeSubject) Export(_ context.Context, p uuid.UUID) (json.RawMessage, error) {
	return f.answer("export", p)
}
func (f *fakeSubject) Erase(_ context.Context, p uuid.UUID) (json.RawMessage, error) {
	return f.answer("erase", p)
}

func TestExportBuildsOneBundleAndNamesTheServicesNotAsked(t *testing.T) {
	var calls []string
	m := newMem(store.KindExport, "auth", "session", "telemetry")
	w := NewWorker(m, map[string]Subject{
		"auth":    &fakeSubject{name: "auth", calls: &calls},
		"session": &fakeSubject{name: "session", calls: &calls},
	}, Settings{}, nil)

	if worked, err := w.Tick(t.Context()); err != nil || !worked {
		t.Fatalf("tick = %v, %v", worked, err)
	}
	if m.req.State != store.RequestDone {
		t.Fatalf("state = %s (%s)", m.req.State, m.req.LastError)
	}
	var b Bundle
	if err := json.Unmarshal(m.bundle, &b); err != nil {
		t.Fatal(err)
	}
	if b.PlayerID != m.req.PlayerID.String() || len(b.Services) != 2 || b.Services["auth"] == nil || b.Services["session"] == nil {
		t.Fatalf("bundle = %+v", b)
	}
	if !slices.Equal(b.NotAsked, []string{"telemetry"}) || m.step("telemetry").State != store.StepSkipped {
		t.Fatalf("not asked = %v, telemetry step %+v", b.NotAsked, *m.step("telemetry"))
	}
	if worked, _ := w.Tick(t.Context()); worked {
		t.Fatal("a finished request was worked again")
	}
}

func TestEraseStopsAtAFailureAndResumesWithoutRepeatingFinishedSteps(t *testing.T) {
	var calls []string
	m := newMem(store.KindErase, Steps(store.KindErase)...)
	subjects := map[string]Subject{}
	for _, name := range EraseOrder {
		subjects[name] = &fakeSubject{name: name, calls: &calls}
	}
	subjects["economy"].(*fakeSubject).failures = 1

	w := NewWorker(m, subjects, Settings{Backoff: time.Hour, FailAfter: 5}, nil)
	if _, err := w.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Everything before the economy ran; nothing after it, Auth least of all.
	if want := []string{"chat:erase", "matchmaker:erase", "allocator:erase", "patch:erase", "telemetry:erase", "economy:erase"}; !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	if m.req.State != store.RequestRunning || !m.req.NotBefore.After(time.Now()) {
		t.Fatalf("after a failure the request is %s, due %s; want running, postponed", m.req.State, m.req.NotBefore)
	}

	// The process dies here. A new worker (another copy, or the same one restarted) finds the
	// request once its backoff is over and finishes it, calling only what had not finished.
	calls = calls[:0]
	m.req.NotBefore = time.Now().Add(-time.Second)
	w2 := NewWorker(m, subjects, Settings{Backoff: time.Hour, FailAfter: 5}, nil)
	if _, err := w2.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if want := []string{"economy:erase", "session:erase", "auth:erase"}; !slices.Equal(calls, want) {
		t.Fatalf("resumed calls = %v, want %v", calls, want)
	}
	if m.req.State != store.RequestDone || m.bundle != nil {
		t.Fatalf("erase finished as %s with bundle %q", m.req.State, m.bundle)
	}
	for _, s := range m.req.Steps {
		if s.State != store.StepDone || len(s.Outcome) == 0 {
			t.Errorf("step %s = %s with outcome %q", s.Service, s.State, s.Outcome)
		}
	}
}

func TestAStepThatKeepsFailingFailsTheRequest(t *testing.T) {
	var calls []string
	m := newMem(store.KindErase, "chat", "auth")
	w := NewWorker(m, map[string]Subject{
		"chat": &fakeSubject{name: "chat", calls: &calls, failures: 100},
		"auth": &fakeSubject{name: "auth", calls: &calls},
	}, Settings{Backoff: time.Nanosecond, FailAfter: 3}, nil)
	for i := 0; i < 5; i++ {
		m.req.NotBefore = time.Now().Add(-time.Second)
		if _, err := w.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if m.req.State != store.RequestFailed || m.step("chat").State != store.StepFailed || m.step("auth").State != store.StepPending {
		t.Fatalf("request %s, chat %s, auth %s", m.req.State, m.step("chat").State, m.step("auth").State)
	}
	if slices.Contains(calls, "auth:erase") {
		t.Fatal("auth was erased while chat still held the player's data")
	}
}

func TestHTTPSubjectCallsTheContractRoutes(t *testing.T) {
	player := uuid.New()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"schema_version":1,"service":"chat","data":{}}`))
		case http.MethodDelete:
			http.Error(w, `{"error":{"code":"internal"}}`, http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	s := NewHTTPSubject("chat", srv.URL+"/", "k3y", time.Second, nil)
	out, err := s.Export(t.Context(), player)
	if err != nil || !json.Valid(out) {
		t.Fatalf("export = %s, %v", out, err)
	}
	if _, err := s.Erase(t.Context(), player); err == nil {
		t.Fatal("a 500 was taken for an erasure")
	}
	want := []string{
		"GET /internal/chat/subjects/" + player.String() + " Bearer k3y",
		"DELETE /internal/chat/subjects/" + player.String() + " Bearer k3y",
	}
	if !slices.Equal(seen, want) {
		t.Fatalf("requests = %v, want %v", seen, want)
	}
	if _, err := NewHTTPSubject("chat", "", "k", 0, nil).Export(t.Context(), player); !errors.Is(err, ErrNotConfigured) {
		t.Fatalf("no URL: %v, want ErrNotConfigured", err)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }))
	defer bad.Close()
	if _, err := NewHTTPSubject("chat", bad.URL, "k", time.Second, nil).Export(t.Context(), player); err == nil {
		t.Fatal("a proxy's HTML page was taken for an export")
	}
}

func TestStepsPutAuthLastInAnErasure(t *testing.T) {
	e := Steps(store.KindErase)
	if e[len(e)-1] != "auth" || e[len(e)-2] != "session" {
		t.Fatalf("erase order %v: Session's own data and then Auth's account must be last", e)
	}
	if len(Steps(store.KindExport)) != len(e) {
		t.Fatal("export and erase do not ask the same services")
	}
}
