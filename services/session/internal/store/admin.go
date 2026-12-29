// Staff routes (SE-7; design/04-session-minimal.md SES-A5): player lookup,
// force-disband, and the audit feed the Dashboard merges.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"uuid"

	"github.com/otomo-live/otomo/services/session/internal/events"
)

// ErrPartyNotFound is a staff call naming a party that does not exist.
var ErrPartyNotFound = errors.New("store: no such party")

// StalePartyError is a force-disband whose expected member count no longer holds: the
// operator was looking at another party than the one they would disband.
type StalePartyError struct {
	Members int // the party's member count now
}

func (e *StalePartyError) Error() string {
	return fmt.Sprintf("store: the party has %d members", e.Members)
}

// Disbanded is what a force-disband removed, and the audit row that says so.
type Disbanded struct {
	Party   *Party
	AuditID int64
	At      time.Time
}

// ActionDisbandForced is the audit action of a staff force-disband (SES-A5).
const ActionDisbandForced = "party.disband_forced"

// PlayerRow is one row of the staff player list: a profile and the party it is in.
type PlayerRow struct {
	Profile
	PartyID string // "" when the player is in no party
}

// PlayerCursor is the position after a row of the player list. The order is the one
// player_name_uq indexes, so a page is one index range however deep it is.
type PlayerCursor struct {
	Name          string `json:"n"`
	Discriminator int    `json:"d"`
}

// CursorOf returns the cursor of the page after row.
func CursorOf(row PlayerRow) PlayerCursor {
	return PlayerCursor{Name: strings.ToLower(row.DisplayName), Discriminator: row.Discriminator}
}

