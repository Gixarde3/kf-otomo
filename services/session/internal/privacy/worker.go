package privacy

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/store"
)

// The services in the order a request calls them. An erasure ends with Session's own data
// and then Auth's account, so a failure part-way leaves the player able to sign in and see
// the request's state until the rest has gone; an export has no order that matters, and
// starts with the account so a bundle reads from the top down.
var (
	ExportOrder = []string{"auth", "session", "economy", "chat", "matchmaker", "allocator", "patch", "telemetry"}
	EraseOrder  = []string{"chat", "matchmaker", "allocator", "patch", "telemetry", "economy", "session", "auth"}
)

// Steps returns the services a request of kind runs, in order.
func Steps(kind string) []string {
	if kind == store.KindErase {
		return append([]string(nil), EraseOrder...)
	}
	return append([]string(nil), ExportOrder...)
}

// Store is the part of the store the worker uses. *store.DB implements it.
type Store interface {
	ClaimDataRequest(ctx context.Context, now time.Time, lease time.Duration) (*store.DataRequest, error)
	FinishStep(ctx context.Context, id uuid.UUID, service, state string, outcome json.RawMessage, errText string, failAfter int) (string, error)
	PostponeDataRequest(ctx context.Context, id uuid.UUID, next time.Time, errText string) error
	FinishDataRequest(ctx context.Context, id uuid.UUID, state string, bundle []byte, bundleExpires *time.Time, errText string) error
}

// Settings are the worker's timings.
type Settings struct {
	// Interval is how often an idle worker looks for a due request.
	Interval time.Duration
	// Lease is how long a claimed request is held before another copy may take it over.
	// It must outlast one pass over every service.
	Lease time.Duration
	// Backoff is how long a request waits after a step fails before it is tried again.
	Backoff time.Duration
	// FailAfter is how many attempts a step gets before the request is failed and left for
	// staff to retry.
	FailAfter int
	// BundleTTL is how long a finished export can be downloaded.
	BundleTTL time.Duration
}

// DefaultSettings are the defaults SESSION_PRIVACY_* override.
func DefaultSettings() Settings {
	return Settings{Interval: 10 * time.Second, Lease: 10 * time.Minute, Backoff: time.Minute, FailAfter: 10, BundleTTL: 7 * 24 * time.Hour}
}

// Worker runs requests. Several copies may run at once: a request is claimed under a lease,
// so only one of them works it.
type Worker struct {
	store    Store
	subjects map[string]Subject
	set      Settings
	log      *slog.Logger
	now      func() time.Time

	steps *prometheus.CounterVec
}

// NewWorker returns a worker over st calling subjects by service name. A service named in
// a request's steps with no subject here is skipped and recorded as not configured.
func NewWorker(st Store, subjects map[string]Subject, set Settings, log *slog.Logger) *Worker {
	if log == nil {
		log = slog.Default()
	}
	d := DefaultSettings()
	if set.Interval <= 0 {
		set.Interval = d.Interval
	}
	if set.Lease <= 0 {
		set.Lease = d.Lease
	}
	if set.Backoff <= 0 {
		set.Backoff = d.Backoff
	}
	if set.FailAfter <= 0 {
		set.FailAfter = d.FailAfter
	}
	if set.BundleTTL <= 0 {
		set.BundleTTL = d.BundleTTL
	}
	return &Worker{
		store: st, subjects: subjects, set: set, log: log, now: time.Now,
		steps: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "session_data_request_steps_total",
			Help: "Steps of player export and erasure requests, by service, kind and result.",
		}, []string{"service", "kind", "result"}),
	}
}

// Collectors are the worker's metrics.
func (w *Worker) Collectors() []prometheus.Collector { return []prometheus.Collector{w.steps} }

