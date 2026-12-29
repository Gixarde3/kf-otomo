package curation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Browse limits. The browse routes exist so an operator can see what tags and meta keys a
// deployment's recordings actually carry; they are bounded reads, not an export.
const (
	DefaultBrowseLimit = 50
	MaxBrowseLimit     = 200
	DefaultKeySample   = 500
	MaxKeySample       = 2000
	maxKeyRows         = 100

	excerptKeys   = 12
	excerptString = 80
)

// ErrInvalidRule wraps the field errors of a rule that failed validation.
type ErrInvalidRule struct{ Errors []FieldError }

func (e *ErrInvalidRule) Error() string {
	parts := make([]string, len(e.Errors))
	for i, fe := range e.Errors {
		parts[i] = fe.String()
	}
	return "invalid rule: " + strings.Join(parts, "; ")
}

// Row is one recording as the staff API shows it: enough to recognise it and to see the
// values a rule would test, not its bytes.
type Row struct {
	RecordingID string         `json:"recording_id"`
	CreatedAt   time.Time      `json:"created_at"`
	Tags        []string       `json:"tags"`
	Meta        map[string]any `json:"meta"`
}

// Preview evaluates one rule body now, stores nothing and returns the ordered rows. The
// rule is validated exactly as a published one is; `enabled` is irrelevant to a preview and
// is not required to be true.
func (s *Service) Preview(ctx context.Context, body []byte) ([]Row, error) {
	_, c, errs := ParseRule(body, "")
	if len(errs) > 0 {
		return nil, &ErrInvalidRule{Errors: errs}
	}
	matches, err := s.Store.Evaluate(ctx, c, s.now())
	if err != nil {
		return nil, err
	}
	paths := rulePaths(c)
	rows := make([]Row, len(matches))
	for i, m := range matches {
		rows[i] = toRow(m, paths)
	}
	return rows, nil
}

// rulePaths are the meta paths a rule reads, so an excerpt can show the values that decided
// a recording's place even when they are nested.
func rulePaths(c *Compiled) []string {
	var paths []string
	seen := map[string]bool{}
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	for _, f := range c.Filters {
		if f.Meta != nil {
			add(f.Meta.Path)
		}
	}
	if c.Order != nil {
		add(c.Order.Meta)
	}
	return paths
}

func toRow(m Match, paths []string) Row {
	return Row{RecordingID: m.ID, CreatedAt: m.CreatedAt, Tags: m.Tags, Meta: Excerpt(m.Meta, paths)}
}

// Excerpt reduces a meta object to something a list can show: its top-level scalar members
// (at most 12, in key order, long strings cut short) plus the value at each of paths
// under its dotted spelling when it is a scalar there. Objects and arrays are not shown
// whole: meta may be 64 KiB and a table row is not the place for it.
func Excerpt(meta json.RawMessage, paths []string) map[string]any {
	out := map[string]any{}
	if len(meta) == 0 {
		return out
	}
	var obj map[string]any
	dec := json.NewDecoder(strings.NewReader(string(meta)))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil {
		return out
	}

	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if len(out) >= excerptKeys {
			break
		}
		if v, ok := scalar(obj[k]); ok {
			out[k] = v
		}
	}
	for _, p := range paths {
		var cur any = obj
		for _, seg := range pathElems(p) {
			m, ok := cur.(map[string]any)
			if !ok {
				cur = nil
				break
			}
			cur = m[seg]
		}
		if v, ok := scalar(cur); ok {
			out[p] = v
		}
	}
	return out
}

func scalar(v any) (any, bool) {
	switch x := v.(type) {
	case string:
		if utf8.RuneCountInString(x) > excerptString {
			r := []rune(x)
			return string(r[:excerptString]) + "…", true
		}
		return x, true
	case json.Number, bool:
		return x, true
	default:
		return nil, false
	}
}

