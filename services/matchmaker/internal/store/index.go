package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/valkey-io/valkey-go"
)

// DefaultIndexPrefix is where the deployed service keeps its lanes (§6.3):
// mm:queue:{pool_id}:{settings_key}, and the wakeup channel mm:wake:{pool_id}:{settings_key}.
// Tests pass their own prefix so they never touch each other's keys.
const DefaultIndexPrefix = "mm:"

// rebuildSuffix names the scratch key a lane is rebuilt into before it replaces the live
// one, so a reader never sees a half-built lane. Each Index adds an id of its own after it
// ({lane}:rebuild:{id}): two copies booting together used to share one scratch key, so one
// could clear or rename the other's and fail its own RENAME (design/38-replica-audit.md).
const rebuildSuffix = ":rebuild"

// scratchTTL bounds a scratch key a copy killed mid-rebuild leaves behind. The rename
// clears it (renameScript), so a live lane never inherits it.
const scratchTTL = 10 * time.Minute

// renameScript moves a built scratch lane over the live one and drops the scratch key's
// expiry from it, atomically, so a crash between the two cannot leave a live lane that
// expires.
var renameScript = valkey.NewLuaScript(`redis.call('RENAME', KEYS[1], KEYS[2])
redis.call('PERSIST', KEYS[2])
return 1`)

// Index is the queue's ordering index in Valkey (§6.3): one sorted set per lane, member
// entry_id, score enqueued_at in unix milliseconds. It only proposes candidates; Postgres
// stays the truth, formation re-reads every candidate inside its claim transaction, and the
// index can be flushed at any time because Rebuild puts it back.
type Index struct {
	vk        valkey.Client
	prefix    string
	scratchID string // this Index's own scratch keys, apart from every other copy's
}

// NewIndex returns an index writing under prefix (DefaultIndexPrefix in deployment).
func NewIndex(vk valkey.Client, prefix string) *Index {
	var b [8]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read does not fail
	return &Index{vk: vk, prefix: prefix, scratchID: hex.EncodeToString(b[:])}
}

// isScratch reports whether k is a rebuild's scratch key, this copy's or another's (and
// the previous release's {lane}:rebuild, which had no id), so no copy's stale-lane sweep
// deletes a lane another copy is still building.
func isScratch(k string) bool {
	return strings.HasSuffix(k, rebuildSuffix) || strings.Contains(k, rebuildSuffix+":")
}

func (x *Index) queuePrefix() string { return x.prefix + "queue:" }

// QueueKey is the lane's sorted set.
func (x *Index) QueueKey(l Lane) string { return x.queuePrefix() + l.PoolID + ":" + l.SettingsKey }

// WakeChannel is the lane's wakeup channel: enqueue pokes the lane worker instead of
// waiting for its next tick.
func (x *Index) WakeChannel(l Lane) string {
	return x.prefix + "wake:" + l.PoolID + ":" + l.SettingsKey
}

// WakePattern is every lane's wake channel, which is what a lane worker subscribes to.
// It is a pattern rather than one subscription per lane because lanes come and go: a lane
// built from settings a player chose a second ago is the normal case, and a worker cannot
// be told every lane in advance.
func (x *Index) WakePattern() string { return x.prefix + "wake:*" }

// WatchWakes calls onWake with the entry id of every enqueue published on any lane's wake
// channel, until ctx is cancelled.
//
// The message is the entry id (Add), not the lane, because the lane is the channel name
// and that name cannot be split back into its two halves: pool_id and settings_key are
// joined by ':' and either may contain one. A worker resolves the id to its lane through
// Postgres instead, which is also the rule the index lives under — it proposes, and
// Postgres answers.
func (x *Index) WatchWakes(ctx context.Context, onWake func(entryID string) error) error {
	err := x.vk.Receive(ctx, x.vk.B().Psubscribe().Pattern(x.WakePattern()).Build(), func(msg valkey.PubSubMessage) {
		// onWake never blocks: it hands the id to a buffered channel that drops what it
		// cannot take, because the interval sweep is the worker's correctness.
		_ = onWake(msg.Message)
	})
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("subscribe to %s: %w", x.WakePattern(), err)
	}
	return nil
}

func score(e Entry) float64 { return float64(e.EnqueuedAt.UnixMilli()) }

// Add puts the entry at its place in its lane and pokes the lane. Adding it again changes
// nothing.
func (x *Index) Add(ctx context.Context, e Entry) error {
	l := e.Lane()
	for _, resp := range x.vk.DoMulti(ctx,
		x.vk.B().Zadd().Key(x.QueueKey(l)).ScoreMember().ScoreMember(score(e), e.EntryID).Build(),
		x.vk.B().Publish().Channel(x.WakeChannel(l)).Message(e.EntryID).Build(),
	) {
		if err := resp.Error(); err != nil {
			return fmt.Errorf("index entry %s in lane %s: %w", e.EntryID, x.QueueKey(l), err)
		}
	}
	return nil
}

// Order returns the lane's entry ids, oldest first.
func (x *Index) Order(ctx context.Context, l Lane) ([]string, error) {
	ids, err := x.vk.Do(ctx, x.vk.B().Zrange().Key(x.QueueKey(l)).Min("0").Max("-1").Build()).AsStrSlice()
	if err != nil {
		return nil, fmt.Errorf("read lane %s from the index: %w", x.QueueKey(l), err)
	}
	return ids, nil
}

