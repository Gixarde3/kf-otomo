package store

import (
	"context"
	"testing"
	"time"

	"uuid"
)

// TestExposureIsOncePerPlayerExperimentAndDay: a second report on the same UTC day writes
// nothing, the next day writes a row, and the enrollment is the first exposure's variant and
// time.
func TestExposureIsOncePerPlayerExperimentAndDay(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	exp := "exp_" + uuid.NewV7().String()[:8]
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(), "delete from experiment_exposure where experiment = $1", exp)
	})
	a, b := uuid.NewV7(), uuid.NewV7()
	day1 := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)

	for i, tt := range []struct {
		e    Exposure
		want bool
	}{
		{Exposure{Experiment: exp, PlayerID: a, Variant: "control", ReleaseID: 3, At: day1}, true},
		{Exposure{Experiment: exp, PlayerID: a, Variant: "control", ReleaseID: 3, At: day1.Add(5 * time.Hour)}, false},
		{Exposure{Experiment: exp, PlayerID: a, Variant: "b", ReleaseID: 4, At: day1.Add(24 * time.Hour)}, true},
		{Exposure{Experiment: exp, PlayerID: b, Variant: "b", ReleaseID: 4, At: day1.Add(30 * time.Hour)}, true},
	} {
		got, err := db.RecordExposure(ctx, tt.e)
		if err != nil {
			t.Fatalf("RecordExposure %d: %v", i, err)
		}
		if got != tt.want {
			t.Errorf("RecordExposure %d recorded = %v, want %v", i, got, tt.want)
		}
	}

	all, err := db.Enrollments(ctx, exp, day1.Add(48*time.Hour), uuid.Nil(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("Enrollments = %+v, want two players", all)
	}
	for _, e := range all {
		switch e.PlayerID {
		case a:
			if e.Variant != "control" || !e.EnrolledAt.Equal(day1) {
				t.Errorf("player a enrolled as %+v, want control at the first exposure", e)
			}
		case b:
			if e.Variant != "b" {
				t.Errorf("player b enrolled as %+v", e)
			}
		}
	}
	// until excludes players first seen later; after pages.
	early, _ := db.Enrollments(ctx, exp, day1.Add(time.Hour), uuid.Nil(), 10)
	if len(early) != 1 || early[0].PlayerID != a {
		t.Errorf("Enrollments before day 2 = %+v, want player a only", early)
	}
	page, _ := db.Enrollments(ctx, exp, day1.Add(48*time.Hour), all[0].PlayerID, 10)
	if len(page) != 1 || page[0].PlayerID != all[1].PlayerID {
		t.Errorf("second page = %+v, want the other player", page)
	}
}

func TestExperimentDaysRoundTrip(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	exp := "exp_" + uuid.NewV7().String()[:8]
	t.Cleanup(func() {
		_, _ = db.Pool.Exec(cleanupCtx(), "delete from experiment_metric_daily where experiment = $1", exp)
		_, _ = db.Pool.Exec(cleanupCtx(), "delete from experiment_enrollment_daily where experiment = $1", exp)
	})
	d1 := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)
	save := func(day time.Time, n int64) {
		t.Helper()
		err := db.SaveExperimentDay(ctx, exp, day,
			[]EnrollmentCount{{Variant: "control", Enrolled: n}, {Variant: "b", Enrolled: n + 1}},
			[]MetricAggregate{{Variant: "control", Metric: "day1_retention", N: n, Sum: 3, SumSq: 3}})
		if err != nil {
			t.Fatal(err)
		}
	}
	save(d1, 10)
	save(d1, 12) // a second run of the same day replaces it
	save(d1.Add(24*time.Hour), 20)

	h, err := db.ExperimentDays(ctx, exp)
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Enrollment) != 4 || len(h.Metrics) != 2 {
		t.Fatalf("history = %+v, want two days of two variants and one metric row a day", h)
	}
	if h.Metrics[0].N != 12 || !h.Metrics[0].Day.Equal(d1) || h.Metrics[1].N != 20 {
		t.Errorf("metrics = %+v, want the replaced first day then the second", h.Metrics)
	}
}

func TestExperimentJobLockIsExclusive(t *testing.T) {
	db := testDB(t)
	ctx := t.Context()
	ran, err := db.TryExperimentJob(ctx, func(ctx context.Context) error {
		inner, err := db.TryExperimentJob(ctx, func(context.Context) error {
			t.Error("the job ran twice at once")
			return nil
		})
		if err != nil || inner {
			t.Errorf("inner TryExperimentJob = %v, %v; want skipped", inner, err)
		}
		return nil
	})
	if err != nil || !ran {
		t.Fatalf("TryExperimentJob = %v, %v", ran, err)
	}
}
