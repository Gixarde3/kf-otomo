package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

// datagram is one game datagram a fake game server received through the Gameplay Proxy.
type datagram struct {
	Server  string    `json:"server"`
	From    string    `json:"from"`
	Payload string    `json:"payload"`
	At      time.Time `json:"at"`
}

// fixtures runs what the stack needs that is not otomo: the staff identity's JWKS, and a small
// fleet of game servers. Each game server registers with the Allocator, heartbeats every second
// (reporting one player while it holds an allocation, which makes the allocation active), and
// listens on its UDP address, where it answers every datagram the proxy forwards with
// "echo:" + the datagram and records it. The control listener reports what arrived, so the
// runner can check that a joined client's traffic really reached a game server.
func fixtures(args []string) error {
	fs := flag.NewFlagSet("fixtures", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:18690", "control and JWKS listener")
	jwks := fs.String("staff-jwks", "", "staff JWKS document to serve at /.well-known/jwks.json")
	alloc := fs.String("allocator", "", "Allocator base URL")
	keyFile := fs.String("gameserver-key", "", "the Allocator's game-server key file")
	n := fs.Int("servers", 4, "game servers to run")
	udpBase := fs.Int("udp-base", 18691, "first game server's UDP port")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *jwks == "" || *alloc == "" || *keyFile == "" {
		return errors.New("fixtures: -staff-jwks, -allocator and -gameserver-key are required")
	}
	doc, err := os.ReadFile(*jwks)
	if err != nil {
		return err
	}
	key, err := readKey(*keyFile)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var mu sync.Mutex
	var got []datagram

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(doc)
	})
	mux.HandleFunc("GET /datagrams", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		out := append([]datagram{}, got...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })
	srv := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	// The game servers start once the Allocator answers; until then the JWKS is already served,
	// because the services the Allocator depends on need it to start.
	go func() {
		base := strings.TrimRight(*alloc, "/")
		for i := 1; i <= *n; i++ {
			id := fmt.Sprintf("gs-conformance-%d", i)
			addr := fmt.Sprintf("127.0.0.1:%d", *udpBase+i-1)
			pc, err := net.ListenPacket("udp", addr)
			if err != nil {
				log.Printf("fixtures: %s: listen %s: %v", id, addr, err)
				continue
			}
			go func() {
				<-ctx.Done()
				_ = pc.Close()
			}()
			go echo(pc, id, func(d datagram) {
				mu.Lock()
				got = append(got, d)
				mu.Unlock()
			})
			go gameServer(ctx, base, key, id, addr)
		}
	}()
	log.Printf("fixtures: control and staff JWKS on %s, %d game servers from UDP %d", *listen, *n, *udpBase)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// echo answers every datagram with "echo:" + the datagram, and records it.
func echo(pc net.PacketConn, id string, record func(datagram)) {
	buf := make([]byte, 65535)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		payload := string(buf[:n])
		record(datagram{Server: id, From: from.String(), Payload: payload, At: time.Now().UTC()})
		_, _ = pc.WriteTo(append([]byte("echo:"), buf[:n]...), from)
	}
}

// gameServer registers one server and heartbeats it until ctx ends.
func gameServer(ctx context.Context, base, key, id, addr string) {
	call := func(path string, body any) (httpResult, error) {
		return do(http.MethodPost, base+path, key, body, nil)
	}
	for {
		res, err := call("/internal/servers/register", map[string]any{"server_id": id, "internal_addr": addr, "capacity": 2})
		if err == nil && res.Status == http.StatusNoContent {
			break
		}
		if err == nil {
			log.Printf("fixtures: register %s: %s", id, res)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
	log.Printf("fixtures: %s registered at %s", id, addr)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	allocated := false
	for {
		players := 0
		if allocated {
			players = 1
		}
		res, err := call("/internal/servers/"+id+"/heartbeat", map[string]int{"players_connected": players})
		if err == nil && res.Status == http.StatusOK {
			var hb struct {
				Allocation *struct {
					AllocationID string `json:"allocation_id"`
				} `json:"allocation"`
			}
			_ = json.Unmarshal(res.Body, &hb)
			allocated = hb.Allocation != nil
		} else if err == nil && res.Status == http.StatusNotFound {
			// The Allocator forgot the server (a restart with a fresh database): register again.
			_, _ = call("/internal/servers/register", map[string]any{"server_id": id, "internal_addr": addr, "capacity": 2})
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
