package snapshot_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func ptr[T any](v T) *T { return &v }

// specRows are the rows behind the example body in 02-ops-gates §6.
func specRows() (snapshot.MaintenanceRow, []snapshot.ChannelRow) {
	m := snapshot.MaintenanceRow{
		Revision: 47, Mode: "hard", BlockLogin: true,
		StartsAt: ptr(at("2026-10-21T09:00:00Z")), EndsAt: ptr(at("2026-10-21T09:30:00Z")),
		WarnLeadSeconds: 600, ExemptClasses: []string{"session.read", "match.result"},
		NoticeID:  ptr("ntc_20261021_db"),
		Title:     []byte(`{"ja": "定期メンテナンス", "default": "Scheduled maintenance"}`),
		Message:   []byte(`{"default": "We are back at 09:30 UTC.", "ja": "09:30 UTC に再開します。"}`),
		UpdatedBy: "ada@studio", UpdatedAt: at("2026-10-21T08:10:04Z"),
	}
	live := snapshot.ChannelRow{
		Channel: "live", ReleaseID: 42, ManifestETag: `"9f2c1b0d"`, MinClientVersion: "1.4.0",
		SyncedAt: at("2026-10-21T09:04:02Z"), Revision: 812,
		ClientUpdate: []byte(`{"latest_version":"1.4.2","min_version":{"default":"1.4.0","windows":"1.4.0","ios":"1.3.9"},
			"launcher":"custom","action":{"type":"url","url":"https://downloads.example.com/game"},
			"message":{"default":"This build is no longer supported. Update to 1.4.0 or newer."},
			"support_url":"https://support.example.com","store_links":{"ios":"https://apps.example.com/app/id0"},"steam_appid":null}`),
	}
	return m, []snapshot.ChannelRow{live}
}

func marshal(t *testing.T, m snapshot.MaintenanceRow, ch []snapshot.ChannelRow, now time.Time) string {
	t.Helper()
	return marshalWith(t, m, ch, snapshot.UpdateGateRow{Gates: []byte(`[]`)}, now)
}

// marshalWith is marshal for a test that also has an update gate document.
func marshalWith(t *testing.T, m snapshot.MaintenanceRow, ch []snapshot.ChannelRow, gates snapshot.UpdateGateRow, now time.Time) string {
	t.Helper()
	s, err := snapshot.Assemble(m, ch, gates)
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	raw, err := snapshot.Marshal(s, now)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	return string(raw)
}

// TestSnapshotBodyMatchesTheSpecShape is 02-ops-gates §6 byte for byte: field order,
// nesting, UTC times, the exemption list sorted, the client_update block verbatim
// (keys sorted), and the top-level revision taken from the channel (G5).
func TestSnapshotBodyMatchesTheSpecShape(t *testing.T) {
	m, ch := specRows()
	got := marshal(t, m, ch, at("2026-10-21T09:04:11Z"))
	want := `{"schema":1,"revision":812,"server_time":"2026-10-21T09:04:11Z",` +
		`"maintenance":{"revision":47,"mode":"hard","block_login":true,` +
		`"starts_at":"2026-10-21T09:00:00Z","ends_at":"2026-10-21T09:30:00Z","warn_lead_seconds":600,` +
		`"exempt_classes":["match.result","session.read"],` +
		`"notice":{"id":"ntc_20261021_db","title":{"default":"Scheduled maintenance","ja":"定期メンテナンス"},` +
		`"message":{"default":"We are back at 09:30 UTC.","ja":"09:30 UTC に再開します。"}},` +
		`"updated_by":"ada@studio","updated_at":"2026-10-21T08:10:04Z"},` +
		`"update":{"channels":{"live":{"release_id":42,"manifest_etag":"\"9f2c1b0d\"","synced_at":"2026-10-21T09:04:02Z",` +
		`"min_client_version":"1.4.0","client_update":{"action":{"type":"url","url":"https://downloads.example.com/game"},` +
		`"latest_version":"1.4.2","launcher":"custom",` +
		`"message":{"default":"This build is no longer supported. Update to 1.4.0 or newer."},` +
		`"min_version":{"default":"1.4.0","ios":"1.3.9","windows":"1.4.0"},"steam_appid":null,` +
		`"store_links":{"ios":"https://apps.example.com/app/id0"},"support_url":"https://support.example.com"}}},` +
		`"gates":[]}}`
	if got != want {
		t.Errorf("body\n got %s\nwant %s", got, want)
	}
}

