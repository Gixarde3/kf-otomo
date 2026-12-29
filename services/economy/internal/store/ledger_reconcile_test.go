package store_test

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/metrics"
	"github.com/otomo-live/otomo/services/economy/internal/reconciler"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// The reconciler job and the metrics the store emits, against Postgres and
// the real collectors. The evidence test measures the same job under load but only runs on
// request; these run with every `go test`, and cover the newer payout paths (match reports and
// the economy.trust gate) as well as the older ones.

// metricsEcon is two ledgers on one truncated database that share one set of collectors: one
// under the money, shop and gacha documents and one under the trust documents, so every payout
// path writes the same journal.
type metricsEcon struct {
	money, trust *econ
	m            *metrics.Ledger
	reg          *prometheus.Registry
}

func newMetricsEcon(t testing.TB) *metricsEcon {
	t.Helper()
	db, ctx := testdb.Open(t)
	testdb.Truncate(t, db, ctx)
	m := metrics.New()
	reg := prometheus.NewRegistry()
	reg.MustRegister(m.Collectors()...)
	build := func(docs map[string][]byte) *econ {
		set, err := rules.Load(docs, "1", "config")
		if err != nil {
			t.Fatalf("rules.Load: %v", err)
		}
		return &econ{db: db, ctx: ctx, ledger: store.NewLedger(db, func() *rules.Set { return set }, m)}
	}
	return &metricsEcon{
		m: m, reg: reg,
		money: build(map[string][]byte{
			rules.NamespaceRules: []byte(invRulesDoc),
			rules.NamespaceShop:  []byte(invShopDoc),
			rules.NamespaceGacha: []byte(invGachaDoc),
		}),
		trust: build(map[string][]byte{
			rules.NamespaceRules: []byte(trustTestRules),
			rules.NamespaceTrust: []byte(trustEnforceDoc),
		}),
	}
}

// sample reads one series (0 when it does not exist yet); labels are name, value pairs.
func (x *metricsEcon) sample(t testing.TB, name string, labels ...string) float64 {
	t.Helper()
	families, err := x.reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
	next:
		for _, mm := range f.GetMetric() {
			for i := 0; i+1 < len(labels); i += 2 {
				found := false
				for _, l := range mm.GetLabel() {
					if l.GetName() == labels[i] && l.GetValue() == labels[i+1] {
						found = true
					}
				}
				if !found {
					continue next
				}
			}
			if f.GetType() == dto.MetricType_COUNTER {
				return mm.GetCounter().GetValue()
			}
			return mm.GetGauge().GetValue()
		}
	}
	return 0
}

// seed drives every payout path for each player: a bank grant, shop purchases, gacha rolls, a
// loot payout and a spend through the money ledger; and, for other players, an observed match
// report, its replay and a gated grant through the trust ledger.
func (x *metricsEcon) seed(t testing.TB, players int) {
	t.Helper()
	for p := 0; p < players; p++ {
		id := uuid.New()
		x.money.ticketsFor(t, id, 6)
		if _, err := x.money.ledger.Roll(x.money.ctx, ledger.RollRequest{PlayerID: id, PoolID: "gem", Count: 5, Key: "roll"}); err != nil {
			t.Fatalf("roll: %v", err)
		}
		lootMatch := uuid.New()
		x.money.observe(t, lootMatch, id, "")
		if _, err := x.money.loot(id, lootMatch); err != nil {
			t.Fatalf("loot: %v", err)
		}
		if _, err := x.money.ledger.SpendDebit(x.money.ctx, ledger.SpendRequest{PlayerID: id, Key: "spend", Reason: "test",
			Costs: []ledger.Cost{{Currency: "coin", Amount: 10}}}); err != nil {
			t.Fatalf("spend: %v", err)
		}
	}
	for p := 0; p < players; p++ {
		id, match := uuid.New(), uuid.New()
		x.trust.observe(t, match, id, "")
		req := report(match, id, line("mission.single", 1), line("loot.a", 20), line("match.default", 1))
		for range 2 { // the second is a replay and moves nothing
			res, err := x.trust.ledger.ReportMatch(x.trust.ctx, req)
			one(t, res, err)
		}
		if _, err := x.trust.ledger.Grant(x.trust.ctx, ledger.GrantRequest{PlayerID: id, Key: "gated", Op: ledger.OpGrant,
			Reason: "t", Class: "match.default", Gated: true}); err != nil && !errors.Is(err, ledger.ErrRewardBudgetExceeded) {
			t.Fatalf("gated grant: %v", err)
		}
	}
}

