package store

// Reports and settlement of peer-hosted (p2p_host) matches: economy.trust `p2p_host`, migration
// 00011. A player reports during and after the match; nothing is paid until the matchmaker has
// recorded the match's roster (match_claim, at match end) and the developer's settle_after has
// passed. Settlement then turns what the developer's policy believes into one match report per
// player and pays it through reportPlayer, the dedicated route's own path, under tier p2p_host.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// ErrP2PSettling is SettleP2P's answer when another copy of Economy is settling the same
// match right now, and ErrP2PSettled its answer when one already has. Neither paid anything;
// the caller moves on to the next match.
var (
	ErrP2PSettling = errors.New("another copy is settling this p2p match")
	ErrP2PSettled  = errors.New("the p2p match is already settled")
)

// MaxP2PLinesPerPlayer bounds what one player may store for one match.
const MaxP2PLinesPerPlayer = 1000

// P2PReportLine is one line of a player's report as stored.
type P2PReportLine struct {
	Key  string
	Kind string // fact | outcome | peer_outcome
	Body json.RawMessage
}

// P2PReportInput is one call of the player route, already shape-checked.
type P2PReportInput struct {
	MatchID  uuid.UUID
	Reporter uuid.UUID
	Role     string // host | peer
	Lines    []P2PReportLine
}

// P2PReportResult is the answer the player gets (p2p-wire §4.4 report answer).
type P2PReportResult struct {
	MatchID  string   `json:"match_id"`
	Status   string   `json:"status"` // accepted | late | rejected
	Accepted int      `json:"accepted"`
	Replayed int      `json:"replayed"`
	Rejected []string `json:"rejected"`
	Detail   string   `json:"detail,omitempty"`
}

