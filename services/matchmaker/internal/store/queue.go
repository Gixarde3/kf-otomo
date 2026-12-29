package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
)

// ErrAlreadyMatched is returned when the party's live entry is already matched (R3: the
// API answers 409 already_matched).
var ErrAlreadyMatched = errors.New("the party is already in a match")

// ErrInvalidEntry is wrapped into the error returned for an enqueue request that could
// never be stored: an empty pool, a party size outside 1 to 64, or settings that cannot be
// written as a settings_key.
var ErrInvalidEntry = errors.New("invalid queue entry")

// Entry statuses (§6.2). The first three are live: a party holds at most one entry in them.
const (
	StatusQueued    = "queued"
	StatusClaimed   = "claimed"
	StatusMatched   = "matched"
	StatusCancelled = "cancelled"
	StatusFailed    = "failed"
	StatusEnded     = "ended"
)

// Entry is one row of queue_entry, without the claim and end fields formation and
// placement own.
type Entry struct {
	EntryID     string
	TicketID    string // what the client is told
	PartyID     string
	PoolID      string
	SettingsKey string
	PartySize   int
	Status      string
	EnqueuedAt  time.Time
	// RegionLatency is the party's worst-member latency per region in milliseconds, as it
	// queued (design/43 §3); nil for a party without latency data.
	RegionLatency map[string]int
}

// Lane is the pair only whose entries share a match (§3).
func (e Entry) Lane() Lane { return Lane{PoolID: e.PoolID, SettingsKey: e.SettingsKey} }

// Lane is pool_id plus settings_key.
type Lane struct{ PoolID, SettingsKey string }

// EnqueueRequest is what the API knows about a party when it queues it: the pool it chose
// (R8), the party's lobby settings and its size, snapshotted on the entry. Ids are UUID
// strings, as everywhere pgx meets them in this repository.
type EnqueueRequest struct {
	PartyID   string
	PoolID    string
	Settings  map[string]string
	PartySize int
	// RegionLatency is the party's worst-member latency per region (regions.Worst); nil
	// stores none, and the party plays in the default region.
	RegionLatency map[string]int
}

// SettingsKey canonicalises lobby settings as §3 defines the lane: k=v pairs sorted by key
// and joined by '&', so the same settings in any order give the same lane. A key or value
// that is empty or holds '&' or '=' could make two different settings share a key, so it
// is refused.
func SettingsKey(settings map[string]string) (string, error) {
	pairs := make([]string, 0, len(settings))
	for k, v := range settings {
		if k == "" || v == "" || strings.ContainsAny(k, "&=") || strings.ContainsAny(v, "&=") {
			return "", fmt.Errorf("%w: setting %q=%q cannot be part of a settings_key", ErrInvalidEntry, k, v)
		}
		pairs = append(pairs, k+"="+v)
	}
	slices.Sort(pairs)
	return strings.Join(pairs, "&"), nil
}

// newTicketID mints a client-facing ticket id, q_ plus 16 hex characters. The column is
// UNIQUE, so a collision fails the insert rather than sharing a ticket.
func newTicketID() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "q_" + hex.EncodeToString(b[:]), nil
}

const entryColumns = `entry_id::text, ticket_id, party_id::text, pool_id, settings_key, party_size, status, enqueued_at, COALESCE(region_latency_ms::text, '')`

func scanEntry(row pgx.Row) (Entry, error) {
	var e Entry
	var latency string
	err := row.Scan(&e.EntryID, &e.TicketID, &e.PartyID, &e.PoolID, &e.SettingsKey, &e.PartySize, &e.Status, &e.EnqueuedAt, &latency)
	if err == nil && latency != "" {
		if jerr := json.Unmarshal([]byte(latency), &e.RegionLatency); jerr != nil {
			// A malformed figure is a party without data, not an unreadable queue.
			e.RegionLatency = nil
		}
	}
	return e, err
}

