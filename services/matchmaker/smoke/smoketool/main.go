// Command smoketool is the stand-in half of the matchmaker stack test (smoke/stack.sh):
// the pieces of a deployment the test does not run for real, and the checks it
// makes against the databases afterwards.
//
//	smoketool mkdb <postgres-url> <name>...            drop and create fresh databases
//	smoketool dropdb <postgres-url> <name>...          drop them again
//	smoketool patch <addr> <rules.json>                serve matchmaking.rules as Patch would
//	smoketool fleet <addr> <allocator-url> <key> <n>   n game servers that register and heartbeat
//	smoketool proxy <addr> <allocator-url> <signal>    the Allocator, behind a delay the test sets
//	smoketool invariants <matchmaker-url> <allocator-url>   03-matchmaker §12 steps 4 and 6
//
// Nothing here is shipped. It is a test fixture with a main, beside session/smoke/keygen.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	args := os.Args[2:]
	var err error
	switch os.Args[1] {
	case "mkdb":
		err = mkdb(args, true)
	case "dropdb":
		err = mkdb(args, false)
	case "patch":
		err = patch(args)
	case "fleet":
		err = fleet(args)
	case "proxy":
		err = proxy(args)
	case "invariants":
		err = invariants(args)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "smoketool:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: smoketool mkdb|dropdb|patch|fleet|proxy|invariants ... (see the package comment)")
	os.Exit(2)
}

// stopContext ends on SIGINT or SIGTERM, which is how stack.sh stops a stand-in.
func stopContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// serve runs h on addr until the process is told to stop.
func serve(addr string, h http.Handler) error {
	ctx, stop := stopContext()
	defer stop()
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return srv.Shutdown(shut)
	case err := <-errc:
		return err
	}
}

// mkdb drops each named database and, with create, makes it again, so every run starts from
// empty schemas and leaves nothing behind: CI's Postgres is a small tmpfs.
func mkdb(args []string, create bool) error {
	if len(args) < 2 {
		return fmt.Errorf("mkdb <postgres-url> <name>...")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, args[0])
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer conn.Close(ctx)
	for _, name := range args[1:] {
		ident := pgx.Identifier{name}.Sanitize()
		if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+ident+" WITH (FORCE)"); err != nil {
			return fmt.Errorf("drop %s: %w", name, err)
		}
		if !create {
			continue
		}
		if _, err := conn.Exec(ctx, "CREATE DATABASE "+ident); err != nil {
			return fmt.Errorf("create %s: %w", name, err)
		}
	}
	return nil
}

// patch serves one release whose server manifest names matchmaking.rules, and the blob it
// points at: the two reads the matchmaker's rules loader makes (internal/rules).
func patch(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("patch <addr> <rules.json>")
	}
	doc, err := os.ReadFile(args[1])
	if err != nil {
		return err
	}
	sum := sha256.Sum256(doc)
	sha := hex.EncodeToString(sum[:])
	manifest, _ := json.Marshal(map[string]any{
		"release_id": 1,
		"config":     map[string]any{"matchmaking.rules": map[string]string{"sha256": sha}},
	})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /internal/patch/server-manifest/{channel}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `"`+sha+`"`)
		_, _ = w.Write(manifest)
	})
	mux.HandleFunc("GET /internal/patch/blob/{sha}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("sha") != sha {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(doc)
	})
	return serve(args[0], mux)
}

// fleet registers n game servers with the Allocator and keeps them alive, as a game server
// binary would (the Allocator README's game-server registry). Each heartbeat that answers an
// allocation reports its players connected, which makes it active; after the hold the server
// ends it. A hold of 0 never ends one: the test ends it itself. The hold is set at run time on
// the control listener (POST /hold?d=4s), so one fleet serves every phase.
func fleet(args []string) error {
	if len(args) != 4 {
		return fmt.Errorf("fleet <control-addr> <allocator-url> <gameserver-key-file> <n>")
	}
	key, err := readKey(args[2])
	if err != nil {
		return err
	}
	n, err := strconv.Atoi(args[3])
	if err != nil || n < 1 {
		return fmt.Errorf("fleet size %q", args[3])
	}
	base := strings.TrimRight(args[1], "/")
	client := &http.Client{Timeout: 5 * time.Second}
	call := func(path string, body any) (int, []byte, error) {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, base+path, strings.NewReader(string(raw)))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out, nil
	}

	var hold atomic.Int64 // nanoseconds; 0 means never end
	var ended atomic.Int64
	for i := 1; i <= n; i++ {
		id := fmt.Sprintf("gs-%03d", i)
		status, body, err := call("/internal/servers/register", map[string]any{
			"server_id": id, "internal_addr": fmt.Sprintf("127.0.0.1:%d", 40000+i), "capacity": 2,
		})
		if err != nil || status != http.StatusNoContent {
			return fmt.Errorf("register %s: %d %s %v", id, status, body, err)
		}
	}

	ctx, stop := stopContext()
	defer stop()
	var wg sync.WaitGroup
	for i := 1; i <= n; i++ {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			var current string
			var since time.Time
			tick := time.NewTicker(time.Second)
			defer tick.Stop()
			for {
				players := 0
				if current != "" {
					players = 2
				}
				status, body, err := call("/internal/servers/"+id+"/heartbeat", map[string]int{"players_connected": players})
				if err == nil && status == http.StatusOK {
					var hb struct {
						Allocation *struct {
							AllocationID string `json:"allocation_id"`
						} `json:"allocation"`
					}
					_ = json.Unmarshal(body, &hb)
					switch {
					case hb.Allocation == nil:
						current = ""
					case hb.Allocation.AllocationID != current:
						current, since = hb.Allocation.AllocationID, time.Now()
					}
				}
				if h := time.Duration(hold.Load()); current != "" && h > 0 && time.Since(since) >= h {
					if status, _, err := call("/internal/servers/"+id+"/ended", map[string]string{"allocation_id": current}); err == nil && status == http.StatusNoContent {
						ended.Add(1)
						current = ""
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
		}(fmt.Sprintf("gs-%03d", i))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /hold", func(w http.ResponseWriter, r *http.Request) {
		d, err := time.ParseDuration(r.URL.Query().Get("d"))
		if err != nil || d < 0 {
			http.Error(w, "d must be a duration", http.StatusBadRequest)
			return
		}
		hold.Store(int64(d))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /ended", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, ended.Load())
	})
	err = serve(args[0], mux)
	wg.Wait()
	return err
}

