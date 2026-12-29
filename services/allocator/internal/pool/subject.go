// A player's export and erasure (design/41-player-data-rights.md), and the retention of
// ended allocations.
//
// The Allocator names a player in four places: an allocation's player_ids (a party's
// players), its leader_id (the party leader who picks the mission), its host_player_id (the
// host of a peer-hosted match), and room_event.player_id (a peer-hosted room's joins and
// leaves). Ended allocations are still read for a while after they end: Session's repair poll
// reads an allocation's status (LB-4), the Matchmaker reads its match's allocation, Patch asks
// who hosted a match before it accepts the replay, and the callback outbox keeps a row until
// its owner has been told. So an ended row is not deleted on an erasure; the player's id in it
// is replaced, and the retention sweep deletes the row once nothing can still need it.
//
// A live allocation (reserved or active) is left alone: the game server, the relay and the
// signed roster all name the player while the match runs, and rewriting the id under them
// would break the match for everyone in it. The erasure reports it as kept, and once it ends
// the retention sweep removes it.
package pool

import (
	"context"
	"errors"
	"fmt"
	"time"

	"uuid"
)

// SubjectAction is what an erasure did to one table.
type SubjectAction struct {
	Table string `json:"table"`
	Rule  string `json:"rule"` // deleted | anonymised | kept
	Rows  int64  `json:"rows"`
	Note  string `json:"note,omitempty"`
}

// SubjectAllocation is one allocation that names the player, as an export shows it. The
// role says how: player (in a party's player_ids), leader or host.
type SubjectAllocation struct {
	AllocationID string     `json:"allocation_id"`
	PartyID      *string    `json:"party_id"`
	MatchID      *string    `json:"match_id"`
	ServerID     string     `json:"server_id"`
	Status       string     `json:"status"`
	EndReason    *string    `json:"end_reason"`
	Roles        []string   `json:"roles"`
	CreatedAt    time.Time  `json:"created_at"`
	EndedAt      *time.Time `json:"ended_at"`
}

// SubjectRoomEvent is one peer-hosted room event about the player.
type SubjectRoomEvent struct {
	RoomID       string    `json:"room_id"`
	AllocationID *string   `json:"allocation_id"`
	Type         string    `json:"type"`
	At           time.Time `json:"at"`
	BytesUp      *int64    `json:"bytes_up"`
	BytesDown    *int64    `json:"bytes_down"`
}

// SubjectExport is the Allocator's data about one player.
type SubjectExport struct {
	Allocations []SubjectAllocation `json:"allocations"`
	RoomEvents  []SubjectRoomEvent  `json:"room_events"`
}

// subjectRowCap bounds each section; Truncated reports it.
const subjectRowCap = 10000

