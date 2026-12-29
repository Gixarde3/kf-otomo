// The operator-authored update gate: the document an operator types, and how it is
// encoded into the column and into the snapshot body (02-ops-gates OG-9).

package snapshot

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// Gate is one operator-authored minimum version for a channel and a platform.
//
// Every value here is data an operator typed. otomo does not know which platforms a
// game has, what a store is, or which number is current, so nothing in this service
// names one: a gate for `android` and a gate for a platform no one has heard of are the
// same record, and the two kinds of decision an operator makes — what the minimum is,
// and whether it refuses or only warns — are `min_version` and `enforce`.
type Gate struct {
	// Channel is one of the deployment's channels (dev, staging, live).
	Channel string `json:"channel"`
	// Platform is the client's own name for itself, lower case: android, ios, windows,
	// a launcher's name. Validated as a slug, never against a list.
	Platform string `json:"platform"`
	// MinVersion is the oldest build this channel accepts, as three dot-separated
	// numbers — the same grammar Config uses for a release's min_client_version.
	MinVersion string `json:"min_version"`
	// StoreURL is where the player is sent to update, or nil for a gate that has
	// nowhere to send them (a launcher that updates itself, or a message-only gate).
	StoreURL *string `json:"store_url"`
	// Message is the player-facing text, keyed by BCP-47 tag. Empty is allowed; a gate
	// that enforces requires at least one locale.
	Message map[string]string `json:"message"`
	// Enforce is the switch. False states a minimum the client is told about and may
	// ignore; true refuses a build below it.
	Enforce bool `json:"enforce"`
}

// UpdateGateRow is ops_update_gate as read from Postgres.
type UpdateGateRow struct {
	Revision  int64
	Gates     []byte // jsonb array
	UpdatedBy string
	UpdatedAt time.Time
}

// DecodeGates reads the column. Invalid JSON is an error rather than an empty list: a
// snapshot that silently forgot every gate would open a gate an operator closed, which
// is the one failure this service must not have. Unknown members are ignored, so a row
// written by a newer version still loads.
func DecodeGates(raw []byte) ([]Gate, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []Gate{}, nil
	}
	var gates []Gate
	if err := json.Unmarshal(raw, &gates); err != nil {
		return nil, fmt.Errorf("update gate: %w", err)
	}
	if gates == nil {
		return []Gate{}, nil
	}
	for i := range gates {
		if gates[i].Message == nil {
			// A nil map encodes as `null`, and a consumer iterating it would have to
			// handle two spellings of "no text". The column's default is `[]`, so the
			// only way to see nil here is a hand-written row.
			gates[i].Message = map[string]string{}
		}
	}
	sortGates(gates)
	return gates, nil
}

// EncodeGates renders the list for the jsonb column and for an audit row.
//
// Sorted, so two equal policies produce equal bytes (R58) and an audit reader can
// compare two images without decoding them. HTML escaping is off for the same reason
// the rest of the body leaves it off: a store URL with `&` in it must read as written.
func EncodeGates(gates []Gate) ([]byte, error) {
	out := make([]Gate, len(gates))
	copy(out, gates)
	for i := range out {
		if out[i].Message == nil {
			out[i].Message = map[string]string{}
		}
	}
	sortGates(out)
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return nil, fmt.Errorf("update gate: %w", err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// sortGates puts the list in the one order every reader sees: channel, then platform.
// Stable, so two gates that tie (which the API refuses) keep the order they arrived in
// rather than swapping on every rebuild.
func sortGates(gates []Gate) {
	sort.SliceStable(gates, func(i, j int) bool {
		if gates[i].Channel != gates[j].Channel {
			return gates[i].Channel < gates[j].Channel
		}
		return gates[i].Platform < gates[j].Platform
	})
}