// proxy stands between the matchmaker and the Allocator. With a delay set (POST /__delay?d=8s
// on the same address), a reservation is forwarded to the Allocator, which makes it, and the
// answer is held back; the match id is written to the signal file while it is held. That is the
// window 03-matchmaker §9 names, "crash after reservation, before commit": stack.sh kills the
// matchmaker inside it.
func proxy(args []string) error {
	if len(args) != 3 {
		return fmt.Errorf("proxy <addr> <allocator-url> <signal-file>")
	}
	target, err := url.Parse(args[1])
	if err != nil {
		return err
	}
	signalFile := args[2]
	var delay atomic.Int64
	rp := httputil.NewSingleHostReverseProxy(target)
	rp.ModifyResponse = func(resp *http.Response) error {
		d := time.Duration(delay.Load())
		if d == 0 || resp.Request.Method != http.MethodPost || resp.Request.URL.Path != "/internal/matches" {
			return nil
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		resp.Body = io.NopCloser(strings.NewReader(string(body)))
		var held struct {
			MatchID string `json:"match_id"`
		}
		_ = json.Unmarshal(body, &held)
		_ = os.WriteFile(signalFile, []byte(held.MatchID+"\n"), 0o644)
		time.Sleep(d)
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /__delay", func(w http.ResponseWriter, r *http.Request) {
		d, err := time.ParseDuration(r.URL.Query().Get("d"))
		if err != nil || d < 0 {
			http.Error(w, "d must be a duration", http.StatusBadRequest)
			return
		}
		delay.Store(int64(d))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/", rp)
	return serve(args[0], mux)
}

// invariants are 03-matchmaker §12 steps 4 and 6, plus the orphan check (03-matchmaker §9):
//
//   - no party holds two live queue entries;
//   - no player is in two active matches;
//   - no match id holds two allocations;
//   - no live allocation belongs to a match the matchmaker does not have active (an orphan).
//
// Each prints its count; any non-zero count fails the command. A reservation younger than
// -grace is not yet an orphan: its formation may still be writing the match.
func invariants(args []string) error {
	if len(args) != 2 {
		return fmt.Errorf("invariants <matchmaker-db-url> <allocator-db-url>")
	}
	ctx := context.Background()
	mm, err := pgx.Connect(ctx, args[0])
	if err != nil {
		return fmt.Errorf("matchmaker db: %w", err)
	}
	defer mm.Close(ctx)
	al, err := pgx.Connect(ctx, args[1])
	if err != nil {
		return fmt.Errorf("allocator db: %w", err)
	}
	defer al.Close(ctx)

	failed := false
	count := func(label string, db *pgx.Conn, query string) {
		var n int
		if err := db.QueryRow(ctx, "SELECT count(*) FROM ("+query+") q").Scan(&n); err != nil {
			fmt.Printf("%-44s error: %v\n", label, err)
			failed = true
			return
		}
		fmt.Printf("%-44s %d\n", label, n)
		if n != 0 {
			failed = true
		}
	}
	count("parties in two live entries", mm, `
		SELECT party_id FROM queue_entry WHERE status IN ('queued','claimed','matched')
		GROUP BY 1 HAVING count(*) > 1`)
	count("players in two active matches", mm, `
		SELECT p.player_id FROM match_player p JOIN match m USING (match_id)
		WHERE m.status = 'active' GROUP BY 1 HAVING count(*) > 1`)
	count("match ids with two allocations", al, `
		SELECT match_id FROM allocation WHERE match_id IS NOT NULL GROUP BY 1 HAVING count(*) > 1`)

	rows, err := al.Query(ctx, `
		SELECT match_id::text FROM allocation
		WHERE match_id IS NOT NULL AND status IN ('reserved','active') AND created_at < now() - interval '15 seconds'`)
	if err != nil {
		return err
	}
	live, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	orphans := 0
	for _, id := range live {
		var active bool
		if err := mm.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM match WHERE match_id = $1::uuid AND status = 'active')`, id).Scan(&active); err != nil {
			return err
		}
		if !active {
			orphans++
			fmt.Printf("  orphan: match %s holds a live allocation and no active match\n", id)
		}
	}
	fmt.Printf("%-44s %d\n", "live allocations with no active match", orphans)
	if orphans != 0 {
		failed = true
	}

	var formed, ended int
	_ = mm.QueryRow(ctx, `SELECT count(*) FILTER (WHERE status IN ('active','ended')), count(*) FILTER (WHERE status = 'ended') FROM match`).Scan(&formed, &ended)
	fmt.Printf("%-44s %d (%d ended)\n", "matches formed", formed, ended)
	if failed {
		return fmt.Errorf("an invariant does not hold")
	}
	return nil
}

func readKey(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}