// ExportSubject returns every allocation and room event that names player, newest first.
// truncated names a section that reached the cap.
func (p *Pool) ExportSubject(ctx context.Context, player uuid.UUID) (SubjectExport, []string, error) {
	out := SubjectExport{Allocations: []SubjectAllocation{}, RoomEvents: []SubjectRoomEvent{}}
	var truncated []string
	rows, err := p.db.Query(ctx, `
		SELECT allocation_id::text, party_id::text, match_id::text, server_id, status, end_reason,
		       COALESCE($1::uuid = ANY (player_ids), false), leader_id IS NOT DISTINCT FROM $1::uuid,
		       host_player_id IS NOT DISTINCT FROM $1::uuid, created_at, ended_at
		  FROM allocation
		 WHERE $1::uuid = ANY (player_ids) OR leader_id = $1::uuid OR host_player_id = $1::uuid
		 ORDER BY created_at DESC
		 LIMIT $2`, player.String(), subjectRowCap+1)
	if err != nil {
		return SubjectExport{}, nil, fmt.Errorf("pool: export allocations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			a                      SubjectAllocation
			member, leader, hosted bool
		)
		if err := rows.Scan(&a.AllocationID, &a.PartyID, &a.MatchID, &a.ServerID, &a.Status, &a.EndReason,
			&member, &leader, &hosted, &a.CreatedAt, &a.EndedAt); err != nil {
			return SubjectExport{}, nil, fmt.Errorf("pool: scan allocation: %w", err)
		}
		a.Roles = []string{}
		for _, r := range []struct {
			on   bool
			name string
		}{{member, "player"}, {leader, "leader"}, {hosted, "host"}} {
			if r.on {
				a.Roles = append(a.Roles, r.name)
			}
		}
		a.CreatedAt = a.CreatedAt.UTC()
		if a.EndedAt != nil {
			t := a.EndedAt.UTC()
			a.EndedAt = &t
		}
		out.Allocations = append(out.Allocations, a)
	}
	if err := rows.Err(); err != nil {
		return SubjectExport{}, nil, fmt.Errorf("pool: export allocations: %w", err)
	}
	if len(out.Allocations) > subjectRowCap {
		out.Allocations = out.Allocations[:subjectRowCap]
		truncated = append(truncated, "allocations")
	}

	evs, err := p.db.Query(ctx, `
		SELECT room_id, allocation_id::text, type, at, bytes_up, bytes_down
		  FROM room_event WHERE player_id = $1::uuid ORDER BY at DESC LIMIT $2`, player.String(), subjectRowCap+1)
	if err != nil {
		return SubjectExport{}, nil, fmt.Errorf("pool: export room events: %w", err)
	}
	defer evs.Close()
	for evs.Next() {
		var e SubjectRoomEvent
		if err := evs.Scan(&e.RoomID, &e.AllocationID, &e.Type, &e.At, &e.BytesUp, &e.BytesDown); err != nil {
			return SubjectExport{}, nil, fmt.Errorf("pool: scan room event: %w", err)
		}
		e.At = e.At.UTC()
		out.RoomEvents = append(out.RoomEvents, e)
	}
	if err := evs.Err(); err != nil {
		return SubjectExport{}, nil, fmt.Errorf("pool: export room events: %w", err)
	}
	if len(out.RoomEvents) > subjectRowCap {
		out.RoomEvents = out.RoomEvents[:subjectRowCap]
		truncated = append(truncated, "room_events")
	}
	return out, truncated, nil
}

// EraseSubject replaces player's id in every ended allocation and in the room events with one
// fresh random id, drawn for this erasure and stored nowhere, so the rows still count the
// players they had and lead to nobody. Live allocations are reported as kept. Idempotent: a
// second call finds nothing to replace.
func (p *Pool) EraseSubject(ctx context.Context, player uuid.UUID) ([]SubjectAction, error) {
	stand := uuid.New().String()
	id := player.String()
	tx, err := p.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("pool: erase: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(ctx, `
		UPDATE allocation
		   SET player_ids     = array_replace(player_ids, $1::uuid, $2::uuid),
		       leader_id      = CASE WHEN leader_id = $1::uuid THEN $2::uuid ELSE leader_id END,
		       host_player_id = CASE WHEN host_player_id = $1::uuid THEN $2::uuid ELSE host_player_id END
		 WHERE status IN ('ended', 'expired')
		   AND ($1::uuid = ANY (player_ids) OR leader_id = $1::uuid OR host_player_id = $1::uuid)`, id, stand)
	if err != nil {
		return nil, fmt.Errorf("pool: erase allocations: %w", err)
	}
	ended := tag.RowsAffected()

	var live int64
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM allocation
		 WHERE status IN ('reserved', 'active')
		   AND ($1::uuid = ANY (player_ids) OR leader_id = $1::uuid OR host_player_id = $1::uuid)`, id).Scan(&live); err != nil {
		return nil, fmt.Errorf("pool: erase: count live allocations: %w", err)
	}

	// A room event of a live allocation is the relay's record of a match still running; it
	// is replaced with the rest once that allocation has ended (a later erase or the sweep).
	tag, err = tx.Exec(ctx, `
		UPDATE room_event e SET player_id = $2::uuid
		 WHERE e.player_id = $1::uuid
		   AND NOT EXISTS (SELECT 1 FROM allocation a WHERE a.allocation_id = e.allocation_id
		                    AND a.status IN ('reserved', 'active'))`, id, stand)
	if err != nil {
		return nil, fmt.Errorf("pool: erase room events: %w", err)
	}
	events := tag.RowsAffected()

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("pool: erase: commit: %w", err)
	}
	return []SubjectAction{
		{Table: "allocation", Rule: "anonymised", Rows: ended,
			Note: "ended allocations: the player's id in player_ids, leader_id and host_player_id replaced by a random id stored nowhere; the rows go with ALLOCATOR_RETENTION_ENDED_ALLOCATIONS"},
		{Table: "allocation", Rule: "kept", Rows: live,
			Note: "live allocations are not changed while their match runs; the retention sweep removes them after they end"},
		{Table: "room_event", Rule: "anonymised", Rows: events, Note: "the player's id replaced by the same random id"},
	}, nil
}