// Recent returns the newest recordings, optionally only those carrying tag, for the staff
// browse route.
func (s *Service) Recent(ctx context.Context, tag string, limit int) ([]Row, error) {
	if limit < 1 || limit > MaxBrowseLimit {
		return nil, errors.New("limit must be between 1 and 200")
	}
	rows, err := s.Store.pool.Query(ctx, `
		SELECT r.recording_id, r.created_at, r.tags, r.meta
		  FROM recording r
		 WHERE $1::text = '' OR r.tags @> ARRAY[$1]::text[]
		 ORDER BY r.created_at DESC, r.recording_id
		 LIMIT $2`, tag, limit)
	if err != nil {
		return nil, fmt.Errorf("curation: browse: %w", err)
	}
	defer rows.Close()
	out := []Row{}
	for rows.Next() {
		var (
			m    Match
			meta []byte
		)
		if err := rows.Scan(&m.ID, &m.CreatedAt, &m.Tags, &meta); err != nil {
			return nil, fmt.Errorf("curation: browse scan: %w", err)
		}
		m.Meta = meta
		if m.Tags == nil {
			m.Tags = []string{}
		}
		out = append(out, toRow(m, nil))
	}
	return out, rows.Err()
}

// Counted is one suggestion with how many sampled recordings carry it.
type Counted struct {
	Value string `json:"value"`
	Count int    `json:"count"`
}

// MetaKey is a top-level meta key with the JSON types it was seen holding.
type MetaKey struct {
	Value string   `json:"value"`
	Count int      `json:"count"`
	Types []string `json:"types"`
}

// Keys is the body of GET /api/admin/patch/recordings/keys.
type Keys struct {
	// Sampled is how many of the newest recordings were looked at.
	Sampled     int       `json:"sampled"`
	TagPrefixes []Counted `json:"tag_prefixes"`
	Tags        []Counted `json:"tags"`
	MetaKeys    []MetaKey `json:"meta_keys"`
}

// Keys summarises the vocabulary of the newest `last` recordings: the tag prefixes (the
// part of a tag up to and including its first ':'), the most common whole tags, and the
// top-level meta keys with the JSON types seen under each. It is what the rule editor
// offers as suggestions; nothing in it is a list of allowed values.
func (s *Service) Keys(ctx context.Context, last int) (Keys, error) {
	if last < 1 || last > MaxKeySample {
		return Keys{}, fmt.Errorf("last must be between 1 and %d", MaxKeySample)
	}
	out := Keys{TagPrefixes: []Counted{}, Tags: []Counted{}, MetaKeys: []MetaKey{}}

	const recent = `WITH recent AS (
		SELECT recording_id, tags, meta FROM recording ORDER BY created_at DESC, recording_id LIMIT $1)`

	if err := s.Store.pool.QueryRow(ctx, recent+` SELECT count(*) FROM recent`, last).Scan(&out.Sampled); err != nil {
		return Keys{}, fmt.Errorf("curation: keys: %w", err)
	}

	counted := func(sql string) ([]Counted, error) {
		rows, err := s.Store.pool.Query(ctx, recent+sql, last, maxKeyRows)
		if err != nil {
			return nil, fmt.Errorf("curation: keys: %w", err)
		}
		defer rows.Close()
		list := []Counted{}
		for rows.Next() {
			var c Counted
			if err := rows.Scan(&c.Value, &c.Count); err != nil {
				return nil, fmt.Errorf("curation: keys scan: %w", err)
			}
			list = append(list, c)
		}
		return list, rows.Err()
	}

	var err error
	if out.TagPrefixes, err = counted(`
		SELECT left(t, position(':' in t)) AS value, count(DISTINCT recording_id)::int AS n
		  FROM recent, unnest(tags) AS t
		 WHERE position(':' in t) > 0
		 GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT $2`); err != nil {
		return Keys{}, err
	}
	if out.Tags, err = counted(`
		SELECT t AS value, count(*)::int AS n
		  FROM recent, unnest(tags) AS t
		 GROUP BY 1 ORDER BY 2 DESC, 1 LIMIT $2`); err != nil {
		return Keys{}, err
	}

	rows, err := s.Store.pool.Query(ctx, recent+`
		SELECT k, count(*)::int, array_agg(DISTINCT jsonb_typeof(v) ORDER BY jsonb_typeof(v))
		  FROM recent, jsonb_each(meta) AS e(k, v)
		 GROUP BY k ORDER BY 2 DESC, 1 LIMIT $2`, last, maxKeyRows)
	if err != nil {
		return Keys{}, fmt.Errorf("curation: keys: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var k MetaKey
		if err := rows.Scan(&k.Value, &k.Count, &k.Types); err != nil {
			return Keys{}, fmt.Errorf("curation: keys scan: %w", err)
		}
		out.MetaKeys = append(out.MetaKeys, k)
	}
	return out, rows.Err()
}