// RecordP2PReport stores a player's report lines. A line whose key the player already sent is a
// replay. A match whose roster is known and is not peer-hosted, or does not include the reporter,
// is rejected whole; before the roster is known everything is kept and checked at settlement.
func (l *Ledger) RecordP2PReport(ctx context.Context, in P2PReportInput) (P2PReportResult, error) {
	res := P2PReportResult{MatchID: in.MatchID.String(), Status: "accepted",
		Rejected: []string{}}
	reject := func(detail string) (P2PReportResult, error) {
		res.Status, res.Detail = "rejected", detail
		for _, ln := range in.Lines {
			res.Rejected = append(res.Rejected, ln.Key)
		}
		return res, nil
	}

	var origin string
	var players int
	var listed bool
	if err := l.db.Pool.QueryRow(ctx, `
		SELECT COALESCE(min(origin), ''), count(*), COALESCE(bool_or(player_id = $2::uuid), false)
		FROM match_claim WHERE match_id = $1::uuid`, in.MatchID.String(), in.Reporter.String()).
		Scan(&origin, &players, &listed); err != nil {
		return res, fmt.Errorf("read the match roster: %w", err)
	}
	if players > 0 && origin != rules.TierP2PHost {
		return reject("not_p2p: this match was played on a game server, which reports it")
	}
	if players > 0 && !listed {
		return reject("not_in_match: you are not on this match's roster")
	}

	var stored int
	if err := l.db.Pool.QueryRow(ctx, `SELECT count(*) FROM p2p_report WHERE match_id = $1::uuid AND reporter = $2::uuid`,
		in.MatchID.String(), in.Reporter.String()).Scan(&stored); err != nil {
		return res, fmt.Errorf("count reports: %w", err)
	}
	if stored+len(in.Lines) > MaxP2PLinesPerPlayer {
		return reject(fmt.Sprintf("too_many: at most %d report lines per player per match", MaxP2PLinesPerPlayer))
	}

	var settled bool
	if err := l.db.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM p2p_settlement WHERE match_id = $1::uuid)`,
		in.MatchID.String()).Scan(&settled); err != nil {
		return res, fmt.Errorf("read settlement: %w", err)
	}

	for _, ln := range in.Lines {
		tag, err := l.db.Pool.Exec(ctx, `
			INSERT INTO p2p_report (match_id, reporter, key, role, kind, body)
			VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6::jsonb)
			ON CONFLICT (match_id, reporter, key) DO NOTHING`,
			in.MatchID.String(), in.Reporter.String(), ln.Key, in.Role, ln.Kind, string(ln.Body))
		if err != nil {
			return res, fmt.Errorf("store report line: %w", err)
		}
		if tag.RowsAffected() == 1 {
			res.Accepted++
		} else {
			res.Replayed++
		}
	}
	if settled {
		res.Status, res.Detail = "late", "the match was already settled; this report is kept but pays nothing"
	}
	return res, nil
}

// DueP2PMatches lists matches with reports whose roster is recorded, which ended at least
// settleAfter ago and are not settled yet, oldest first.
func (l *Ledger) DueP2PMatches(ctx context.Context, settleAfter time.Duration, limit int) ([]uuid.UUID, error) {
	rows, err := l.db.Pool.Query(ctx, `
		SELECT c.match_id::text FROM match_claim c
		WHERE c.ended_at <= now() - make_interval(secs => $1)
		  AND EXISTS (SELECT 1 FROM p2p_report r WHERE r.match_id = c.match_id)
		  AND NOT EXISTS (SELECT 1 FROM p2p_settlement s WHERE s.match_id = c.match_id)
		GROUP BY c.match_id ORDER BY min(c.ended_at) LIMIT $2`, settleAfter.Seconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("due p2p matches: %w", err)
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		id, err := uuid.Parse(s)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// P2PSettlement is what settling one match did, stored in p2p_settlement.result.
type P2PSettlement struct {
	MatchID string                           `json:"match_id"`
	Trust   string                           `json:"trust"`
	Skipped string                           `json:"skipped,omitempty"`
	Refused string                           `json:"refused,omitempty"`
	Players []ledger.MatchReportPlayerResult `json:"players"`
	Ignored []string                         `json:"ignored,omitempty"`
}

type p2pOutcomeBody struct {
	RunID        string `json:"run_id"`
	Result       string `json:"result"`
	Participants []struct {
		PlayerID string `json:"player_id"`
		Present  bool   `json:"present"`
	} `json:"participants"`
	Fields map[string]string `json:"fields"`
}

type p2pFactBody struct {
	Name   string         `json:"name"`
	Key    string         `json:"key"`
	Fields map[string]any `json:"fields"`
}

// SettleP2P settles one match once: it decides, with the policy in force now, what each player
// is paid, pays it through reportPlayer under tier p2p_host, and records the settlement.
//
// Every copy of Economy lists the same due matches, so the settlement runs under a per-match
// advisory lock taken without waiting, on a transaction of its own held for as long as the
// settlement runs: a copy that finds it taken answers ErrP2PSettling, and one that takes it
// after another copy finished answers ErrP2PSettled (design/38-replica-audit.md). The lock
// is not what keeps a player from being paid twice (each payment is idempotent on the
// player and the match); it keeps the copies from doing the same work, and the audit row
// from recording whichever copy finished first. A copy killed mid-settlement releases the
// lock with its connection, and the match is still due on the next tick.
func (l *Ledger) SettleP2P(ctx context.Context, set *rules.Set, matchID uuid.UUID) (P2PSettlement, error) {
	tx, err := l.db.Pool.Begin(ctx)
	if err != nil {
		return P2PSettlement{}, fmt.Errorf("settle p2p: begin: %w", err)
	}
	// A fresh context: the caller's may be cancelled by now, and the lock must still go.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var locked, settled bool
	if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1, 0::bigint))`,
		"p2p_settle:"+matchID.String()).Scan(&locked); err != nil {
		return P2PSettlement{}, fmt.Errorf("settle p2p: take the match lock: %w", err)
	}
	if !locked {
		return P2PSettlement{}, ErrP2PSettling
	}
	// Under the lock: the copy that held it before may have settled the match after this
	// copy listed it as due.
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM p2p_settlement WHERE match_id = $1::uuid)`,
		matchID.String()).Scan(&settled); err != nil {
		return P2PSettlement{}, fmt.Errorf("settle p2p: read the settlement: %w", err)
	}
	if settled {
		return P2PSettlement{}, ErrP2PSettled
	}
	return l.settleP2P(ctx, set, matchID)
}

// settleP2P is SettleP2P's work, run while the match's lock is held.
func (l *Ledger) settleP2P(ctx context.Context, set *rules.Set, matchID uuid.UUID) (P2PSettlement, error) {
	out := P2PSettlement{MatchID: matchID.String(), Players: []ledger.MatchReportPlayerResult{}}
	policy := set.Trust().P2P()
	out.Trust = policy.Trust

	roster := map[string]bool{}
	var origin, host string
	rows, err := l.db.Pool.Query(ctx, `SELECT player_id::text, origin, COALESCE(host_player::text, '') FROM match_claim WHERE match_id = $1::uuid`, matchID.String())
	if err != nil {
		return out, fmt.Errorf("read roster: %w", err)
	}
	for rows.Next() {
		var p, o, h string
		if err := rows.Scan(&p, &o, &h); err != nil {
			rows.Close()
			return out, err
		}
		roster[p], origin = true, o
		if h != "" {
			host = h
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return out, err
	}

	counts := map[string]map[string]int64{}
	add := func(player, class string, n int64) {
		if counts[player] == nil {
			counts[player] = map[string]int64{}
		}
		counts[player][class] += n
	}

	switch {
	case len(roster) == 0:
		out.Skipped = "no roster"
	case origin != rules.TierP2PHost:
		out.Skipped = "not a p2p_host match"
	case !policy.Pays():
		out.Skipped = "economy.trust p2p_host trust is none"
	default:
		lines, err := l.p2pLines(ctx, matchID)
		if err != nil {
			return out, err
		}
		refused := ""
		// The host's outcome: what every player it marks present earns.
		if r := policy.Outcome; r != nil && host != "" {
			for _, ln := range lines {
				if ln.kind != "outcome" || ln.reporter != host || ln.role != "host" {
					continue
				}
				var o p2pOutcomeBody
				if json.Unmarshal(ln.body, &o) != nil {
					out.Ignored = append(out.Ignored, "outcome:"+ln.key+": unreadable")
					continue
				}
				if why, bad := r.Refused(o.Fields); bad {
					refused = "outcome field " + why
					break
				}
				if !r.Results[o.Result] {
					continue
				}
				classes := append([]string(nil), r.Classes...)
				if r.ClassesField != "" {
					for _, c := range strings.Split(o.Fields[r.ClassesField], ",") {
						if c = strings.TrimSpace(c); c != "" && r.Allowed(c) {
							classes = append(classes, c)
						} else if c != "" {
							out.Ignored = append(out.Ignored, "outcome class "+c+": not allowed")
						}
					}
				}
				if len(classes) > r.MaxClasses {
					classes = classes[:r.MaxClasses]
				}
				for _, p := range o.Participants {
					pid := strings.ToLower(p.PlayerID)
					if !p.Present || !roster[pid] {
						continue
					}
					for _, c := range classes {
						add(pid, c, 1)
					}
				}
			}
		}
		// Each believed reporter's own facts.
		perFact := map[string]int64{}
		for _, ln := range lines {
			if ln.kind != "fact" || !roster[ln.reporter] || !policy.BelievesFactsOf(ln.reporter == host) {
				continue
			}
			var f p2pFactBody
			if json.Unmarshal(ln.body, &f) != nil {
				continue
			}
			rule, ok := policy.Facts[f.Name]
			if !ok {
				continue
			}
			class, ok := rule.ResolveClass(f.Fields)
			if !ok {
				out.Ignored = append(out.Ignored, "fact "+ln.key+": class does not resolve")
				continue
			}
			n, ok := rule.FactCount(f.Fields)
			if !ok {
				out.Ignored = append(out.Ignored, "fact "+ln.key+": bad count")
				continue
			}
			k := ln.reporter + "|" + f.Name
			if rule.MaxPerMatch > 0 && perFact[k]+n > rule.MaxPerMatch {
				n = rule.MaxPerMatch - perFact[k]
			}
			if n <= 0 {
				continue
			}
			perFact[k] += n
			add(ln.reporter, class, n)
		}
		if refused != "" {
			out.Refused = refused
			counts = map[string]map[string]int64{}
		}
	}

	players := make([]string, 0, len(counts))
	for p := range counts {
		players = append(players, p)
	}
	sort.Strings(players)
	for _, p := range players {
		var lines []ledger.MatchReportLine
		for c, n := range counts[p] {
			if _, ok := set.Class(c); !ok {
				out.Ignored = append(out.Ignored, "class "+c+": not declared in economy.rules")
				continue
			}
			if n > 1_000_000 {
				n = 1_000_000
			}
			lines = append(lines, ledger.MatchReportLine{Class: c, Count: n})
		}
		sort.Slice(lines, func(i, j int) bool { return lines[i].Class < lines[j].Class })
		if len(lines) > 64 {
			lines = lines[:64]
		}
		if len(lines) == 0 {
			continue
		}
		pid, err := uuid.Parse(p)
		if err != nil {
			continue
		}
		res, err := l.reportPlayer(ctx, set, matchID, ledger.MatchReportPlayer{PlayerID: pid, Rewards: lines}, rules.TierP2PHost)
		if err != nil {
			return out, fmt.Errorf("pay %s: %w", p, err)
		}
		out.Players = append(out.Players, res)
	}

	body, _ := json.Marshal(out)
	if _, err := l.db.Pool.Exec(ctx, `INSERT INTO p2p_settlement (match_id, result) VALUES ($1::uuid, $2::jsonb) ON CONFLICT (match_id) DO NOTHING`,
		matchID.String(), string(body)); err != nil {
		return out, fmt.Errorf("record settlement: %w", err)
	}
	return out, nil
}

type p2pLine struct {
	reporter, key, role, kind string
	body                      json.RawMessage
}

func (l *Ledger) p2pLines(ctx context.Context, matchID uuid.UUID) ([]p2pLine, error) {
	rows, err := l.db.Pool.Query(ctx, `
		SELECT reporter::text, key, role, kind, body FROM p2p_report
		WHERE match_id = $1::uuid ORDER BY received_at, reporter, key`, matchID.String())
	if err != nil {
		return nil, fmt.Errorf("read reports: %w", err)
	}
	defer rows.Close()
	var out []p2pLine
	for rows.Next() {
		var ln p2pLine
		if err := rows.Scan(&ln.reporter, &ln.key, &ln.role, &ln.kind, &ln.body); err != nil {
			return nil, err
		}
		out = append(out, ln)
	}
	return out, rows.Err()
}

// PurgeStaleP2PReports deletes reports for matches no roster ever arrived for, older than age.
func (l *Ledger) PurgeStaleP2PReports(ctx context.Context, age time.Duration) (int64, error) {
	tag, err := l.db.Pool.Exec(ctx, `
		DELETE FROM p2p_report r WHERE r.received_at < now() - make_interval(secs => $1)
		AND NOT EXISTS (SELECT 1 FROM match_claim c WHERE c.match_id = r.match_id)`, age.Seconds())
	if err != nil {
		return 0, fmt.Errorf("purge p2p reports: %w", err)
	}
	return tag.RowsAffected(), nil
}
