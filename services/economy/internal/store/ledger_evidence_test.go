package store_test

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"os"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/ledger"
	"github.com/otomo-live/otomo/services/economy/internal/metrics"
	"github.com/otomo-live/otomo/services/economy/internal/reconciler"
	"github.com/otomo-live/otomo/services/economy/internal/rules"
	"github.com/otomo-live/otomo/services/economy/internal/store"
	"github.com/otomo-live/otomo/services/economy/internal/store/testdb"
)

// TestEvidenceLoad produces the numbers recorded in docs/evidence/m2-economy.md. It
// is skipped unless ECONOMY_EVIDENCE=1, because it is a measurement and not a check, and it
// truncates the test database like every other store test.
//
//	ECONOMY_EVIDENCE=1 ECONOMY_TEST_DATABASE_URL=postgres://... \
//	  go test ./internal/store -run TestEvidenceLoad -v -count=1 -timeout 30m
//
// Knobs (all optional): ECONOMY_EVIDENCE_SEED (default 20261106), _PLAYERS (1000), _OPS (30000),
// _HOT_OPS (6000), _CONNS (16; also the number of concurrent workers).
//
// What it does, in order, against the real Postgres:
//  1. seeds PLAYERS players (a coin grant and 20 tickets bought through the shop each);
//  2. runs OPS randomly chosen operations (grant, loot, purchase, roll, spend) over uniformly
//     chosen players with CONNS workers, timing each call;
//  3. runs HOT_OPS operations over 10 players only, to show contention on a hot balance;
//  4. checks the ledger invariants, then runs the reconciler job and expects zero drift;
//  5. corrupts one cached balance, runs the job again and expects exactly that account.
//
// The operations of a phase are a pure function of the seed; their latencies are the machine's.
func TestEvidenceLoad(t *testing.T) {
	if os.Getenv("ECONOMY_EVIDENCE") != "1" {
		t.Skip("set ECONOMY_EVIDENCE=1 to run the evidence measurement")
	}
	envInt := func(name string, def int) int {
		if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
			return v
		}
		return def
	}
	seed := int64(envInt("ECONOMY_EVIDENCE_SEED", 20261106))
	players := envInt("ECONOMY_EVIDENCE_PLAYERS", 1000)
	ops := envInt("ECONOMY_EVIDENCE_OPS", 30000)
	hotOps := envInt("ECONOMY_EVIDENCE_HOT_OPS", 6000)
	conns := envInt("ECONOMY_EVIDENCE_CONNS", 16)

	url := testdb.URL(t)
	migrated, ctx := testdb.Open(t) // applies the migrations
	testdb.Truncate(t, migrated, ctx)
	db, err := store.NewPool(ctx, url, int32(conns))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	set, err := rules.Load(map[string][]byte{
		rules.NamespaceRules: []byte(invRulesDoc),
		rules.NamespaceShop:  []byte(invShopDoc),
		rules.NamespaceGacha: []byte(invGachaDoc),
	}, "1", "config")
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(seed))
	var rngMu sync.Mutex
	l := store.NewLedger(db, func() *rules.Set { return set }, nil).WithDrawSource(func(n int64) int64 {
		rngMu.Lock()
		defer rngMu.Unlock()
		return rng.Int63n(n)
	})
	e := &econ{db: db, ctx: ctx, ledger: l}

	t.Logf("EVIDENCE seed=%d players=%d ops=%d hot_ops=%d conns=%d workers=%d", seed, players, ops, hotOps, conns, conns)

	ids := make([]uuid.UUID, players)
	for i := range ids {
		ids[i] = uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1))
	}

	// 1. Seed.
	seedStart := time.Now()
	runParallel(conns, players, func(i int) {
		e.fund(t, ids[i], 1)
		if _, err := l.Purchase(ctx, ledger.PurchaseRequest{PlayerID: ids[i], OfferID: "ticket.one", Quantity: 20, Key: "tickets"}); err != nil {
			t.Errorf("seed purchase: %v", err)
		}
	})
	t.Logf("EVIDENCE seeded %d players in %s", players, time.Since(seedStart).Round(time.Millisecond))

	// 2 and 3. The workloads.
	evidencePhase(t, e, rand.New(rand.NewSource(seed+1)), "uniform", ids, ops, conns)
	evidencePhase(t, e, rand.New(rand.NewSource(seed+2)), "hot10", ids[:10], hotOps, conns)

	// 4. Soundness and a clean reconciliation.
	e.assertLedgerSound(t, "after the evidence load")
	reg := prometheus.NewRegistry()
	m := metrics.New()
	reg.MustRegister(m.Collectors()...)
	job := &reconciler.Job{Source: db, Recorder: m, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	accounts := e.count(t, `SELECT count(*) FROM ledger_account`)
	entries := e.count(t, `SELECT count(*) FROM ledger_entry`)
	txns := e.count(t, `SELECT count(DISTINCT txn_id) FROM ledger_entry`)
	var passes []time.Duration
	var checked int
	for i := 0; i < 7; i++ {
		start := time.Now()
		report, err := job.RunOnce(ctx)
		passes = append(passes, time.Since(start))
		if err != nil {
			t.Fatal(err)
		}
		if len(report.Imbalances) != 0 {
			t.Fatalf("drift on a sound ledger: %+v", report.Imbalances)
		}
		checked = int(report.Checked)
	}
	sort.Slice(passes, func(a, b int) bool { return passes[a] < passes[b] })
	t.Logf("EVIDENCE ledger accounts=%d entries=%d transactions=%d", accounts, entries, txns)
	t.Logf("EVIDENCE reconcile clean: checked=%d drift=0 runs=7 min=%s median=%s max=%s",
		checked, passes[0].Round(time.Millisecond), passes[len(passes)/2].Round(time.Millisecond), passes[len(passes)-1].Round(time.Millisecond))

	// 5. Corrupt one cached balance and find it.
	victim := ids[rand.New(rand.NewSource(seed+3)).Intn(len(ids))]
	var accountText string
	var before int64
	if err := db.Pool.QueryRow(ctx, `
		SELECT a.id::text, b.balance FROM ledger_account a JOIN ledger_balance b ON b.account_id = a.id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid AND a.currency = 'coin'`, victim.String()).Scan(&accountText, &before); err != nil {
		t.Fatal(err)
	}
	account := uuid.MustParse(accountText)
	const nudge = 7
	if _, err := db.Pool.Exec(ctx, `UPDATE ledger_balance SET balance = balance + $2 WHERE account_id = $1::uuid`, account.String(), nudge); err != nil {
		t.Fatal(err)
	}
	report, err := job.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Imbalances) != 1 {
		t.Fatalf("reconcile found %d imbalances after corrupting one balance, want exactly 1: %+v", len(report.Imbalances), report.Imbalances)
	}
	im := report.Imbalances[0]
	if im.AccountID != account || im.Cached != before+nudge || im.Entries != before {
		t.Fatalf("reconcile named %+v, want account %s cached %d entries %d", im, account, before+nudge, before)
	}
	t.Logf("EVIDENCE reconcile corrupted: player=%s account=%s cached=%d entries=%d -> detected exactly 1 of %d accounts", victim, im.AccountID, im.Cached, im.Entries, report.Checked)
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		switch f.GetName() {
		case "economy_ledger_imbalance", "economy_reconcile_accounts_checked", "economy_reconcile_duration_seconds":
			t.Logf("EVIDENCE metric %s = %g", f.GetName(), f.GetMetric()[0].GetGauge().GetValue())
		case "economy_reconcile_runs_total":
			for _, mm := range f.GetMetric() {
				t.Logf("EVIDENCE metric %s{result=%q} = %g", f.GetName(), mm.GetLabel()[0].GetValue(), mm.GetCounter().GetValue())
			}
		}
	}
}

