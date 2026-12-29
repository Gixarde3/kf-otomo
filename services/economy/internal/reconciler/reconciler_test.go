package reconciler_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/metrics"
	"github.com/otomo-live/otomo/services/economy/internal/reconciler"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

type fakeSource struct {
	report store.Report
	err    error
}

func (f *fakeSource) ReconcileReport(context.Context) (store.Report, error) { return f.report, f.err }

func job(t *testing.T, src reconciler.Source) (*reconciler.Job, *prometheus.Registry) {
	t.Helper()
	m := metrics.New()
	reg := prometheus.NewRegistry()
	reg.MustRegister(m.Collectors()...)
	return &reconciler.Job{Source: src, Recorder: m, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, reg
}

// value reads one sample from the registry; result selects a series of the run counter.
func value(t *testing.T, reg *prometheus.Registry, name, result string) float64 {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			if result != "" && !hasLabel(m, "result", result) {
				continue
			}
			if f.GetType() == dto.MetricType_COUNTER {
				return m.GetCounter().GetValue()
			}
			return m.GetGauge().GetValue()
		}
	}
	t.Fatalf("metric %s{result=%q} not exported", name, result)
	return 0
}

func hasLabel(m *dto.Metric, k, v string) bool {
	for _, l := range m.GetLabel() {
		if l.GetName() == k && l.GetValue() == v {
			return true
		}
	}
	return false
}

func TestCleanPassPublishesZeroDriftAndTheNumberChecked(t *testing.T) {
	j, reg := job(t, &fakeSource{report: store.Report{Checked: 42}})
	// The failure counter exists at zero before any pass, so an alert reads a real series.
	if got := value(t, reg, "economy_reconcile_runs_total", "failed"); got != 0 {
		t.Fatalf("failed before any pass = %v", got)
	}
	if _, err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := value(t, reg, "economy_ledger_imbalance", ""); got != 0 {
		t.Errorf("imbalance = %v, want 0", got)
	}
	if got := value(t, reg, "economy_reconcile_accounts_checked", ""); got != 42 {
		t.Errorf("accounts checked = %v, want 42", got)
	}
	if got := value(t, reg, "economy_reconcile_runs_total", "ok"); got != 1 {
		t.Errorf("ok runs = %v, want 1", got)
	}
	if value(t, reg, "economy_reconcile_last_success_timestamp_seconds", "") == 0 ||
		value(t, reg, "economy_reconcile_last_run_timestamp_seconds", "") == 0 {
		t.Error("timestamps were not set by a completed pass")
	}
}

func TestDriftIsCountedAndPublished(t *testing.T) {
	src := &fakeSource{report: store.Report{Checked: 10, Imbalances: []store.Imbalance{
		{AccountID: uuid.New(), OwnerKind: "player", Currency: "coin", Cached: 5, Entries: 4, Reason: "x"},
		{AccountID: uuid.New(), OwnerKind: "player", Currency: "coin", Cached: 1, Entries: 4, Reason: "x"},
	}}}
	j, reg := job(t, src)
	if _, err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := value(t, reg, "economy_ledger_imbalance", ""); got != 2 {
		t.Errorf("imbalance = %v, want 2", got)
	}
	if got := value(t, reg, "economy_reconcile_runs_total", "drift"); got != 1 {
		t.Errorf("drift runs = %v, want 1", got)
	}
}

// A failed pass is a failure, not a clean bill: it counts, advances only the last-run time, and
// leaves a standing drift reading where it was.
func TestFailureIsCountedAndDoesNotClearDrift(t *testing.T) {
	src := &fakeSource{report: store.Report{Checked: 3, Imbalances: []store.Imbalance{
		{AccountID: uuid.New(), OwnerKind: "player", Currency: "coin"},
	}}}
	now := time.Unix(1000, 0)
	j, reg := job(t, src)
	j.Now = func() time.Time { return now }
	if _, err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = time.Unix(2000, 0)
	src.err = errors.New("connection refused")
	if _, err := j.RunOnce(context.Background()); err == nil {
		t.Fatal("RunOnce hid the error")
	}
	if got := value(t, reg, "economy_reconcile_runs_total", "failed"); got != 1 {
		t.Errorf("failed runs = %v, want 1", got)
	}
	if got := value(t, reg, "economy_ledger_imbalance", ""); got != 1 {
		t.Errorf("imbalance = %v after a failed pass, want the earlier 1 kept", got)
	}
	last := value(t, reg, "economy_reconcile_last_run_timestamp_seconds", "")
	ok := value(t, reg, "economy_reconcile_last_success_timestamp_seconds", "")
	if last != 2000 || ok != 1000 {
		t.Errorf("last run %v / last success %v, want 2000 / 1000 (the alert is last_run > last_success)", last, ok)
	}
}

func TestShutdownIsNotAFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	j, reg := job(t, &fakeSource{err: context.Canceled})
	_, _ = j.RunOnce(ctx)
	if got := value(t, reg, "economy_reconcile_runs_total", "failed"); got != 0 {
		t.Errorf("a cancelled pass counted %v failures", got)
	}
}