// TestTheSeededStateSerialisesWithNullsAndEmptyObjects is the body a fresh deployment
// serves: maintenance off, no window, no notice, and no channel cached yet (G6).
func TestTheSeededStateSerialisesWithNullsAndEmptyObjects(t *testing.T) {
	seed := snapshot.MaintenanceRow{Revision: 1, Mode: "off", ExemptClasses: []string{},
		Title: []byte(`{}`), Message: []byte(`{}`), UpdatedBy: "system", UpdatedAt: at("2026-10-25T10:00:00Z")}
	got := marshal(t, seed, nil, at("2026-10-25T10:00:05Z"))
	want := `{"schema":1,"revision":1,"server_time":"2026-10-25T10:00:05Z",` +
		`"maintenance":{"revision":1,"mode":"off","block_login":false,"starts_at":null,"ends_at":null,` +
		`"warn_lead_seconds":0,"exempt_classes":[],"notice":{"id":null,"title":{},"message":{}},` +
		`"updated_by":"system","updated_at":"2026-10-25T10:00:00Z"},"update":{"channels":{},"gates":[]}}`
	if got != want {
		t.Errorf("seed body\n got %s\nwant %s", got, want)
	}
}

// TestClientUpdateIsNullWhenTheReleaseCarriesNoBlock is R5: "no gate", not an object
// with empty fields.
func TestClientUpdateIsNullWhenTheReleaseCarriesNoBlock(t *testing.T) {
	m, ch := specRows()
	ch[0].ClientUpdate = nil
	if got := marshal(t, m, ch, time.Now()); !strings.Contains(got, `"min_client_version":"1.4.0","client_update":null}`) {
		t.Errorf("client_update is not null: %s", got)
	}
}

// TestSameRowsGiveTheSameBytes is R58: key order inside JSONB, the order exemptions were
// stored in and the order channels arrive in change nothing.
func TestSameRowsGiveTheSameBytes(t *testing.T) {
	now := at("2026-10-21T09:04:11Z")
	m, ch := specRows()
	staging := snapshot.ChannelRow{Channel: "staging", ReleaseID: 7, ManifestETag: `"aa"`, MinClientVersion: "1.0.0",
		SyncedAt: at("2026-10-21T09:00:00Z"), Revision: 3}
	first := marshal(t, m, append(ch, staging), now)

	m.Title = []byte(`{"default":"Scheduled maintenance","ja":"定期メンテナンス"}`)
	m.ExemptClasses = []string{"match.result", "session.read"}
	ch[0].ClientUpdate = []byte(`{"steam_appid":null,"support_url":"https://support.example.com",
		"store_links":{"ios":"https://apps.example.com/app/id0"},"message":{"default":"This build is no longer supported. Update to 1.4.0 or newer."},
		"min_version":{"ios":"1.3.9","windows":"1.4.0","default":"1.4.0"},"launcher":"custom",
		"latest_version":"1.4.2","action":{"url":"https://downloads.example.com/game","type":"url"}}`)
	second := marshal(t, m, []snapshot.ChannelRow{staging, ch[0]}, now)
	if first != second {
		t.Errorf("equal rows gave different bytes:\n%s\n%s", first, second)
	}
}

// TestServerTimeIsUTC is R8: whatever zone the process clock is in.
func TestServerTimeIsUTC(t *testing.T) {
	m, ch := specRows()
	tokyo := time.FixedZone("JST", 9*3600)
	got := marshal(t, m, ch, time.Date(2026, 10, 21, 18, 4, 11, 0, tokyo))
	if !strings.Contains(got, `"server_time":"2026-10-21T09:04:11Z"`) {
		t.Errorf("server_time is not UTC: %s", got)
	}
}

