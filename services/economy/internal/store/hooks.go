package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/hooks"
	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
)

// HookStore is the database side of hooks: the audit (hook_run), the recorded decisions a retry
// reuses, and the kill switch (hook_switch). It implements hooks.Store.
type HookStore struct {
	db *DB

	// The kill switch is read on every hook call, so it is cached for switchTTL. Switching a hook
	// off therefore takes effect on every copy of the service within that time, without a release.
	mu       sync.Mutex
	switches map[string]bool
	loadedAt time.Time
	now      func() time.Time
}

// switchTTL bounds how stale a copy's view of the kill switch may be.
const switchTTL = 2 * time.Second

// NewHookStore returns the hook store over db.
func NewHookStore(db *DB) *HookStore {
	return &HookStore{db: db, now: time.Now}
}

// Record appends one run.
func (h *HookStore) Record(ctx context.Context, r hooks.Run) error {
	var modified any
	if len(r.Modified) > 0 {
		modified = string(r.Modified)
	}
	_, err := h.db.Pool.Exec(ctx, `
		INSERT INTO hook_run (id, hook, point, player_id, idem_key, input_sha256, status, decision, applied,
		                      reason, modified, error, latency_ms, release, created_at)
		VALUES ($1::uuid, $2, $3, $4::uuid, $5, $6, $7, $8, $9, $10, $11::jsonb, $12, $13, $14, $15)`,
		r.ID.String(), r.Hook, string(r.Point), r.PlayerID.String(), r.Key, r.InputSHA256, r.Status, r.Decision,
		r.Applied, r.Reason, modified, r.Error, r.LatencyMS, r.Release, r.CreatedAt)
	if err != nil {
		return fmt.Errorf("record hook run: %w", err)
	}
	return nil
}

// Recorded returns the newest run of hook for (point, player, key) that carried a studio's
// decision (ok or reused).
func (h *HookStore) Recorded(ctx context.Context, hook string, point hooks.Point, player uuid.UUID, key string) (hooks.Run, bool, error) {
	runs, err := h.query(ctx, `
		WHERE hook = $1 AND point = $2 AND player_id = $3::uuid AND idem_key = $4 AND status IN ('ok', 'reused')
		ORDER BY created_at DESC LIMIT 1`, hook, string(point), player.String(), key)
	if err != nil || len(runs) == 0 {
		return hooks.Run{}, false, err
	}
	return runs[0], true, nil
}

// RecordedFor returns every recorded decision for one (player, key) at a point, keyed by hook: what
// a replay applies instead of calling the studio.
func (h *HookStore) RecordedFor(ctx context.Context, point hooks.Point, player uuid.UUID, key string) (map[string]hooks.Run, error) {
	runs, err := h.query(ctx, `
		WHERE point = $1 AND player_id = $2::uuid AND idem_key = $3 AND status IN ('ok', 'reused')
		ORDER BY created_at DESC`, string(point), player.String(), key)
	if err != nil {
		return nil, err
	}
	out := map[string]hooks.Run{}
	for _, r := range runs {
		if _, seen := out[r.Hook]; !seen {
			out[r.Hook] = r
		}
	}
	return out, nil
}

// Runs lists the newest runs, optionally of one hook, newest first.
func (h *HookStore) Runs(ctx context.Context, hook string, limit int) ([]hooks.Run, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if hook == "" {
		return h.query(ctx, `ORDER BY created_at DESC LIMIT $1`, limit)
	}
	return h.query(ctx, `WHERE hook = $1 ORDER BY created_at DESC LIMIT $2`, hook, limit)
}

