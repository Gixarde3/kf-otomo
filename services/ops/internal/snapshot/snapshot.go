// Package snapshot is the body ops serves at GET /internal/ops/snapshot
// (design/25-ops-gates.md) and the builder that keeps it current.
//
// The body is derived from the rows deterministically (R58): fixed field order, map
// keys sorted, JSONB re-encoded canonically, the exemption list sorted. The same rows
// therefore always produce the same bytes, which is what lets an equal revision mean
// byte-identical policy (R6). Only server_time differs between two responses, and it is
// stamped at marshal time, not stored.
package snapshot

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// SchemaVersion is the body's "schema". It changes only for a change a consumer written
// against the previous version would misread; consumers ignore unknown members (R5).
const SchemaVersion = 1

// Snapshot is the whole body. Field order is the wire order.
type Snapshot struct {
	Schema      int         `json:"schema"`
	Revision    int64       `json:"revision"`
	ServerTime  string      `json:"server_time"`
	Maintenance Maintenance `json:"maintenance"`
	Update      Update      `json:"update"`
}

// Maintenance is the one maintenance record (R56).
type Maintenance struct {
	Revision        int64    `json:"revision"`
	Mode            string   `json:"mode"`
	BlockLogin      bool     `json:"block_login"`
	StartsAt        *string  `json:"starts_at"`
	EndsAt          *string  `json:"ends_at"`
	WarnLeadSeconds int      `json:"warn_lead_seconds"`
	ExemptClasses   []string `json:"exempt_classes"`
	Notice          Notice   `json:"notice"`
	UpdatedBy       string   `json:"updated_by"`
	UpdatedAt       string   `json:"updated_at"`
}

// Notice is the player-facing text of a window: localised maps keyed by BCP-47 tag.
type Notice struct {
	ID      *string         `json:"id"`
	Title   json.RawMessage `json:"title"`
	Message json.RawMessage `json:"message"`
}

// Update holds the cached update gate per channel, and the gates an operator states
// directly. A channel with no cache row is absent, and a consumer treats an absent
// channel exactly like client_update null: no gate (decision G6).
//
// The two members answer different questions and are deliberately not merged here.
// `channels` is what a release says (copied by the reconciler, OG-3); `gates` is what
// an operator typed on the Update gate page (OG-9). An enforcer takes the stricter of
// the two for a platform it is given, which is a decision for the evaluator (OG-5) and
// not for a body that must stay a faithful statement of what is stored.
type Update struct {
	Channels map[string]Channel `json:"channels"`
	// Gates is the operator's policy, always present and ordered by channel then
	// platform, so two equal policies produce equal bytes (R58). An empty list is
	// `[]` rather than null: a consumer iterates it without a nil check.
	Gates []Gate `json:"gates"`
}

// Channel is one channel's cached gate. ClientUpdate is the release's block verbatim,
// or JSON null when the release carries none (R5).
type Channel struct {
	ReleaseID        int64           `json:"release_id"`
	ManifestETag     string          `json:"manifest_etag"`
	SyncedAt         string          `json:"synced_at"`
	MinClientVersion string          `json:"min_client_version"`
	ClientUpdate     json.RawMessage `json:"client_update"`
}

// MaintenanceRow is ops_maintenance as read from Postgres.
type MaintenanceRow struct {
	Revision        int64
	Mode            string
	BlockLogin      bool
	StartsAt        *time.Time
	EndsAt          *time.Time
	WarnLeadSeconds int
	ExemptClasses   []string
	NoticeID        *string
	Title, Message  []byte // jsonb
	UpdatedBy       string
	UpdatedAt       time.Time
}

// ChannelRow is one ops_update_cache row as read from Postgres.
type ChannelRow struct {
	Channel          string
	ReleaseID        int64
	ManifestETag     string
	MinClientVersion string
	ClientUpdate     []byte // jsonb, nil for SQL NULL
	SyncedAt         time.Time
	Revision         int64
}

// Assemble builds the body from the rows. The top-level revision is the greatest of the
// maintenance revision, every cache row's and the update gate document's (decision G5),
// so a write to any of the three domains moves it.
func Assemble(m MaintenanceRow, channels []ChannelRow, gates UpdateGateRow) (Snapshot, error) {
	title, err := canonical(m.Title, "{}")
	if err != nil {
		return Snapshot{}, fmt.Errorf("maintenance title: %w", err)
	}
	message, err := canonical(m.Message, "{}")
	if err != nil {
		return Snapshot{}, fmt.Errorf("maintenance message: %w", err)
	}
	exempt := append([]string{}, m.ExemptClasses...)
	sort.Strings(exempt)

	operatorGates, err := DecodeGates(gates.Gates)
	if err != nil {
		return Snapshot{}, err
	}

	s := Snapshot{
		Schema:   SchemaVersion,
		Revision: m.Revision,
		Maintenance: Maintenance{
			Revision:        m.Revision,
			Mode:            m.Mode,
			BlockLogin:      m.BlockLogin,
			StartsAt:        timePtr(m.StartsAt),
			EndsAt:          timePtr(m.EndsAt),
			WarnLeadSeconds: m.WarnLeadSeconds,
			ExemptClasses:   exempt,
			Notice:          Notice{ID: m.NoticeID, Title: title, Message: message},
			UpdatedBy:       m.UpdatedBy,
			UpdatedAt:       formatTime(m.UpdatedAt),
		},
		Update: Update{Channels: map[string]Channel{}, Gates: operatorGates},
	}
	s.Revision = max(s.Revision, gates.Revision)
	for _, c := range channels {
		cu, err := canonical(c.ClientUpdate, "null")
		if err != nil {
			return Snapshot{}, fmt.Errorf("channel %s client_update: %w", c.Channel, err)
		}
		s.Update.Channels[c.Channel] = Channel{
			ReleaseID:        c.ReleaseID,
			ManifestETag:     c.ManifestETag,
			SyncedAt:         formatTime(c.SyncedAt),
			MinClientVersion: c.MinClientVersion,
			ClientUpdate:     cu,
		}
		s.Revision = max(s.Revision, c.Revision)
	}
	return s, nil
}

// Marshal encodes s with server_time set to now in UTC (R8). Two calls with the same
// snapshot and the same instant return the same bytes.
func Marshal(s Snapshot, now time.Time) ([]byte, error) {
	s.ServerTime = formatTime(now)
	return encode(s)
}

// formatTime is RFC 3339 in UTC to the second, the form every time in the body uses.
func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func timePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := formatTime(*t)
	return &s
}

// canonical re-encodes a JSONB value so that equal values give equal bytes whatever
// order Postgres or a writer produced the keys in. Numbers keep their exact text. An
// empty input (SQL NULL) becomes empty.
func canonical(raw []byte, empty string) (json.RawMessage, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage(empty), nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	out, err := encode(v)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(out), nil
}

// encode is json.Marshal without HTML escaping (the body is not HTML, and a message
// with "&" should read as written) and without the encoder's trailing newline.
func encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