// TestRevisionIsTheGreatestOfMaintenanceAndEveryChannel is decision G5. The update gate
// document carries its own revision from the same sequence, so it is part of the same
// comparison: a gate change nobody sees in the revision would be a policy enforcers keep
// serving from cache.
func TestRevisionIsTheGreatestOfMaintenanceAndEveryChannel(t *testing.T) {
	m, ch := specRows()
	for _, tc := range []struct {
		name                     string
		maint, live, other, gate int64
		want                     int64
	}{
		{"a channel is newest", 47, 812, 3, 5, 812},
		{"maintenance is newest", 900, 812, 3, 5, 900},
		{"another channel is newest", 47, 812, 999, 5, 999},
		{"the update gate is newest", 47, 812, 3, 1200, 1200},
	} {
		m.Revision = tc.maint
		ch[0].Revision = tc.live
		other := snapshot.ChannelRow{Channel: "dev", Revision: tc.other, SyncedAt: time.Now()}
		gates := snapshot.UpdateGateRow{Revision: tc.gate, Gates: []byte(`[]`)}
		s, err := snapshot.Assemble(m, []snapshot.ChannelRow{ch[0], other}, gates)
		if err != nil {
			t.Fatal(err)
		}
		if s.Revision != tc.want || s.Maintenance.Revision != tc.maint {
			t.Errorf("%s: revision %d (maintenance %d), want %d", tc.name, s.Revision, s.Maintenance.Revision, tc.want)
		}
	}
}

func TestAMalformedJSONBValueIsAnErrorNotAGuess(t *testing.T) {
	m, ch := specRows()
	ch[0].ClientUpdate = []byte(`{"latest_version":`)
	if _, err := snapshot.Assemble(m, ch, snapshot.UpdateGateRow{Gates: []byte(`[]`)}); err == nil {
		t.Error("a malformed client_update was assembled")
	}

	// The same rule for the gate document: a row that cannot be read must not become
	// "no gates", which would open a gate an operator closed.
	ch[0].ClientUpdate = nil
	if _, err := snapshot.Assemble(m, ch, snapshot.UpdateGateRow{Gates: []byte(`[{"channel":`)}); err == nil {
		t.Error("a malformed update gate document was assembled")
	}
}

// TestGatesAreSortedAndCarryEveryField is the wire shape of the operator's half of the
// update gate (OG-9): one object per channel and platform, ordered so two equal policies
// give equal bytes, and with the optional URL as null rather than an empty string.
func TestGatesAreSortedAndCarryEveryField(t *testing.T) {
	m, ch := specRows()
	gates := snapshot.UpdateGateRow{
		Revision: 61,
		Gates: []byte(`[{"channel":"live","platform":"windows","min_version":"1.4.0","store_url":null,` +
			`"message":{"en":"Please update."},"enforce":true},` +
			`{"channel":"dev","platform":"android","min_version":"1.2.0",` +
			`"store_url":"https://store.example.com/app?id=7&lang=en","message":{},"enforce":false}]`),
	}
	got := marshalWith(t, m, ch, gates, at("2026-10-21T09:04:11Z"))
	want := `"gates":[{"channel":"dev","platform":"android","min_version":"1.2.0",` +
		`"store_url":"https://store.example.com/app?id=7&lang=en","message":{},"enforce":false},` +
		`{"channel":"live","platform":"windows","min_version":"1.4.0","store_url":null,` +
		`"message":{"en":"Please update."},"enforce":true}]`
	if !strings.Contains(got, want) {
		t.Errorf("gates are not the documented shape and order:\n got %s\nwant it to contain %s", got, want)
	}
}

// fakeSource returns a fixed snapshot or an error.
type fakeSource struct {
	snap snapshot.Snapshot
	err  error
}

func (f *fakeSource) ReadSnapshot(context.Context) (snapshot.Snapshot, error) { return f.snap, f.err }

func TestAFailedRebuildKeepsTheLastSnapshotAndItAges(t *testing.T) {
	clock := at("2026-10-25T10:00:00Z")
	src := &fakeSource{snap: snapshot.Snapshot{Schema: 1, Revision: 5}}
	b := snapshot.NewBuilder(src, nil, func() time.Time { return clock })
	if _, ok := b.Current(); ok {
		t.Fatal("a snapshot before the first build")
	}
	if err := b.Rebuild(context.Background()); err != nil {
		t.Fatal(err)
	}

	src.err = errors.New("postgres unreachable")
	clock = clock.Add(90 * time.Second)
	if err := b.Rebuild(context.Background()); err == nil {
		t.Fatal("a failing rebuild reported success")
	}
	cur, ok := b.Current()
	if !ok || cur.Snapshot.Revision != 5 {
		t.Errorf("after a failed rebuild: %v %v, want revision 5 still served", cur.Snapshot.Revision, ok)
	}
	collectors := b.Collectors()
	if got := testutil.ToFloat64(collectors[0]); got != 5 {
		t.Errorf("ops_snapshot_revision = %v, want 5", got)
	}
	if got := testutil.ToFloat64(collectors[1]); got != 90 {
		t.Errorf("ops_snapshot_age_seconds = %v, want 90", got)
	}
}