func (x *metricsEcon) job(src reconciler.Source, now func() time.Time) *reconciler.Job {
	return &reconciler.Job{Source: src, Recorder: x.m, Now: now, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// TestReconcilerJobOnTheSeededLedger: the drift is zero on a ledger written by every payout
// path and the published gauge says so; each way of making the cache disagree (raised, lowered,
// row gone) is found and counted, held through a failed pass, and cleared by a repair.
func TestReconcilerJobOnTheSeededLedger(t *testing.T) {
	x := newMetricsEcon(t)
	x.seed(t, 12)
	db, ctx := x.money.db, x.money.ctx
	x.money.assertLedgerSound(t, "after seeding every path")
	if n := x.money.count(t, `SELECT count(*) FROM match_report`); n == 0 {
		t.Fatal("the seed never reached the match-report path")
	}
	if n := x.money.count(t, `SELECT count(*) FROM reward_budget`); n == 0 {
		t.Fatal("the seed never reached the reward budget")
	}

	clock := time.Unix(1_800_000_000, 0)
	tick := func() time.Time { clock = clock.Add(time.Minute); return clock }
	job := x.job(db, tick)
	x.m.ReconcileInterval(time.Hour)

	// 1. A clean pass: zero drift on a non-empty ledger, and the metrics say "checked, clean".
	rep, err := job.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	accounts := x.money.count(t, `SELECT count(*) FROM ledger_account`)
	if len(rep.Imbalances) != 0 || rep.Checked != accounts || accounts < 20 {
		t.Fatalf("clean pass: drift=%v checked=%d accounts=%d", rep.Imbalances, rep.Checked, accounts)
	}
	if got := x.sample(t, "economy_ledger_imbalance"); got != 0 {
		t.Errorf("economy_ledger_imbalance = %v on a sound ledger", got)
	}
	if got := x.sample(t, "economy_reconcile_accounts_checked"); got != float64(accounts) {
		t.Errorf("economy_reconcile_accounts_checked = %v, want %d", got, accounts)
	}
	if x.sample(t, "economy_reconcile_runs_total", "result", "ok") != 1 ||
		x.sample(t, "economy_reconcile_runs_total", "result", "drift") != 0 ||
		x.sample(t, "economy_reconcile_runs_total", "result", "failed") != 0 {
		t.Error("run counters after one clean pass should be ok=1 drift=0 failed=0")
	}

	// 2. Corrupt three distinct accounts three different ways.
	var victims []uuid.UUID
	rows, err := db.Pool.Query(ctx, `SELECT id::text FROM ledger_account WHERE owner_kind = 'player' AND currency = 'coin' ORDER BY id LIMIT 3`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		victims = append(victims, uuid.MustParse(s))
	}
	rows.Close()
	if len(victims) != 3 {
		t.Fatalf("found %d player coin accounts, want 3", len(victims))
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE ledger_balance SET balance = balance + 7 WHERE account_id = $1::uuid`, victims[0].String())
	exec(`UPDATE ledger_balance SET balance = balance - 1 WHERE account_id = $1::uuid`, victims[1].String())
	exec(`DELETE FROM ledger_balance WHERE account_id = $1::uuid`, victims[2].String())

	rep, err = job.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[uuid.UUID]bool{}
	for _, im := range rep.Imbalances {
		got[im.AccountID] = true
	}
	if len(rep.Imbalances) != 3 || !got[victims[0]] || !got[victims[1]] || !got[victims[2]] {
		t.Fatalf("drift named %+v, want exactly accounts %v", rep.Imbalances, victims)
	}
	if v := x.sample(t, "economy_ledger_imbalance"); v != 3 {
		t.Errorf("economy_ledger_imbalance = %v, want 3", v)
	}
	if x.sample(t, "economy_reconcile_runs_total", "result", "drift") != 1 {
		t.Error("the drift run was not counted")
	}

	// 3. A pass that fails (closed pool) is counted, and leaves the standing drift on the gauge.
	broken, err := store.NewPool(ctx, testdb.URL(t), 1)
	if err != nil {
		t.Fatal(err)
	}
	broken.Close()
	if _, err := x.job(broken, tick).RunOnce(ctx); err == nil {
		t.Fatal("a pass on a closed pool reported success")
	}
	if x.sample(t, "economy_reconcile_runs_total", "result", "failed") != 1 {
		t.Error("the failed pass was not counted")
	}
	if v := x.sample(t, "economy_ledger_imbalance"); v != 3 {
		t.Errorf("a failed pass moved economy_ledger_imbalance to %v, want it held at 3", v)
	}
	if last, ok := x.sample(t, "economy_reconcile_last_run_timestamp_seconds"), x.sample(t, "economy_reconcile_last_success_timestamp_seconds"); last <= ok {
		t.Errorf("last run %v is not after last success %v: the EconomyReconcileFailing condition would not hold", last, ok)
	}

	// 4. Repair (cache := entries, restoring the dropped row) and the next pass reads zero.
	exec(`INSERT INTO ledger_balance (account_id, balance)
	      SELECT a.id, COALESCE((SELECT SUM(delta) FROM ledger_entry e WHERE e.account_id = a.id), 0)
	      FROM ledger_account a WHERE a.id = $1::uuid`, victims[2].String())
	exec(`UPDATE ledger_balance b SET balance = COALESCE((SELECT SUM(delta) FROM ledger_entry e WHERE e.account_id = b.account_id), 0)
	      WHERE b.account_id = ANY($1::uuid[])`, []string{victims[0].String(), victims[1].String()})
	rep, err = job.RunOnce(ctx)
	if err != nil || len(rep.Imbalances) != 0 {
		t.Fatalf("after repair: err=%v drift=%+v", err, rep.Imbalances)
	}
	if v := x.sample(t, "economy_ledger_imbalance"); v != 0 {
		t.Errorf("economy_ledger_imbalance = %v after the repair, want 0", v)
	}
	x.money.assertLedgerSound(t, "after the repair")
}

// TestStoreEmitsGrantAndSpendFailureMetrics: applied, replayed and refused grants, refused
// payouts under economy.trust, and refused debits (spend, purchase, roll) each move the series
// documented for them, by exactly the amount the calls account for.
func TestStoreEmitsGrantAndSpendFailureMetrics(t *testing.T) {
	x := newMetricsEcon(t)
	player := uuid.New()
	grant := func(e *econ, key, class string, gated bool) error {
		_, err := e.ledger.Grant(e.ctx, ledger.GrantRequest{PlayerID: player, Key: key, Op: ledger.OpGrant, Reason: "t", Class: class, Gated: gated})
		return err
	}
	grants := func(result string) float64 { return x.sample(t, "economy_grants_total", "result", result) }

	// Grants: applied, replayed, refused (unknown class), refused (platform ceiling).
	applied, replayed, refused := grants("applied"), grants("replayed"), grants("refused")
	if err := grant(x.money, "bank", "test.bank", false); err != nil {
		t.Fatal(err)
	}
	if err := grant(x.money, "bank", "test.bank", false); err != nil { // same key: replay
		t.Fatal(err)
	}
	if err := grant(x.money, "nope", "no.such.class", false); !errors.Is(err, ledger.ErrUnknownRewardClass) {
		t.Fatalf("unknown class: %v", err)
	}
	banker := uuid.New() // trust rules: a 1000 coin/24h ceiling per player, gold.bar pays 400
	for i := 0; i < 3; i++ {
		_, err := x.trust.ledger.Grant(x.trust.ctx, ledger.GrantRequest{PlayerID: banker, Key: fmt.Sprintf("bar-%d", i),
			Op: ledger.OpGrant, Reason: "t", Class: "gold.bar"})
		if i < 2 && err != nil {
			t.Fatalf("gold.bar %d: %v", i, err)
		}
		if i == 2 && !errors.Is(err, ledger.ErrBudgetExceeded) {
			t.Fatalf("third gold.bar: %v, want the ceiling", err)
		}
	}
	if d := grants("applied") - applied; d != 3 {
		t.Errorf("applied grants +%v, want 3", d)
	}
	if d := grants("replayed") - replayed; d != 1 {
		t.Errorf("replayed grants +%v, want 1", d)
	}
	if d := grants("refused") - refused; d != 2 {
		t.Errorf("refused grants +%v, want 2 (unknown class, ceiling)", d)
	}

	// A gated grant of a class economy.trust does not list for the grant route is refused, and the
	// violation counted in enforce mode.
	refused = grants("refused")
	viol := func() float64 {
		return x.sample(t, "economy_trust_violations_total", "route", "grants", "check", "grant_route", "mode", "enforce")
	}
	before := viol()
	if err := grant(x.trust, "kit", "mission.single", true); err == nil {
		t.Fatal("a gated grant of a class off the grant route was paid")
	}
	if d := grants("refused") - refused; d != 1 {
		t.Errorf("gated refusal moved refused by %v, want 1", d)
	}
	if d := viol() - before; d != 1 {
		t.Errorf("grant_route violation +%v, want 1", d)
	}

	// Debits: a spend, a purchase and a roll the balance cannot pay.
	short := func(currency string) float64 { return x.sample(t, "economy_insufficient_total", "currency", currency) }
	coin, ticket := short("coin"), short("ticket")
	broke := uuid.New()
	if _, err := x.money.ledger.SpendDebit(x.money.ctx, ledger.SpendRequest{PlayerID: broke, Key: "s", Reason: "t",
		Costs: []ledger.Cost{{Currency: "coin", Amount: 1}}}); !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("spend: %v", err)
	}
	if _, err := x.money.ledger.Purchase(x.money.ctx, ledger.PurchaseRequest{PlayerID: broke, OfferID: "ticket.one", Quantity: 1, Key: "p"}); !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("purchase: %v", err)
	}
	if _, err := x.money.ledger.Roll(x.money.ctx, ledger.RollRequest{PlayerID: broke, PoolID: "gem", Count: 1, Key: "r"}); !errors.Is(err, ledger.ErrInsufficientFunds) {
		t.Fatalf("roll: %v", err)
	}
	if d := short("coin") - coin; d != 2 {
		t.Errorf("insufficient coin +%v, want 2 (spend, purchase)", d)
	}
	if d := short("ticket") - ticket; d != 1 {
		t.Errorf("insufficient ticket +%v, want 1 (roll)", d)
	}
	// Refused debits write nothing, so the books are still sound.
	x.money.assertLedgerSound(t, "after refused debits")
}
