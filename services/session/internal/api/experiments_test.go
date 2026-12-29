package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/auth"
	"github.com/otomo-live/otomo/services/session/internal/experiment"
	"github.com/otomo-live/otomo/services/session/internal/experiments"
	"github.com/otomo-live/otomo/services/session/internal/store"
)

type fakeExperimentData struct {
	exposures []store.Exposure
	seen      map[string]bool
	hist      store.ExperimentHistory
}

func (f *fakeExperimentData) RecordExposure(_ context.Context, e store.Exposure) (bool, error) {
	if f.seen == nil {
		f.seen = map[string]bool{}
	}
	key := e.Experiment + e.PlayerID.String() + e.At.UTC().Format(time.DateOnly)
	if f.seen[key] {
		return false, nil
	}
	f.seen[key] = true
	f.exposures = append(f.exposures, e)
	return true, nil
}

func (f *fakeExperimentData) EnrolledVariants(_ context.Context, player uuid.UUID) (map[string]string, error) {
	out := map[string]string{}
	for _, e := range f.exposures {
		if _, seen := out[e.Experiment]; !seen && e.PlayerID == player {
			out[e.Experiment] = e.Variant
		}
	}
	return out, nil
}

func (f *fakeExperimentData) ExperimentDays(context.Context, string) (store.ExperimentHistory, error) {
	return f.hist, nil
}

func experimentHandlers(t *testing.T) (*Handlers, *fakeExperimentData) {
	t.Helper()
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := start.Add(36 * time.Hour)
	old := experimentNow
	experimentNow = func() time.Time { return now }
	t.Cleanup(func() { experimentNow = old })
	doc := experiment.Document{Experiments: []experiment.Definition{
		{ID: "everyone", Salt: "everyone-salt", StartsAt: start, EndsAt: start.Add(28 * 24 * time.Hour),
			Variants:                []experiment.Variant{{ID: "control", Weight: 5000}, {ID: "b", Weight: 5000}},
			Metrics:                 []string{"day1_retention"},
			MinimumDetectableEffect: experiment.Effect{Metric: "day1_retention", Baseline: 0.3, Absolute: 0.05}},
		{ID: "nobody", Salt: "nobody-salt-1", StartsAt: start, EndsAt: start.Add(28 * 24 * time.Hour),
			Variants: []experiment.Variant{{ID: "control", Weight: 0}, {ID: "b", Weight: 0}}},
		{ID: "later", Salt: "later-salt-11", StartsAt: start.Add(1000 * time.Hour), EndsAt: start.Add(2000 * time.Hour),
			Variants: []experiment.Variant{{ID: "control", Weight: 5000}, {ID: "b", Weight: 5000}}},
	}}
	data := &fakeExperimentData{}
	return &Handlers{
		Experiments:    experiments.Static{S: &experiments.Snapshot{Doc: doc, ReleaseID: 42}},
		ExperimentData: data,
	}, data
}