type evidenceSample struct {
	kind    string
	took    time.Duration
	refused bool
}

// evidencePhase runs n operations over the given players and prints the numbers.
func evidencePhase(t *testing.T, e *econ, rng *rand.Rand, name string, players []uuid.UUID, n, workers int) {
	t.Helper()
	type job struct {
		kind   string
		player uuid.UUID
		key    string
		match  uuid.UUID
		amount int64
	}
	jobs := make([]job, n)
	var loots []store.MatchClaim
	for i := range jobs {
		p := players[rng.Intn(len(players))]
		j := job{player: p, key: fmt.Sprintf("%s-%d", name, i)}
		switch x := rng.Intn(100); {
		case x < 25:
			j.kind = "grant"
		case x < 50:
			j.kind = "loot"
			j.match = uuid.MustParse(fmt.Sprintf("%08x-0000-4000-9000-%012x", len(name), i+1))
			loots = append(loots, store.MatchClaim{MatchID: j.match, PlayerID: p, Source: "evidence"})
			j.key = j.match.String()
		case x < 70:
			j.kind = "purchase"
		case x < 95:
			j.kind = "roll"
		default:
			j.kind = "spend"
			j.amount = 1 + rng.Int63n(50)
		}
		jobs[i] = j
	}
	// The platform records matches before their loot is claimed; that is not what is timed.
	runParallel(workers, len(loots), func(i int) {
		if err := e.db.ObserveMatch(e.ctx, loots[i]); err != nil {
			t.Errorf("observe: %v", err)
		}
	})

	samples := make([]evidenceSample, n)
	start := time.Now()
	runParallel(workers, n, func(i int) {
		j := jobs[i]
		begin := time.Now()
		var err error
		switch j.kind {
		case "grant":
			_, err = e.ledger.Grant(e.ctx, ledger.GrantRequest{PlayerID: j.player, Key: j.key, Op: ledger.OpGrant, Reason: "evidence", Class: "match.default"})
		case "loot":
			_, err = e.ledger.Grant(e.ctx, ledger.GrantRequest{PlayerID: j.player, Key: j.key, Op: ledger.OpLoot, Reason: "match_reward", Ref: j.key, Class: "loot.small", MatchID: j.match})
		case "purchase":
			_, err = e.ledger.Purchase(e.ctx, ledger.PurchaseRequest{PlayerID: j.player, OfferID: "ticket.one", Quantity: 1, Key: j.key})
		case "roll":
			_, err = e.ledger.Roll(e.ctx, ledger.RollRequest{PlayerID: j.player, PoolID: "gem", Count: 1, Key: j.key})
		case "spend":
			_, err = e.ledger.SpendDebit(e.ctx, ledger.SpendRequest{PlayerID: j.player, Key: j.key, Reason: "evidence", Costs: []ledger.Cost{{Currency: "coin", Amount: j.amount}}})
		}
		s := evidenceSample{kind: j.kind, took: time.Since(begin)}
		if errors.Is(err, ledger.ErrInsufficientFunds) {
			s.refused = true
		} else if err != nil {
			t.Errorf("%s %s: %v", j.kind, j.key, err)
		}
		samples[i] = s
	})
	wall := time.Since(start)

	t.Logf("EVIDENCE phase=%s players=%d ops=%d workers=%d wall=%s throughput=%.0f ops/s", name, len(players), n, workers, wall.Round(time.Millisecond), float64(n)/wall.Seconds())
	pct := func(d []time.Duration, p float64) time.Duration { return d[int(float64(len(d)-1)*p)] }
	line := func(label string, ds []time.Duration, refused int) {
		sort.Slice(ds, func(a, b int) bool { return ds[a] < ds[b] })
		t.Logf("EVIDENCE   %-9s n=%-6d refused=%-5d p50=%-8s p95=%-8s p99=%-8s max=%s", label, len(ds), refused,
			pct(ds, 0.50).Round(10*time.Microsecond), pct(ds, 0.95).Round(10*time.Microsecond), pct(ds, 0.99).Round(10*time.Microsecond), ds[len(ds)-1].Round(10*time.Microsecond))
	}
	var all []time.Duration
	refusedAll := 0
	for _, kind := range []string{"grant", "loot", "purchase", "roll", "spend"} {
		var ds []time.Duration
		refused := 0
		for _, s := range samples {
			if s.kind == kind {
				ds = append(ds, s.took)
				if s.refused {
					refused++
				}
			}
		}
		if len(ds) > 0 {
			line(kind, ds, refused)
		}
		all = append(all, ds...)
		refusedAll += refused
	}
	line("all", all, refusedAll)
}

// runParallel runs fn(0..n-1) on `workers` goroutines.
func runParallel(workers, n int, fn func(i int)) {
	work := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range work {
				fn(i)
			}
		}()
	}
	for i := 0; i < n; i++ {
		work <- i
	}
	close(work)
	wg.Wait()
}