// Run works due requests until ctx ends.
func (w *Worker) Run(ctx context.Context) {
	t := time.NewTicker(w.set.Interval)
	defer t.Stop()
	for {
		// Drain what is due, then wait.
		for {
			worked, err := w.Tick(ctx)
			if err != nil {
				w.log.Warn("data request worker", slog.Any("error", err))
			}
			if !worked || ctx.Err() != nil {
				break
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Tick claims one due request and works it. It reports whether there was one.
func (w *Worker) Tick(ctx context.Context) (bool, error) {
	req, err := w.store.ClaimDataRequest(ctx, w.now(), w.set.Lease)
	if err != nil || req == nil {
		return false, err
	}
	return true, w.work(ctx, req)
}

func (w *Worker) work(ctx context.Context, req *store.DataRequest) error {
	log := w.log.With(slog.String("request_id", req.ID.String()), slog.String("kind", req.Kind))
	sections := map[string]json.RawMessage{}
	var skipped []string
	for _, step := range req.Steps {
		switch step.State {
		case store.StepDone:
			sections[step.Service] = step.Outcome
			continue
		case store.StepSkipped:
			skipped = append(skipped, step.Service)
			continue
		case store.StepFailed:
			// Only a retry clears a failed step; a claim that finds one is a request that
			// failed and was not retried, which ClaimDataRequest does not return.
			return w.store.FinishDataRequest(ctx, req.ID, store.RequestFailed, nil, nil, step.Service+": "+step.LastError)
		}

		subject := w.subjects[step.Service]
		var (
			out  json.RawMessage
			cerr error
		)
		if subject == nil {
			cerr = ErrNotConfigured
		} else if req.Kind == store.KindErase {
			out, cerr = subject.Erase(ctx, req.PlayerID)
		} else {
			out, cerr = subject.Export(ctx, req.PlayerID)
		}

		switch {
		case errors.Is(cerr, ErrNotConfigured):
			note, _ := json.Marshal(map[string]string{"skipped": "not configured on this deployment"})
			if _, err := w.store.FinishStep(ctx, req.ID, step.Service, store.StepSkipped, note, "", w.set.FailAfter); err != nil {
				return err
			}
			w.steps.WithLabelValues(step.Service, req.Kind, "skipped").Inc()
			skipped = append(skipped, step.Service)
		case cerr != nil:
			w.steps.WithLabelValues(step.Service, req.Kind, "error").Inc()
			log.Warn("data request step failed", slog.String("service", step.Service), slog.Any("error", cerr))
			state, err := w.store.FinishStep(ctx, req.ID, step.Service, store.StepFailed, nil, cerr.Error(), w.set.FailAfter)
			if err != nil {
				return err
			}
			if state == store.StepFailed {
				return w.store.FinishDataRequest(ctx, req.ID, store.RequestFailed, nil, nil, step.Service+": "+cerr.Error())
			}
			// Later steps wait: an erasure must not reach Auth while another service still
			// holds the player's data, and an export is only useful whole.
			return w.store.PostponeDataRequest(ctx, req.ID, w.now().Add(w.set.Backoff), step.Service+": "+cerr.Error())
		default:
			if _, err := w.store.FinishStep(ctx, req.ID, step.Service, store.StepDone, out, "", w.set.FailAfter); err != nil {
				return err
			}
			w.steps.WithLabelValues(step.Service, req.Kind, "done").Inc()
			sections[step.Service] = out
		}
	}

	if req.Kind != store.KindExport {
		log.Info("data request finished")
		return w.store.FinishDataRequest(ctx, req.ID, store.RequestDone, nil, nil, "")
	}
	bundle, err := json.Marshal(Bundle{
		SchemaVersion: 1,
		RequestID:     req.ID.String(),
		PlayerID:      req.PlayerID.String(),
		GeneratedAt:   w.now().UTC(),
		Services:      sections,
		NotAsked:      skipped,
	})
	if err != nil {
		return err
	}
	expires := w.now().Add(w.set.BundleTTL)
	log.Info("data export finished", slog.Int("bytes", len(bundle)))
	return w.store.FinishDataRequest(ctx, req.ID, store.RequestDone, bundle, &expires, "")
}

// Bundle is the downloadable export: every service's section under its name.
type Bundle struct {
	SchemaVersion int                        `json:"schema_version"`
	RequestID     string                     `json:"request_id"`
	PlayerID      string                     `json:"player_id"`
	GeneratedAt   time.Time                  `json:"generated_at"`
	Services      map[string]json.RawMessage `json:"services"`
	// NotAsked are the services this deployment does not run or has no key for.
	NotAsked []string `json:"not_asked"`
}
