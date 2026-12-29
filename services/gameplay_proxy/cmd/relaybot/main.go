// Command relaybot soaks the Gameplay Proxy's relay mode with headless host and client bots
// (design 31 §9, GP-5).
//
// It serves a fake Allocator (JWKS, server directory with rooms, the relay's report routes)
// on 127.0.0.1, mints real Ed25519 claims, and drives N rooms of M players through a relay:
// either one it starts in-process (the default) or an external gameplay_proxy started with
// PROXY_RELAY_ENABLED=true, PROXY_ALLOCATOR_URL pointing at -allocator and
// PROXY_ALLOCATOR_KEY_PATH at -key-file, which is how the proxy's own CPU and memory are
// measured apart from the bots'. Every socket is bound to 127.0.0.1. The run prints loss per
// direction, one-way latency percentiles, cross-room leaks and the relay's datagram rate.
//
//	relaybot -rooms 25 -players 4 -duration 60s
//	relaybot -proxy 127.0.0.1:27100 -allocator 127.0.0.1:18080 -key-file key.txt -rooms 25
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/proxy"
	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/relaybot"
)

func main() {
	os.Exit(run())
}

func run() int {
	rooms := flag.Int("rooms", 25, "rooms to run")
	players := flag.Int("players", 4, "players per room (1 host + players-1 clients), 2..8")
	hz := flag.Int("hz", 30, "datagrams per second per stream")
	size := flag.Int("size", 200, "payload bytes per datagram")
	duration := flag.Duration("duration", 60*time.Second, "measured duration (keep short on a shared machine)")
	warmup := flag.Duration("warmup", 3*time.Second, "time before measuring")
	loss := flag.Float64("loss", 0, "send-side loss, 0..1")
	delay := flag.Duration("delay", 0, "send-side delay")
	jitter := flag.Duration("jitter", 0, "send-side jitter (±)")
	maxMbps := flag.Float64("max-mbps", 5, "refuse to start if the offered load exceeds this many Mbit/s each way")
	proxyAddr := flag.String("proxy", "", "external relay address; empty starts one in-process")
	allocAddr := flag.String("allocator", "127.0.0.1:18080", "fake Allocator listen address (external mode)")
	keyFile := flag.String("key-file", "", "where to write the proxy service key (external mode)")
	flag.Parse()

	if *players < 2 || *players > 8 {
		fmt.Fprintln(os.Stderr, "-players must be 2..8")
		return 2
	}
	// Offered load each way: clients→host and host→clients are both rooms×(players-1)×hz.
	mbps := float64((*rooms)*(*players-1)*(*hz)) * float64(*size+28+10) * 8 / 1e6
	if mbps > *maxMbps {
		fmt.Fprintf(os.Stderr, "offered load %.1f Mbit/s each way exceeds -max-mbps %.1f\n", mbps, *maxMbps)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var fa *relaybot.FakeAllocator
	target := *proxyAddr
	if target == "" {
		env, err := relaybot.StartEnv(relaybot.EnvConfig{Relay: proxy.RelayConfig{MaxRooms: *rooms}})
		if err != nil {
			fmt.Fprintln(os.Stderr, "start relay:", err)
			return 1
		}
		defer env.Close()
		fa, target = env.Allocator, env.Addr
	} else {
		const key = "relaybot-proxy-key-0123456789abcdef0123456789abcdef"
		var err error
		fa, err = relaybot.NewFakeAllocator(*allocAddr, key)
		if err != nil {
			fmt.Fprintln(os.Stderr, "fake allocator:", err)
			return 1
		}
		defer fa.Close()
		if *keyFile != "" {
			if err := os.WriteFile(*keyFile, []byte(key+"\n"), 0o600); err != nil {
				fmt.Fprintln(os.Stderr, "write key:", err)
				return 1
			}
		}
		fmt.Printf("fake allocator at %s; waiting for the relay at %s\n", fa.URL(), target)
		if !waitForRelay(ctx, target, 60*time.Second) {
			fmt.Fprintln(os.Stderr, "relay did not answer OTP1")
			return 1
		}
	}

	opts := relaybot.Options{Hz: *hz, Size: *size, Impair: relaybot.Impair{Loss: *loss, Delay: *delay, Jitter: *jitter}}
	stats := &relaybot.Stats{}
	var made []relaybot.Room
	for i := 0; i < *rooms; i++ {
		made = append(made, fa.AddRoom(*players))
	}
	// Let a polling relay see every room before the hosts knock.
	time.Sleep(2 * time.Second)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	errs := make(chan error, *rooms)
	start := time.Now()
	for _, rm := range made {
		wg.Add(1)
		go func(rm relaybot.Room) {
			defer wg.Done()
			h, err := relaybot.NewHost(target, rm, stats, opts)
			if err != nil {
				errs <- err
				return
			}
			if err := h.Attach(fa.HostClaim(rm, h.PublicKey()), 10*time.Second); err != nil {
				errs <- fmt.Errorf("host %s: %w", rm.ID, err)
				return
			}
			go h.Run(runCtx)
			for _, id := range rm.ClientIDs {
				c, err := relaybot.NewClient(target, rm, id, stats, opts)
				if err != nil {
					errs <- err
					return
				}
				if err := c.Join(fa.ClientClaim(rm, id), 20*time.Second); err != nil {
					errs <- fmt.Errorf("client %s: %w", id, err)
					return
				}
				go c.Run(runCtx)
			}
		}(rm)
	}
	wg.Wait()
	close(errs)
	failed := 0
	for err := range errs {
		failed++
		fmt.Fprintln(os.Stderr, err)
	}
	fmt.Printf("attached %d rooms x %d players in %v (%d failures); offered %.2f Mbit/s each way\n",
		*rooms-failed, *players, time.Since(start).Round(time.Millisecond), failed, mbps)

	sleep(ctx, *warmup)
	stats.Measure(true)
	measureStart := time.Now()
	fmt.Printf("MEASURE_START %s\n", measureStart.Format(time.RFC3339Nano))
	sleep(ctx, *duration)
	stats.Measure(false)
	elapsed := time.Since(measureStart)
	fmt.Printf("MEASURE_END %s\n", time.Now().Format(time.RFC3339Nano))
	sleep(ctx, 500*time.Millisecond) // let in-flight datagrams land
	cancel()

	report(stats, elapsed, *size)
	if hb, last := fa.Heartbeats(); hb > 0 {
		fmt.Printf("relay heartbeats: %d (last rooms_free=%v)\n", hb, last["rooms_free"])
	}
	if stats.Leaks.Load() != 0 {
		return 1
	}
	return 0
}

func report(s *relaybot.Stats, elapsed time.Duration, size int) {
	sec := elapsed.Seconds()
	line := func(name string, sent, recv int64, toHost bool) {
		lossPct := 0.0
		if sent > 0 {
			lossPct = 100 * float64(sent-recv) / float64(sent)
		}
		p50, p99, n := s.Percentiles(toHost)
		fmt.Printf("%-10s sent %8d  recv %8d  loss %6.3f%%  %7.0f pps  one-way p50 %v  p99 %v  (%d samples)\n",
			name, sent, recv, lossPct, float64(recv)/sec, p50, p99, n)
	}
	line("to host", s.SentToHost.Load(), s.RecvByHost.Load(), true)
	line("to client", s.SentToClient.Load(), s.RecvByClient.Load(), false)
	total := float64(s.RecvByHost.Load()+s.RecvByClient.Load()) / sec
	fmt.Printf("relayed %.0f datagrams/s in total (%.2f Mbit/s payload each way avg); leaks %d; malformed %d\n",
		total, total/2*float64(size)*8/1e6, s.Leaks.Load(), s.Malformed.Load())
}

func waitForRelay(ctx context.Context, addr string, d time.Duration) bool {
	c, err := relaybot.Dial(addr, relaybot.Impair{})
	if err != nil {
		return false
	}
	defer c.Close()
	buf := make([]byte, 64)
	deadline := time.Now().Add(d)
	var nonce [proxy.ProbeNonceLen]byte
	for time.Now().Before(deadline) && ctx.Err() == nil {
		c.SendRaw(proxy.EncodeProbe(nonce))
		if n, err := c.Recv(buf, 500*time.Millisecond); err == nil && n == proxy.ProbeEchoLen {
			return true
		}
	}
	return false
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