// Rebuild replaces the whole index with entries (QueuedEntries): each lane is built into a
// scratch key and renamed over the live one, and any lane key with no queued entry left is
// deleted.
func (x *Index) Rebuild(ctx context.Context, entries []Entry) error {
	lanes := map[string][]Entry{}
	for _, e := range entries {
		key := x.QueueKey(e.Lane())
		lanes[key] = append(lanes[key], e)
	}
	for key, list := range lanes {
		scratch := key + rebuildSuffix + ":" + x.scratchID
		if err := x.vk.Do(ctx, x.vk.B().Del().Key(scratch).Build()).Error(); err != nil {
			return fmt.Errorf("clear %s: %w", scratch, err)
		}
		for start := 0; start < len(list); start += 500 {
			add := x.vk.B().Zadd().Key(scratch).ScoreMember()
			for _, e := range list[start:min(start+500, len(list))] {
				add = add.ScoreMember(score(e), e.EntryID)
			}
			if err := x.vk.Do(ctx, add.Build()).Error(); err != nil {
				return fmt.Errorf("rebuild lane %s: %w", key, err)
			}
		}
		if err := x.vk.Do(ctx, x.vk.B().Pexpire().Key(scratch).Milliseconds(scratchTTL.Milliseconds()).Build()).Error(); err != nil {
			return fmt.Errorf("bound %s: %w", scratch, err)
		}
		if err := renameScript.Exec(ctx, x.vk, []string{scratch, key}, nil).Error(); err != nil {
			return fmt.Errorf("swap in lane %s: %w", key, err)
		}
	}

	var cursor uint64
	for {
		page, err := x.vk.Do(ctx, x.vk.B().Scan().Cursor(cursor).Match(x.queuePrefix()+"*").Count(200).Build()).AsScanEntry()
		if err != nil {
			return fmt.Errorf("scan the index: %w", err)
		}
		var stale []string
		for _, k := range page.Elements {
			if _, live := lanes[k]; !live && !isScratch(k) {
				stale = append(stale, k)
			}
		}
		if len(stale) > 0 {
			if err := x.vk.Do(ctx, x.vk.B().Del().Key(stale...).Build()).Error(); err != nil {
				return fmt.Errorf("drop stale lanes: %w", err)
			}
		}
		if cursor = page.Cursor; cursor == 0 {
			return nil
		}
	}
}

// Prune removes from every lane the members Postgres no longer holds: live is the set of
// entry ids still queued or claimed (DB.LiveEntryIDs). Nothing else takes an entry out of the
// index when it leaves the queue (it is formed, cancelled, timed out or withdrawn), so
// without this a lane only grows until the next Rebuild at start.
//
// Only members indexed before `before` are considered: an entry is written to Postgres before
// it is indexed (Queue.Enqueue), so one enqueued after live was read could otherwise be taken
// for a stale member. The caller sets before a margin earlier than it read live.
func (x *Index) Prune(ctx context.Context, live map[string]struct{}, before time.Time) (int, error) {
	maxScore := fmt.Sprintf("(%d", before.UnixMilli())
	removed := 0
	var cursor uint64
	for {
		page, err := x.vk.Do(ctx, x.vk.B().Scan().Cursor(cursor).Match(x.queuePrefix()+"*").Count(200).Build()).AsScanEntry()
		if err != nil {
			return removed, fmt.Errorf("scan the index: %w", err)
		}
		for _, k := range page.Elements {
			if isScratch(k) {
				continue
			}
			ids, err := x.vk.Do(ctx, x.vk.B().Zrangebyscore().Key(k).Min("-inf").Max(maxScore).Build()).AsStrSlice()
			if err != nil {
				return removed, fmt.Errorf("read lane %s: %w", k, err)
			}
			var stale []string
			for _, id := range ids {
				if _, ok := live[id]; !ok {
					stale = append(stale, id)
				}
			}
			if len(stale) == 0 {
				continue
			}
			n, err := x.vk.Do(ctx, x.vk.B().Zrem().Key(k).Member(stale...).Build()).AsInt64()
			if err != nil {
				return removed, fmt.Errorf("prune lane %s: %w", k, err)
			}
			removed += int(n)
		}
		if cursor = page.Cursor; cursor == 0 {
			return removed, nil
		}
	}
}

// Queue is the durable queue and its index together: what the service uses, so that an
// entry and its index place are written by one call.
type Queue struct {
	DB    *DB
	Index *Index
}

// Enqueue stores the entry (DB.Enqueue) and then indexes it. The index write runs for a
// repeated enqueue too, so a retry repairs a place an earlier attempt failed to write. When
// the index write fails the entry is still durable and the error is returned: the caller
// retries, gets the same ticket, and the retry indexes it. A matched party is not indexed.
func (q *Queue) Enqueue(ctx context.Context, req EnqueueRequest) (Entry, bool, error) {
	e, created, err := q.DB.Enqueue(ctx, req)
	if err != nil {
		return e, false, err
	}
	if e.Status == StatusQueued {
		if err := q.Index.Add(ctx, e); err != nil {
			return Entry{}, false, err
		}
	}
	return e, created, nil
}

// RebuildIndex rebuilds the index from Postgres. The service runs it at start, before it
// reports ready, so a Valkey that restarted empty is rebuilt rather than trusted.
func (q *Queue) RebuildIndex(ctx context.Context) (int, error) {
	entries, err := q.DB.QueuedEntries(ctx)
	if err != nil {
		return 0, err
	}
	if err := q.Index.Rebuild(ctx, entries); err != nil {
		return 0, err
	}
	return len(entries), nil
}

// PruneIndex drops the index members of entries that left the queue (Index.Prune). margin
// bounds how long an enqueue may take between its Postgres write and its index write; members
// indexed within it are left for the next pass.
func (q *Queue) PruneIndex(ctx context.Context, margin time.Duration) (int, error) {
	before := time.Now().Add(-margin)
	live, err := q.DB.LiveEntryIDs(ctx)
	if err != nil {
		return 0, err
	}
	return q.Index.Prune(ctx, live, before)
}