// Enqueue inserts a queued entry for the party and returns it with created true. If the
// party already holds a live entry it writes nothing and returns that entry with created
// false (R2, R3), so a retried request gets the ticket the first one was given, whatever
// the retry carries. A live entry that is already matched is ErrAlreadyMatched.
//
// The insert is one statement against the partial unique index queue_entry_live_party.
// Two concurrent enqueues of one party cannot both insert: the second waits on the
// first's index entry and, once that commits, does nothing and reads the winner's row.
func (d *DB) Enqueue(ctx context.Context, req EnqueueRequest) (Entry, bool, error) {
	if req.PoolID == "" || len(req.PoolID) > 64 {
		return Entry{}, false, fmt.Errorf("%w: pool_id must be 1 to 64 characters", ErrInvalidEntry)
	}
	if req.PartySize < 1 || req.PartySize > 64 {
		return Entry{}, false, fmt.Errorf("%w: party_size must be 1 to 64", ErrInvalidEntry)
	}
	key, err := SettingsKey(req.Settings)
	if err != nil {
		return Entry{}, false, err
	}
	ticket, err := newTicketID()
	if err != nil {
		return Entry{}, false, fmt.Errorf("mint a ticket id: %w", err)
	}
	var latency *string
	if len(req.RegionLatency) > 0 {
		raw, err := json.Marshal(req.RegionLatency)
		if err != nil {
			return Entry{}, false, fmt.Errorf("%w: region latency: %v", ErrInvalidEntry, err)
		}
		s := string(raw)
		latency = &s
	}

	e, err := scanEntry(d.Pool.QueryRow(ctx, `
		INSERT INTO queue_entry (entry_id, ticket_id, party_id, pool_id, settings_key, party_size, status, region_latency_ms)
		VALUES ($1, $2, $3, $4, $5, $6, 'queued', $7::jsonb)
		ON CONFLICT (party_id) WHERE status IN ('queued','claimed','matched') DO NOTHING
		RETURNING `+entryColumns,
		uuid.New().String(), ticket, req.PartyID, req.PoolID, key, req.PartySize, latency))
	if errors.Is(err, pgx.ErrNoRows) {
		existing, err := d.LiveEntry(ctx, req.PartyID)
		if err != nil {
			return Entry{}, false, fmt.Errorf("read the live entry: %w", err)
		}
		if existing.Status == StatusMatched {
			return existing, false, ErrAlreadyMatched
		}
		return existing, false, nil
	}
	if err != nil {
		return Entry{}, false, fmt.Errorf("insert queue entry: %w", err)
	}
	return e, true, nil
}

// LiveEntry returns the party's queued, claimed or matched entry, or an error wrapping
// ErrNotFound when it holds none.
func (d *DB) LiveEntry(ctx context.Context, partyID string) (Entry, error) {
	e, err := scanEntry(d.Pool.QueryRow(ctx, `
		SELECT `+entryColumns+` FROM queue_entry
		WHERE party_id = $1 AND status IN ('queued','claimed','matched')`, partyID))
	if errors.Is(err, pgx.ErrNoRows) {
		return Entry{}, fmt.Errorf("party %s: %w", partyID, ErrNotFound)
	}
	if err != nil {
		return Entry{}, fmt.Errorf("read live entry: %w", err)
	}
	return e, nil
}

// QueuedEntries returns every queued entry in FIFO order within its lane (R13:
// enqueued_at, entry_id as tiebreaker), read through queue_entry_fifo. It is what the
// index is rebuilt from: only queued entries are candidates (§6.3).
func (d *DB) QueuedEntries(ctx context.Context) ([]Entry, error) {
	rows, err := d.Pool.Query(ctx, `
		SELECT `+entryColumns+` FROM queue_entry WHERE status = 'queued'
		ORDER BY pool_id, settings_key, enqueued_at, entry_id`)
	if err != nil {
		return nil, fmt.Errorf("read the queue: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Entry, error) { return scanEntry(row) })
}

// LiveEntryIDs returns the ids of every entry still in the queue: queued, or claimed by a
// formation that may yet return it. They are the members the index keeps (Index.Prune).
func (d *DB) LiveEntryIDs(ctx context.Context) (map[string]struct{}, error) {
	rows, err := d.Pool.Query(ctx, `SELECT entry_id::text FROM queue_entry WHERE status IN ('queued', 'claimed')`)
	if err != nil {
		return nil, fmt.Errorf("read the live entries: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("read the live entries: %w", err)
	}
	live := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		live[id] = struct{}{}
	}
	return live, nil
}