// RetentionLockKey is the advisory lock the retention sweep holds, so several copies of the
// Allocator never sweep at once.
const RetentionLockKey int64 = 0x616c6c6f63726574 // "allocret"

// retentionBatch bounds what one statement deletes per pass.
const retentionBatch = 5000

// SweepRetention deletes allocations that ended more than keep ago, once their owner has been
// told (callback_pending is false) and no game server still names them, and the room events of
// rooms gone that long. It deletes in batches until a batch comes back short. ran is false
// when another copy holds the lock. keep <= 0 keeps everything.
func (p *Pool) SweepRetention(ctx context.Context, keep time.Duration, now time.Time) (allocations, events int64, ran bool, err error) {
	if keep <= 0 {
		return 0, 0, true, nil
	}
	// The lock is transaction-scoped, in a transaction of its own that only holds it, so it is
	// released with that transaction (and by Postgres when a killed copy's connection closes)
	// and works unchanged behind a transaction pooler, where a session lock and its unlock could
	// land on different server connections (design/46 §2.2). The work itself runs on other pool
	// connections, one batch per statement, as before.
	lock, err := p.db.Begin(ctx)
	if err != nil {
		return 0, 0, false, fmt.Errorf("pool: retention: begin: %w", err)
	}
	defer func() { _ = lock.Rollback(context.WithoutCancel(ctx)) }()
	var locked bool
	if err := lock.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, RetentionLockKey).Scan(&locked); err != nil {
		return 0, 0, false, fmt.Errorf("pool: retention: lock: %w", err)
	}
	if !locked {
		return 0, 0, false, nil
	}

	cutoff := now.Add(-keep)
	for {
		tag, err := p.db.Exec(ctx, `
			DELETE FROM allocation WHERE allocation_id IN (
			  SELECT a.allocation_id FROM allocation a
			   WHERE a.status IN ('ended', 'expired') AND a.ended_at < $1 AND NOT a.callback_pending
			     AND NOT EXISTS (SELECT 1 FROM game_server g WHERE g.allocation_id = a.allocation_id)
			   LIMIT $2)`, cutoff, retentionBatch)
		if err != nil {
			return allocations, events, true, fmt.Errorf("pool: retention: allocations: %w", err)
		}
		allocations += tag.RowsAffected()
		if tag.RowsAffected() < retentionBatch {
			break
		}
	}
	for {
		tag, err := p.db.Exec(ctx, `
			DELETE FROM room_event WHERE id IN (
			  SELECT e.id FROM room_event e
			   WHERE e.at < $1
			     AND NOT EXISTS (SELECT 1 FROM allocation a WHERE a.allocation_id = e.allocation_id)
			   LIMIT $2)`, cutoff, retentionBatch)
		if err != nil {
			return allocations, events, true, fmt.Errorf("pool: retention: room events: %w", err)
		}
		events += tag.RowsAffected()
		if tag.RowsAffected() < retentionBatch {
			break
		}
	}
	return allocations, events, true, nil
}

// RunRetention sweeps every interval until ctx ends.
func (p *Pool) RunRetention(ctx context.Context, keep, interval time.Duration, onErr func(error), onSwept func(allocations, events int64)) {
	if keep <= 0 || interval <= 0 {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a, e, ran, err := p.SweepRetention(ctx, keep, time.Now())
			switch {
			case err != nil && !errors.Is(err, context.Canceled):
				if onErr != nil {
					onErr(err)
				}
			case ran && (a > 0 || e > 0) && onSwept != nil:
				onSwept(a, e)
			}
		}
	}
}