// ListPlayers returns up to limit players after the cursor, ordered by name without case,
// then discriminator. q is a player id, a name and discriminator ("Tanuki#4417"), or the
// start of a name; empty lists everyone.
func (d *DB) ListPlayers(ctx context.Context, q string, after *PlayerCursor, limit int) ([]PlayerRow, error) {
	var (
		id             *uuid.UUID
		prefix         *string
		name           *string
		discrim        *int
		aName          *string
		aDiscriminator *int
	)
	switch q = strings.TrimSpace(q); {
	case q == "":
	case isUUID(q):
		parsed, _ := uuid.Parse(q)
		id = &parsed
	default:
		if n, tag, ok := strings.Cut(q, "#"); ok {
			if v, err := strconv.Atoi(tag); err == nil {
				lower := strings.ToLower(n)
				name, discrim = &lower, &v
				break
			}
		}
		like := likeEscaper.Replace(strings.ToLower(q)) + "%"
		prefix = &like
	}
	if after != nil {
		aName, aDiscriminator = &after.Name, &after.Discriminator
	}

	rows, err := d.Pool.Query(ctx,
		`SELECT p.player_id::text, p.display_name, p.discriminator, COALESCE(m.party_id::text, '')
		   FROM player_profile p LEFT JOIN party_member m ON m.player_id = p.player_id
		  WHERE ($1::uuid IS NULL OR p.player_id = $1)
		    AND ($2::text IS NULL OR lower(p.display_name) LIKE $2 ESCAPE '\')
		    AND ($3::text IS NULL OR lower(p.display_name) = $3)
		    AND ($4::int IS NULL OR p.discriminator = $4)
		    AND ($5::text IS NULL OR (lower(p.display_name), p.discriminator::int) > ($5, $6::int))
		  ORDER BY lower(p.display_name), p.discriminator LIMIT $7`,
		id, prefix, name, discrim, aName, aDiscriminator, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list players: %w", err)
	}
	defer rows.Close()
	var out []PlayerRow
	for rows.Next() {
		var (
			row PlayerRow
			pid string
		)
		if err := rows.Scan(&pid, &row.DisplayName, &row.Discriminator, &row.PartyID); err != nil {
			return nil, fmt.Errorf("store: read player: %w", err)
		}
		if row.PlayerID, err = uuid.Parse(pid); err != nil {
			return nil, fmt.Errorf("store: read player id: %w", err)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// likeEscaper makes a search term match itself in a LIKE pattern.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

// ForceDisband deletes a party in any state, as staff (doc 14 §2 note 2: a match that is
// running is not cancelled, and the Allocator's later callback finds no party). The
// audit row is written in the same transaction as the delete (SES-A5). Every member gets
// party.disbanded. It is ErrPartyNotFound when the party does not exist, and a
// *StalePartyError when it does not have expectedMembers members; the count is read
// under the party's lock, so a join cannot land between the check and the delete.
func (d *DB) ForceDisband(ctx context.Context, partyID string, expectedMembers int, actor Entry) (Disbanded, []Notice, error) {
	var (
		out     Disbanded
		notices []Notice
	)
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		p, err := loadParty(ctx, tx, partyID, true)
		if errors.Is(err, ErrNotInParty) {
			return ErrPartyNotFound
		}
		if err != nil {
			return err
		}
		if len(p.Members) != expectedMembers {
			return &StalePartyError{Members: len(p.Members)}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM party WHERE party_id = $1`, partyID); err != nil {
			return fmt.Errorf("store: force disband: %w", err)
		}
		details := map[string]any{
			"state":    p.State,
			"leader":   p.LeaderID,
			"members":  p.memberIDs(),
			"revision": p.Revision,
		}
		if p.AllocationID != "" {
			details["allocation_id"] = p.AllocationID
		}
		for k, v := range actor.Details {
			details[k] = v
		}
		auditID, at, err := writeAuditRow(ctx, tx, Entry{
			ActorID: actor.ActorID, ActorName: actor.ActorName,
			Action: ActionDisbandForced, Target: partyID, Details: details,
		})
		if err != nil {
			return err
		}
		for _, id := range p.memberIDs() {
			notices = append(notices, Notice{PlayerID: id, Type: events.TypePartyDisbanded,
				Payload: map[string]any{"party_id": p.ID, "revision": p.Revision + 1}})
		}
		out = Disbanded{Party: p, AuditID: auditID, At: at}
		return nil
	})
	if err != nil {
		return Disbanded{}, nil, err
	}
	return out, notices, nil
}

// AuditRecord is one audit_log row read back for the audit feed. Details is the raw
// jsonb body, so the feed can embed it as a JSON object.
type AuditRecord struct {
	ID        int64
	At        time.Time
	ActorID   string
	ActorName string
	Action    string
	Target    string
	Details   json.RawMessage
}

// AuditQuery narrows the audit feed; a nil field is not applied. Actor matches actor_id
// or actor_name, as Config's does, because the Dashboard searches by either.
type AuditQuery struct {
	Before *int64
	Action *string
	Actor  *string
	From   *time.Time
	To     *time.Time
}

// ListAudit returns audit entries newest first, at most limit, and the next page's
// cursor id when more exist. It is Config's query on Session's table, so the Dashboard
// pages both feeds the same way.
func (d *DB) ListAudit(ctx context.Context, q AuditQuery, limit int) ([]AuditRecord, *int64, error) {
	// One extra row tells a full page from the last one; it is not returned.
	rows, err := d.Pool.Query(ctx,
		`SELECT id, at, actor_id, actor_name, action, target, details
		   FROM audit_log
		  WHERE ($1::bigint IS NULL OR id < $1)
		    AND ($2::text IS NULL OR action = $2)
		    AND ($3::text IS NULL OR actor_id = $3 OR actor_name = $3)
		    AND ($4::timestamptz IS NULL OR at >= $4)
		    AND ($5::timestamptz IS NULL OR at <= $5)
		  ORDER BY id DESC
		  LIMIT $6`,
		q.Before, q.Action, q.Actor, q.From, q.To, limit+1)
	if err != nil {
		return nil, nil, fmt.Errorf("store: list audit: %w", err)
	}
	defer rows.Close()

	entries := make([]AuditRecord, 0, limit)
	for rows.Next() {
		var (
			e       AuditRecord
			details []byte
		)
		if err := rows.Scan(&e.ID, &e.At, &e.ActorID, &e.ActorName, &e.Action, &e.Target, &details); err != nil {
			return nil, nil, fmt.Errorf("store: read audit entry: %w", err)
		}
		e.Details = details
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("store: list audit: %w", err)
	}
	var next *int64
	if len(entries) > limit {
		entries = entries[:limit]
		last := entries[len(entries)-1].ID
		next = &last
	}
	return entries, next, nil
}