func (h *HookStore) query(ctx context.Context, tail string, args ...any) ([]hooks.Run, error) {
	rows, err := h.db.Pool.Query(ctx, `
		SELECT id::text, hook, point, player_id::text, idem_key, input_sha256, status, decision, applied, reason,
		       COALESCE(modified::text, ''), error, latency_ms, release, created_at
		FROM hook_run `+tail, args...)
	if err != nil {
		return nil, fmt.Errorf("read hook runs: %w", err)
	}
	defer rows.Close()
	var out []hooks.Run
	for rows.Next() {
		var r hooks.Run
		var id, point, player, modified string
		if err := rows.Scan(&id, &r.Hook, &point, &player, &r.Key, &r.InputSHA256, &r.Status, &r.Decision, &r.Applied,
			&r.Reason, &modified, &r.Error, &r.LatencyMS, &r.Release, &r.CreatedAt); err != nil {
			return nil, fmt.Errorf("read hook run: %w", err)
		}
		r.Point = hooks.Point(point)
		if r.ID, err = uuid.Parse(id); err != nil {
			return nil, err
		}
		if r.PlayerID, err = uuid.Parse(player); err != nil {
			return nil, err
		}
		if modified != "" {
			r.Modified = json.RawMessage(modified)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Disabled reports whether hook is switched off, from a cache at most switchTTL old.
func (h *HookStore) Disabled(ctx context.Context, hook string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.switches == nil || h.now().Sub(h.loadedAt) > switchTTL {
		rows, err := h.db.Pool.Query(ctx, `SELECT hook, disabled FROM hook_switch`)
		if err != nil {
			return false, fmt.Errorf("read hook switches: %w", err)
		}
		m := map[string]bool{}
		for rows.Next() {
			var name string
			var off bool
			if err := rows.Scan(&name, &off); err != nil {
				rows.Close()
				return false, err
			}
			m[name] = off
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return false, err
		}
		h.switches, h.loadedAt = m, h.now()
	}
	return h.switches[hook], nil
}

// HookSwitch is one hook's kill-switch state.
type HookSwitch struct {
	Hook      string    `json:"hook"`
	Disabled  bool      `json:"disabled"`
	Reason    string    `json:"reason"`
	Actor     string    `json:"actor"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SetSwitch switches a hook off or back on, with who and why, and drops the cache so this copy sees
// it at once.
func (h *HookStore) SetSwitch(ctx context.Context, hook string, disabled bool, reason, actor string) (HookSwitch, error) {
	var sw HookSwitch
	err := h.db.Pool.QueryRow(ctx, `
		INSERT INTO hook_switch (hook, disabled, reason, actor) VALUES ($1, $2, $3, $4)
		ON CONFLICT (hook) DO UPDATE SET disabled = EXCLUDED.disabled, reason = EXCLUDED.reason,
		                                 actor = EXCLUDED.actor, updated_at = now()
		RETURNING hook, disabled, reason, actor, updated_at`, hook, disabled, reason, actor).
		Scan(&sw.Hook, &sw.Disabled, &sw.Reason, &sw.Actor, &sw.UpdatedAt)
	if err != nil {
		return HookSwitch{}, fmt.Errorf("set hook switch: %w", err)
	}
	h.mu.Lock()
	h.switches = nil
	h.mu.Unlock()
	return sw, nil
}

// Switches lists every switch row.
func (h *HookStore) Switches(ctx context.Context) ([]HookSwitch, error) {
	rows, err := h.db.Pool.Query(ctx, `SELECT hook, disabled, reason, actor, updated_at FROM hook_switch ORDER BY hook`)
	if err != nil {
		return nil, fmt.Errorf("read hook switches: %w", err)
	}
	defer rows.Close()
	var out []HookSwitch
	for rows.Next() {
		var sw HookSwitch
		if err := rows.Scan(&sw.Hook, &sw.Disabled, &sw.Reason, &sw.Actor, &sw.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, sw)
	}
	return out, rows.Err()
}

var _ hooks.Store = (*HookStore)(nil)

// WithHooks makes the ledger call the economy.hooks bindings at their points. Nil (the default)
// calls none, which is also what a set with no economy.hooks document does.
func (l *Ledger) WithHooks(r *hooks.Runner) *Ledger {
	l.hooks = r
	return l
}

// hookCall runs the bindings at a point and returns the outcome, or allow when there are none.
func (l *Ledger) hookCall(ctx context.Context, set *rules.Set, call hooks.Call) hooks.Outcome {
	if l.hooks == nil {
		return hooks.Outcome{Decision: hooks.Allow}
	}
	bindings := set.Hooks(call.Point)
	if len(bindings) == 0 {
		return hooks.Outcome{Decision: hooks.Allow}
	}
	call.Release = set.Release()
	out, _ := l.hooks.Do(ctx, bindings, call)
	return out
}

// grantHooks runs before_grant for a class payout and returns the class to pay: as configured, or
// lowered by a modify. A deny is returned as the refusal.
func (l *Ledger) grantHooks(ctx context.Context, set *rules.Set, playerID uuid.UUID, key string, class rules.RewardClass) (rules.RewardClass, error) {
	if l.hooks == nil || len(set.Hooks(hooks.BeforeGrant)) == 0 {
		return class, nil
	}
	out := l.hookCall(ctx, set, hooks.Call{Point: hooks.BeforeGrant, PlayerID: playerID, Key: key,
		Subject: hooks.Subject{Class: class.Name, Grants: amountsOf(class.Grants)}})
	return applyGrantOutcome(class, out)
}

// applyGrantOutcome applies a before_grant outcome to a class. It is shared by the live path and the
// replay, so the two cannot disagree about what a recorded decision means.
func applyGrantOutcome(class rules.RewardClass, out hooks.Outcome) (rules.RewardClass, error) {
	if err := out.Err(); err != nil {
		return rules.RewardClass{}, err
	}
	if out.Decision != hooks.Modify {
		return class, nil
	}
	lowered := map[string]int64{}
	for _, a := range out.Grants {
		lowered[a.Currency+"\x00"+a.Item] = a.Amount
	}
	var grants []rules.Granted
	for _, g := range class.Grants {
		amount := lowered[g.Currency+"\x00"+g.Item] // a grant the answer leaves out is paid as zero
		if amount > g.Amount {
			amount = g.Amount // the runner already refused this; kept as a second fence
		}
		if amount > 0 {
			grants = append(grants, rules.Granted{Currency: g.Currency, Item: g.Item, Amount: amount})
		}
	}
	if len(grants) == 0 {
		return rules.RewardClass{}, fmt.Errorf("%w: hook %q lowered the grant to nothing", hooks.ErrDenied, out.Hook)
	}
	return rules.RewardClass{Name: class.Name, Grants: grants}, nil
}

// matchHooks runs after_match_result for one player's lines and returns the lines to pay.
func (l *Ledger) matchHooks(ctx context.Context, set *rules.Set, matchID uuid.UUID, p ledger.MatchReportPlayer) ([]ledger.MatchReportLine, error) {
	if l.hooks == nil || len(set.Hooks(hooks.AfterMatchResult)) == 0 {
		return p.Rewards, nil
	}
	lines := make([]hooks.Line, 0, len(p.Rewards))
	for _, r := range p.Rewards {
		lines = append(lines, hooks.Line{Class: r.Class, Count: r.Count})
	}
	out := l.hookCall(ctx, set, hooks.Call{Point: hooks.AfterMatchResult, PlayerID: p.PlayerID, Key: matchID.String(),
		Subject: hooks.Subject{MatchID: matchID.String(), Lines: lines}})
	return applyMatchOutcome(p.Rewards, out)
}

func applyMatchOutcome(rewards []ledger.MatchReportLine, out hooks.Outcome) ([]ledger.MatchReportLine, error) {
	if err := out.Err(); err != nil {
		return nil, err
	}
	if out.Decision != hooks.Modify {
		return rewards, nil
	}
	lowered := map[string]int64{}
	for _, l := range out.Lines {
		lowered[l.Class] = l.Count
	}
	var lines []ledger.MatchReportLine
	for _, r := range rewards {
		n := min(lowered[r.Class], r.Count)
		if n > 0 {
			lines = append(lines, ledger.MatchReportLine{Class: r.Class, Count: n})
		}
	}
	return lines, nil
}

func amountsOf(grants []rules.Granted) []hooks.Amount {
	out := make([]hooks.Amount, 0, len(grants))
	for _, g := range grants {
		out = append(out, hooks.Amount{Currency: g.Currency, Item: g.Item, Amount: g.Amount})
	}
	return out
}

// hookRefusal names a match report refusal for a hook error.
func hookRefusal(err error) (code string, retryable bool, ok bool) {
	switch {
	case errors.Is(err, hooks.ErrDenied):
		return "hook_denied", false, true
	case errors.Is(err, hooks.ErrUnavailable):
		return "hook_unavailable", true, true
	}
	return "", false, false
}

// spendHooks runs before_spend for a gacha roll. A roll by payment names the pool its payment
// matches now, so a binding's match list sees the same pool the roll will resolve.
func (l *Ledger) spendHooks(ctx context.Context, set *rules.Set, req ledger.RollRequest, pool rules.Pool) error {
	if l.hooks == nil || len(set.Hooks(hooks.BeforeSpend)) == 0 {
		return nil
	}
	subject := hooks.Subject{Pool: pool.ID, Quantity: req.Count}
	if req.PoolID == "" {
		payment := make([]rules.Granted, 0, len(req.Payment))
		for _, e := range req.Payment {
			payment = append(payment, rules.Granted{Currency: e.Currency, Item: e.Item, Amount: e.Amount})
		}
		if matched, ok := set.PoolForPayment(payment, l.now()); ok {
			subject.Pool = matched.ID
		}
		subject.Cost = amountsOf(payment)
	} else {
		subject.Cost = amountsOf(pool.PriceOf(req.Count))
	}
	return l.hookCall(ctx, set, hooks.Call{Point: hooks.BeforeSpend, PlayerID: req.PlayerID, Key: req.Key, Subject: subject}).Err()
}
