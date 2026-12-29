// Player data rights (design/41-player-data-rights.md): every row filed under one player's HMAC,
// for an export, and their deletion, for an erasure. The caller computes the HMAC from the player id
// with the operator's key (api.PlayerHMAC); this package never sees a player id.

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"uuid"

	"github.com/jackc/pgx/v5"
)

// SubjectExportLimit bounds each section of an export: the newest rows.
const SubjectExportLimit = 10000

// SubjectSession is one client run, as the export shows it.
type SubjectSession struct {
	SessionID     string     `json:"session_id"`
	StartedAt     time.Time  `json:"started_at"`
	EndedAt       *time.Time `json:"ended_at,omitempty"`
	ClientVersion string     `json:"client_version"`
	ReleaseID     string     `json:"release_id,omitempty"`
	OS            string     `json:"os"`
	GPUVendor     string     `json:"gpu_vendor"`
	DeviceHash    string     `json:"device_hash"`
	Locale        string     `json:"locale,omitempty"`
	LengthS       *int32     `json:"length_s,omitempty"`
	HitchCount    *int32     `json:"hitch_count,omitempty"`
	FrameP50Ms    *float32   `json:"frame_p50_ms,omitempty"`
	FrameP95Ms    *float32   `json:"frame_p95_ms,omitempty"`
	FrameP99Ms    *float32   `json:"frame_p99_ms,omitempty"`
	BootMs        *int32     `json:"boot_ms,omitempty"`
	PatchMs       *int32     `json:"patch_ms,omitempty"`
	MatchMs       *int32     `json:"match_ms,omitempty"`
	RTTP50Ms      *float32   `json:"rtt_p50_ms,omitempty"`
	RTTP95Ms      *float32   `json:"rtt_p95_ms,omitempty"`
	LossPct       *float32   `json:"loss_pct,omitempty"`
}

// SubjectDevice is a hardware profile one of the player's sessions ran on.
type SubjectDevice struct {
	Hash       string    `json:"hash"`
	OS         string    `json:"os"`
	CPU        string    `json:"cpu"`
	GPU        string    `json:"gpu"`
	GPUVendor  string    `json:"gpu_vendor"`
	VRAMMB     int32     `json:"vram_mb"`
	RAMMB      int32     `json:"ram_mb"`
	Resolution string    `json:"resolution"`
	FirstSeen  time.Time `json:"first_seen"`
	LastSeen   time.Time `json:"last_seen"`
}

// SubjectCrash is one crash report the player's client sent.
type SubjectCrash struct {
	ID            string          `json:"id"`
	GroupID       string          `json:"group_id"`
	ReceivedAt    time.Time       `json:"received_at"`
	Kind          string          `json:"kind"`
	ClientVersion string          `json:"client_version"`
	ReleaseID     string          `json:"release_id,omitempty"`
	OS            string          `json:"os,omitempty"`
	GPU           string          `json:"gpu,omitempty"`
	Report        json.RawMessage `json:"report"`
	LogStored     bool            `json:"log_stored"`
	LogBytes      int32           `json:"log_bytes"`
}

// Subject is everything filed under one player's HMAC.
type Subject struct {
	Sessions        []SubjectSession `json:"client_sessions"`
	Devices         []SubjectDevice  `json:"device_profiles"`
	Crashes         []SubjectCrash   `json:"crash_events"`
	RegressionVotes []string         `json:"crash_regression_votes"` // group ids
	Truncated       map[string]bool  `json:"-"`
}

