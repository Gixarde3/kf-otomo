package curated

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/patch/internal/manifest"
)

// These tests need no database: the document is parsed and the loader is driven through the
// one-row-at-a-time querier it depends on.

// canonicalSHA is the digest Config stores for a published version: SHA-256 over the
// canonical bytes of the document.
func canonicalSHA(t *testing.T, body string) string {
	t.Helper()

	canonical, err := manifest.Canonical([]byte(body))
	if err != nil {
		t.Fatalf("Canonical(%s): %v", body, err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:])
}

func TestParseAcceptsAPublishedDocument(t *testing.T) {
	doc, err := Parse([]byte(`{"featured":["match-1","match-2"],"staff.picks":[]}`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if want := []string{"match-1", "match-2"}; !reflect.DeepEqual(doc["featured"], want) {
		t.Errorf("featured = %v, want %v", doc["featured"], want)
	}
	if got, ok := doc["staff.picks"]; !ok || len(got) != 0 {
		t.Errorf("staff.picks = %v (present %v), want an empty list", got, ok)
	}
}

func TestParseRefusesWhatIsNotAPublishedDocument(t *testing.T) {
	tooManyTags := make([]string, 0, MaxEntries+1)
	for i := 0; i <= MaxEntries; i++ {
		tooManyTags = append(tooManyTags, fmt.Sprintf(`"r-%d"`, i))
	}
	tooManyLists := make([]string, 0, MaxLists+1)
	for i := 0; i <= MaxLists; i++ {
		tooManyLists = append(tooManyLists, fmt.Sprintf(`"list-%d":[]`, i))
	}

	tests := map[string]string{
		"empty":              ``,
		"not an object":      `["featured"]`,
		"a non-array list":   `{"featured":"match-1"}`,
		"an uppercase name":  `{"Featured":["match-1"]}`,
		"an id with a slash": `{"featured":["match/1"]}`,
		"an empty id":        `{"featured":[""]}`,
		"a repeated id":      `{"featured":["match-1","match-1"]}`,
		"too many entries":   `{"featured":[` + strings.Join(tooManyTags, ",") + `]}`,
		"too many lists":     `{` + strings.Join(tooManyLists, ",") + `}`,
	}

	for name, body := range tests {
		if _, err := Parse([]byte(body)); !errors.Is(err, ErrInvalidDocument) {
			t.Errorf("%s: Parse(%s) = %v, want ErrInvalidDocument", name, body, err)
		}
	}

	if _, err := Parse(make([]byte, MaxDocumentBytes+1)); !errors.Is(err, ErrInvalidDocument) {
		t.Error("a document over the size cap was accepted")
	}
}

// TestHolderListIsACopy: a reader cannot mutate the publication for everybody else, and a
// list that was never published reports false rather than an empty list.
func TestHolderListIsACopy(t *testing.T) {
	h := NewHolder()
	if _, ok := h.List("featured"); ok {
		t.Error("an unpublished holder reported a list")
	}

	h.Publish(Document{"featured": {"match-1"}})
	got, ok := h.List("featured")
	if !ok || !reflect.DeepEqual(got, []string{"match-1"}) {
		t.Fatalf("List = %v (present %v), want [match-1]", got, ok)
	}
	got[0] = "tampered"
	if again, _ := h.List("featured"); again[0] != "match-1" {
		t.Errorf("a caller mutated the published document: %v", again)
	}

	if _, ok := h.List("staff.picks"); ok {
		t.Error("a list the document does not name was reported present")
	}

	// A nil holder is the "recordings wired without the loader" case, and answering "no such
	// list" is what keeps it a 404 instead of a nil dereference.
	var none *Holder
	if _, ok := none.List("featured"); ok {
		t.Error("a nil holder reported a list")
	}
}

// stubRow answers one QueryRow scan with a blob and/or a string, which is the shape both
// loader queries read.
type stubRow struct {
	blob []byte
	text string
	err  error
}

func (r stubRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	for _, d := range dest {
		switch p := d.(type) {
		case *[]byte:
			*p = r.blob
		case *string:
			*p = r.text
		default:
			return fmt.Errorf("stubRow: cannot scan into %T", d)
		}
	}
	return nil
}

// stubQuerier returns its rows in order, one per QueryRow call.
type stubQuerier struct {
	rows  []stubRow
	calls int
}

func (s *stubQuerier) QueryRow(context.Context, string, ...any) pgx.Row {
	if s.calls >= len(s.rows) {
		return stubRow{err: errors.New("unexpected query")}
	}
	row := s.rows[s.calls]
	s.calls++
	return row
}

// pinRow is the release's config entry for the namespace, as the loader reads it.
func pinRow(version int, sha string) stubRow {
	return stubRow{blob: []byte(fmt.Sprintf(`{"version":%d,"sha256":%q}`, version, sha))}
}

func TestLoaderPublishesThePinnedVersion(t *testing.T) {
	body := `{"featured":["match-1","match-2"]}`
	sha := canonicalSHA(t, body)

	h := NewHolder()
	l := &Loader{
		DB:     &stubQuerier{rows: []stubRow{pinRow(3, sha), {blob: []byte(body), text: sha}}},
		Holder: h,
	}
	if err := l.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}

	got, ok := h.List("featured")
	if !ok || !reflect.DeepEqual(got, []string{"match-1", "match-2"}) {
		t.Errorf("published list = %v (present %v), want the pinned order", got, ok)
	}
}

// TestLoaderPublishesNoListsWhenTheReleaseCarriesNone: a release published before the
// namespace existed pins null, which is "no lists" rather than an error or a stale order.
func TestLoaderPublishesNoListsWhenTheReleaseCarriesNone(t *testing.T) {
	h := NewHolder()
	h.Publish(Document{"featured": {"match-1"}})

	l := &Loader{DB: &stubQuerier{rows: []stubRow{{blob: []byte("null")}}}, Holder: h}
	if err := l.Load(context.Background()); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := h.List("featured"); ok {
		t.Error("a release with no namespace left the previous lists published")
	}
}

// TestLoaderKeepsTheLastGoodDocument: a refused reload changes nothing. A hash mismatch, an
// unparseable document and a missing version all leave the previous publication in place.
func TestLoaderKeepsTheLastGoodDocument(t *testing.T) {
	good := `{"featured":["match-1"]}`
	goodSHA := canonicalSHA(t, good)

	tests := map[string]*stubQuerier{
		"hash mismatch": {rows: []stubRow{
			pinRow(2, canonicalSHA(t, `{"featured":["match-9"]}`)),
			{blob: []byte(good), text: canonicalSHA(t, `{"featured":["match-9"]}`)},
		}},
		"unparseable": {rows: []stubRow{
			pinRow(2, canonicalSHA(t, `{"featured":"not-an-array"}`)),
			{blob: []byte(`{"featured":"not-an-array"}`), text: canonicalSHA(t, `{"featured":"not-an-array"}`)},
		}},
		"version missing": {rows: []stubRow{
			pinRow(2, goodSHA),
			{err: pgx.ErrNoRows},
		}},
		"no channel head": {rows: []stubRow{
			{err: pgx.ErrNoRows},
		}},
	}

	for name, db := range tests {
		h := NewHolder()
		h.Publish(Document{"featured": {"match-1"}})
		l := &Loader{DB: db, Holder: h}

		if err := l.Load(context.Background()); err == nil {
			t.Errorf("%s: Load succeeded, want a refusal", name)
			continue
		}
		if got, ok := h.List("featured"); !ok || !reflect.DeepEqual(got, []string{"match-1"}) {
			t.Errorf("%s: the previous publication was replaced with %v (present %v)", name, got, ok)
		}
	}
}
