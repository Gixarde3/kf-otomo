package gatepolicy

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
)

// SchemaVersion is the snapshot body this module reads (§6).
const SchemaVersion = 1

// Snapshot is the body of GET /internal/ops/snapshot as an enforcer reads it. Unknown
// members are ignored (R5).
type Snapshot struct {
	Schema      int         `json:"schema"`
	Revision    int64       `json:"revision"`
	ServerTime  time.Time   `json:"server_time"`
	Maintenance Maintenance `json:"maintenance"`
	Update      Update      `json:"update"`
}

// Update is the cached update gate per channel, and the gates an operator states
// directly. A channel with no entry has no gate.
type Update struct {
	Channels map[string]Channel `json:"channels"`
	Gates    []OperatorGate     `json:"gates"`
}

// Channel is one channel's gate as its release states it. ClientUpdate is nil when the
// release carries no block, and then MinClientVersion gates the default platform (R11).
type Channel struct {
	ReleaseID        int64                    `json:"release_id"`
	MinClientVersion string                   `json:"min_client_version"`
	ClientUpdate     *clientgate.ClientUpdate `json:"client_update"`
}

// OperatorGate is one minimum an operator typed for a channel and a platform (OG-9).
type OperatorGate struct {
	Channel    string            `json:"channel"`
	Platform   string            `json:"platform"`
	MinVersion string            `json:"min_version"`
	StoreURL   *string           `json:"store_url"`
	Message    map[string]string `json:"message"`
	Enforce    bool              `json:"enforce"`
}

// ParseSnapshot reads a snapshot body. A body that does not parse, or that is not a
// schema this module knows, is an error: the caller keeps what it holds and nothing is
// partially applied (§15).
func ParseSnapshot(raw []byte) (Snapshot, error) {
	var s Snapshot
	if err := json.Unmarshal(raw, &s); err != nil {
		return Snapshot{}, err
	}
	if s.Schema != SchemaVersion {
		return Snapshot{}, fmt.Errorf("snapshot schema %d is not %d", s.Schema, SchemaVersion)
	}
	if s.Revision < 1 {
		return Snapshot{}, errors.New("snapshot has no revision")
	}
	return s, nil
}