// ExportSubject reads every row filed under playerHMAC, newest first, each section bounded by
// SubjectExportLimit.
func (d *DB) ExportSubject(ctx context.Context, playerHMAC string) (Subject, error) {
	out := Subject{Sessions: []SubjectSession{}, Devices: []SubjectDevice{}, Crashes: []SubjectCrash{},
		RegressionVotes: []string{}, Truncated: map[string]bool{}}

	rows, err := d.Pool.Query(ctx, `
		SELECT session_id::text, started_at, ended_at, client_version, release_id, os, gpu_vendor, device_hash,
		       locale, length_s, hitch_count, frame_p50_ms, frame_p95_ms, frame_p99_ms, boot_ms, patch_ms,
		       match_ms, rtt_p50_ms, rtt_p95_ms, loss_pct
		  FROM client_session WHERE player_hmac = $1
		 ORDER BY started_at DESC LIMIT $2`, playerHMAC, SubjectExportLimit+1)
	if err != nil {
		return out, fmt.Errorf("export sessions: %w", err)
	}
	for rows.Next() {
		var s SubjectSession
		if err := rows.Scan(&s.SessionID, &s.StartedAt, &s.EndedAt, &s.ClientVersion, &s.ReleaseID, &s.OS,
			&s.GPUVendor, &s.DeviceHash, &s.Locale, &s.LengthS, &s.HitchCount, &s.FrameP50Ms, &s.FrameP95Ms,
			&s.FrameP99Ms, &s.BootMs, &s.PatchMs, &s.MatchMs, &s.RTTP50Ms, &s.RTTP95Ms, &s.LossPct); err != nil {
			rows.Close()
			return out, fmt.Errorf("export sessions: %w", err)
		}
		s.StartedAt = s.StartedAt.UTC()
		out.Sessions = append(out.Sessions, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("export sessions: %w", err)
	}
	if len(out.Sessions) > SubjectExportLimit {
		out.Sessions, out.Truncated["client_sessions"] = out.Sessions[:SubjectExportLimit], true
	}

	rows, err = d.Pool.Query(ctx, `
		SELECT hash, os, cpu, gpu, gpu_vendor, vram_mb, ram_mb, resolution, first_seen, last_seen
		  FROM device_profile
		 WHERE hash IN (SELECT DISTINCT device_hash FROM client_session WHERE player_hmac = $1)
		 ORDER BY last_seen DESC`, playerHMAC)
	if err != nil {
		return out, fmt.Errorf("export devices: %w", err)
	}
	for rows.Next() {
		var v SubjectDevice
		if err := rows.Scan(&v.Hash, &v.OS, &v.CPU, &v.GPU, &v.GPUVendor, &v.VRAMMB, &v.RAMMB, &v.Resolution, &v.FirstSeen, &v.LastSeen); err != nil {
			rows.Close()
			return out, fmt.Errorf("export devices: %w", err)
		}
		out.Devices = append(out.Devices, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("export devices: %w", err)
	}

	rows, err = d.Pool.Query(ctx, `
		SELECT id::text, group_id::text, received_at, kind, client_version, release_id, os, gpu, report, log_stored, log_bytes
		  FROM crash_event WHERE player_hmac = $1
		 ORDER BY received_at DESC LIMIT $2`, playerHMAC, SubjectExportLimit+1)
	if err != nil {
		return out, fmt.Errorf("export crashes: %w", err)
	}
	for rows.Next() {
		var c SubjectCrash
		var report []byte
		if err := rows.Scan(&c.ID, &c.GroupID, &c.ReceivedAt, &c.Kind, &c.ClientVersion, &c.ReleaseID, &c.OS, &c.GPU,
			&report, &c.LogStored, &c.LogBytes); err != nil {
			rows.Close()
			return out, fmt.Errorf("export crashes: %w", err)
		}
		c.ReceivedAt, c.Report = c.ReceivedAt.UTC(), json.RawMessage(report)
		out.Crashes = append(out.Crashes, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("export crashes: %w", err)
	}
	if len(out.Crashes) > SubjectExportLimit {
		out.Crashes, out.Truncated["crash_events"] = out.Crashes[:SubjectExportLimit], true
	}

	rows, err = d.Pool.Query(ctx, `SELECT group_id::text FROM crash_regression_vote WHERE player_hmac = $1 ORDER BY group_id`, playerHMAC)
	if err != nil {
		return out, fmt.Errorf("export votes: %w", err)
	}
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			rows.Close()
			return out, fmt.Errorf("export votes: %w", err)
		}
		out.RegressionVotes = append(out.RegressionVotes, g)
	}
	rows.Close()
	return out, rows.Err()
}

// Erased is what one erasure deleted, per table, and the crash events whose log files the caller
// must now remove.
type Erased struct {
	Sessions        int64
	Crashes         int64
	RegressionVotes int64
	Logs            []uuid.UUID
}

// EraseSubject deletes every row filed under playerHMAC in one transaction. Idempotent: a repeat
// deletes nothing. Hardware profiles, crash groups and the daily rollups hold no player key and
// stay; once the sessions are gone nothing links a profile to the player.
func (d *DB) EraseSubject(ctx context.Context, playerHMAC string) (Erased, error) {
	var e Erased
	err := pgx.BeginFunc(ctx, d.Pool, func(tx pgx.Tx) error {
		ct, err := tx.Exec(ctx, `DELETE FROM client_session WHERE player_hmac = $1`, playerHMAC)
		if err != nil {
			return fmt.Errorf("erase sessions: %w", err)
		}
		e.Sessions = ct.RowsAffected()
		rows, err := tx.Query(ctx, `DELETE FROM crash_event WHERE player_hmac = $1 RETURNING id::text, log_stored`, playerHMAC)
		if err != nil {
			return fmt.Errorf("erase crashes: %w", err)
		}
		for rows.Next() {
			var id string
			var had bool
			if err := rows.Scan(&id, &had); err != nil {
				rows.Close()
				return fmt.Errorf("erase crashes: %w", err)
			}
			e.Crashes++
			if u, perr := uuid.Parse(id); perr == nil && had {
				e.Logs = append(e.Logs, u)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("erase crashes: %w", err)
		}
		ct, err = tx.Exec(ctx, `DELETE FROM crash_regression_vote WHERE player_hmac = $1`, playerHMAC)
		if err != nil {
			return fmt.Errorf("erase votes: %w", err)
		}
		e.RegressionVotes = ct.RowsAffected()
		return nil
	})
	return e, err
}