func playerCall(h *Handlers, handler func(http.ResponseWriter, *http.Request), method, path string, player uuid.UUID, pathValues map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for k, v := range pathValues {
		req.SetPathValue(k, v)
	}
	req = req.WithContext(auth.WithIdentity(req.Context(), &auth.Identity{Subject: player.String()}))
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func TestAssignmentsAreTheServingExperimentsTheCallerIsIn(t *testing.T) {
	h, _ := experimentHandlers(t)
	player := uuid.NewV7()
	rec := playerCall(h, h.getAssignments, http.MethodGet, PlayerPrefix+"/experiments", player, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	var body assignmentsView
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	want := experiment.Assign(experiment.Definition{Salt: "everyone-salt",
		Variants: []experiment.Variant{{ID: "control", Weight: 5000}, {ID: "b", Weight: 5000}}}, player.String())
	if body.ReleaseID != 42 || len(body.Experiments) != 1 || body.Experiments[0].Experiment != "everyone" || body.Experiments[0].Variant != want {
		t.Errorf("body = %+v, want release 42 and only everyone=%s", body, want)
	}

	// No definitions: an empty list, not null.
	empty := &Handlers{}
	rec = playerCall(empty, empty.getAssignments, http.MethodGet, PlayerPrefix+"/experiments", player, nil)
	if got := rec.Body.String(); got != "{\"release_id\":0,\"experiments\":[]}\n" {
		t.Errorf("no definitions: %s", got)
	}
}

func TestExposureRecordsSessionsVariantOncePerDay(t *testing.T) {
	h, data := experimentHandlers(t)
	player := uuid.NewV7()
	call := func(exp string) *httptest.ResponseRecorder {
		return playerCall(h, h.recordExposure, http.MethodPost, PlayerPrefix+"/experiments/"+exp+"/exposure", player,
			map[string]string{"experiment": exp})
	}
	first := call("everyone")
	if first.Code != http.StatusOK {
		t.Fatalf("status %d: %s", first.Code, first.Body)
	}
	var v exposureView
	_ = json.Unmarshal(first.Body.Bytes(), &v)
	if !v.Recorded || v.Variant == "" {
		t.Errorf("first exposure = %+v, want recorded with Session's variant", v)
	}
	second := call("everyone")
	_ = json.Unmarshal(second.Body.Bytes(), &v)
	if second.Code != http.StatusOK || v.Recorded {
		t.Errorf("second exposure = %d %+v, want 200 and not recorded", second.Code, v)
	}
	if len(data.exposures) != 1 || data.exposures[0].ReleaseID != 42 || data.exposures[0].PlayerID != player {
		t.Errorf("stored %+v", data.exposures)
	}
	for _, exp := range []string{"nobody", "later", "missing"} {
		if rec := call(exp); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status %d, want 404 not_enrolled", exp, rec.Code)
		}
	}
}

func TestStaffExperimentReads(t *testing.T) {
	h, data := experimentHandlers(t)
	day := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	data.hist = store.ExperimentHistory{
		Enrollment: []store.EnrollmentCount{{Variant: "control", Day: day, Enrolled: 100}, {Variant: "b", Day: day, Enrolled: 98}},
		Metrics: []store.MetricAggregate{
			{Variant: "control", Metric: "day1_retention", Day: day, N: 100, Sum: 30, SumSq: 30},
			{Variant: "b", Metric: "day1_retention", Day: day, N: 98, Sum: 35, SumSq: 35},
		},
	}
	staff := uuid.NewV7()
	rec := playerCall(h, h.listExperiments, http.MethodGet, StaffPrefix+"/experiments", staff, nil)
	var list struct {
		Experiments []experimentSummary `json:"experiments"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Experiments) != 3 || list.Experiments[0].Status != "running" || list.Experiments[2].Status != "scheduled" {
		t.Errorf("list = %+v", list)
	}

	rec = playerCall(h, h.experimentResults, http.MethodGet, StaffPrefix+"/experiments/everyone/results", staff, map[string]string{"id": "everyone"})
	if rec.Code != http.StatusOK {
		t.Fatalf("results status %d: %s", rec.Code, rec.Body)
	}
	var res experiments.Results
	_ = json.Unmarshal(rec.Body.Bytes(), &res)
	if res.ComputedThrough != "2026-12-02" || res.SRM == nil || res.SRM.Mismatch || len(res.Metrics) != 1 ||
		res.Metrics[0].Comparisons[0].Variant != "b" || res.Decision != experiments.DecisionKeepRunning {
		t.Errorf("results = %+v", res)
	}
	rec = playerCall(h, h.experimentResults, http.MethodGet, StaffPrefix+"/experiments/missing/results", staff, map[string]string{"id": "missing"})
	if rec.Code != http.StatusNotFound {
		t.Errorf("missing experiment: %d", rec.Code)
	}
}

// TestConditionalExperimentsUseEligibilityAndKeepEnrolledPlayers: an experiment with an
// eligibility expression admits the players it describes (here: signed up today, on windows),
// keeps a player it enrolled once they no longer match, and the economy's internal read serves it
// only to an enrolled player.
func TestConditionalExperimentsUseEligibilityAndKeepEnrolledPlayers(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	now := start.Add(36 * time.Hour)
	old := experimentNow
	experimentNow = func() time.Time { return now }
	t.Cleanup(func() { experimentNow = old })

	def := experiment.Definition{ID: "newcomers", Salt: "newcomers-salt", StartsAt: start, EndsAt: start.Add(28 * 24 * time.Hour),
		Eligibility: "player.days_since_signup < 1 && player.platform == 'windows' && player.channel == 'live'",
		Variants:    []experiment.Variant{{ID: "control", Weight: 5000}, {ID: "b", Weight: 5000}}}
	data := &fakeExperimentData{}
	profiles := newFakeProfiles()
	h := &Handlers{
		Experiments:       experiments.Static{S: &experiments.Snapshot{Doc: experiment.Document{Experiments: []experiment.Definition{def}}}},
		ExperimentData:    data,
		Profiles:          profiles,
		ExperimentChannel: "live",
	}
	fresh, veteran := uuid.NewV7(), uuid.NewV7()
	profiles.profiles[fresh] = store.Profile{PlayerID: fresh, CreatedAt: now.Add(-2 * time.Hour)}
	profiles.profiles[veteran] = store.Profile{PlayerID: veteran, CreatedAt: now.Add(-30 * 24 * time.Hour)}

	get := func(player uuid.UUID, platform string) assignmentsView {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, PlayerPrefix+"/experiments", nil)
		req.Header.Set("X-Otomo-Platform", platform)
		req = req.WithContext(auth.WithIdentity(req.Context(), &auth.Identity{Subject: player.String()}))
		rec := httptest.NewRecorder()
		h.getAssignments(rec, req)
		var body assignmentsView
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return body
	}
	internal := func(player uuid.UUID) assignmentsView {
		req := httptest.NewRequest(http.MethodGet, "/internal/session/players/"+player.String()+"/experiments", nil)
		req.SetPathValue("player_id", player.String())
		rec := httptest.NewRecorder()
		h.PlayerExperiments(rec, req)
		var body assignmentsView
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return body
	}

	if got := get(fresh, "windows"); len(got.Experiments) != 1 || got.Experiments[0].Variant != experiment.Assign(def, fresh.String()) {
		t.Fatalf("an eligible player = %+v, want enrolled in their bucket's variant", got)
	}
	if got := get(fresh, "android"); len(got.Experiments) != 0 {
		t.Errorf("another platform = %+v, want not eligible", got)
	}
	if got := get(veteran, "windows"); len(got.Experiments) != 0 {
		t.Errorf("an old account = %+v, want not eligible", got)
	}
	if got := internal(fresh); len(got.Experiments) != 0 {
		t.Errorf("the economy's read before enrollment = %+v, want nothing", got)
	}

	// The exposure enrolls the player; afterwards they stay in, on any platform, and the economy
	// sees the variant.
	req := httptest.NewRequest(http.MethodPost, PlayerPrefix+"/experiments/newcomers/exposure", nil)
	req.SetPathValue("experiment", "newcomers")
	req.Header.Set("X-Otomo-Platform", "windows")
	req = req.WithContext(auth.WithIdentity(req.Context(), &auth.Identity{Subject: fresh.String()}))
	rec := httptest.NewRecorder()
	h.recordExposure(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("exposure = %d %s", rec.Code, rec.Body)
	}
	want := experiment.Assign(def, fresh.String())
	now = now.Add(5 * 24 * time.Hour)
	if got := get(fresh, "android"); len(got.Experiments) != 1 || got.Experiments[0].Variant != want {
		t.Errorf("an enrolled player days later = %+v, want still in %s", got, want)
	}
	if got := internal(fresh); len(got.Experiments) != 1 || got.Experiments[0].Variant != want {
		t.Errorf("the economy's read after enrollment = %+v, want %s", got, want)
	}
	// A non-eligible player's exposure is refused.
	if rec := playerCall(h, h.recordExposure, http.MethodPost, PlayerPrefix+"/experiments/newcomers/exposure", veteran,
		map[string]string{"experiment": "newcomers"}); rec.Code != http.StatusNotFound {
		t.Errorf("an ineligible exposure = %d, want 404 not_enrolled", rec.Code)
	}
}
