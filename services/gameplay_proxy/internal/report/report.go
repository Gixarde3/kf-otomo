// Package report is the relay's reporter to the Allocator (design 31 §3.5,
// docs/p2p-wire-contract.md §7.3).
//
// Until relay mode the proxy reported nothing to anyone. A room has no game server to
// heartbeat for it, so the proxy becomes its reporter: a batched heartbeat every few
// seconds, the room's end, and the presence events design 32 needs. Every queue here is
// bounded — the proxy's job is to relay, and an Allocator outage must cost it a bounded
// amount of memory and nothing on the UDP path — and every call is made off the read loop.
//
// Delivery guarantees, weakest first: events are best-effort (a full queue drops the
// oldest, counted); a heartbeat is replaced by the next one; an end is retried with
// backoff for up to ten minutes, which is longer than the Allocator takes to reap a room
// whose relay stopped listing it, so a lost end is still an end.
package report

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/otomo-live/otomo/services/gameplay_proxy/internal/metrics"
)

// Room is one room in a heartbeat.
type Room struct {
	RoomID           string `json:"room_id"`
	HostAttached     bool   `json:"host_attached"`
	PlayersConnected int    `json:"players_connected"`
}

// Snapshot is what the relay reports each heartbeat.
type Snapshot struct {
	MaxRooms  int
	RoomsFree int
	Rooms     []Room
}

// Event is one presence event. Bytes and FirstAt are set on "left" only.
type Event struct {
	RoomID    string     `json:"room_id"`
	Type      string     `json:"type"`
	PlayerID  string     `json:"player_id,omitempty"`
	At        time.Time  `json:"at"`
	FirstAt   *time.Time `json:"first_at,omitempty"`
	BytesUp   *int64     `json:"bytes_up,omitempty"`
	BytesDown *int64     `json:"bytes_down,omitempty"`
}

// Limits of the bounded queues.
const (
	maxQueuedEvents = 1024
	maxEventBatch   = 256
	maxQueuedEnds   = 512
	endGiveUp       = 10 * time.Minute
	maxBackoff      = 30 * time.Second
)

// Config is the reporter's wiring.
type Config struct {
	// BaseURL is the Allocator, e.g. http://allocator:8080. Key is the proxy service key.
	BaseURL string
	Key     string
	RelayID string
	Client  *http.Client
	Metrics *metrics.RelayMetrics
	Logger  *slog.Logger
	Now     func() time.Time
}

type endItem struct {
	roomID, reason string
	first, next    time.Time
	attempts       int
}

// Client reports to the Allocator. Build it with New, then Run it.
type Client struct {
	cfg  Config
	now  func() time.Time
	log  *slog.Logger
	m    *metrics.RelayMetrics
	wake chan struct{}

	mu     sync.Mutex
	events []Event
	ends   []endItem
}

// New returns a reporter.
func New(cfg Config) *Client {
	if cfg.Client == nil {
		cfg.Client = &http.Client{Timeout: 5 * time.Second}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Client{cfg: cfg, now: cfg.Now, log: cfg.Logger, m: cfg.Metrics, wake: make(chan struct{}, 1)}
}

// Event queues a presence event; a full queue drops the oldest.
func (c *Client) Event(e Event) {
	c.mu.Lock()
	if len(c.events) >= maxQueuedEvents {
		c.events = c.events[1:]
		c.m.Report(metrics.ReportEvents, metrics.ReportDropped)
	}
	c.events = append(c.events, e)
	c.mu.Unlock()
}

// Ended queues a room's end and wakes the sender. A full queue drops the oldest end; the
// Allocator then reaps that room server_dead once the relay stops listing it.
func (c *Client) Ended(roomID, reason string) {
	now := c.now()
	c.mu.Lock()
	if len(c.ends) >= maxQueuedEnds {
		c.ends = c.ends[1:]
		c.m.Report(metrics.ReportEnded, metrics.ReportDropped)
	}
	c.ends = append(c.ends, endItem{roomID: roomID, reason: reason, first: now, next: now})
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// Pending returns how many ends and events are queued, for tests and a log line.
func (c *Client) Pending() (ends, events int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.ends), len(c.events)
}

// Run sends heartbeats every period (snapshot builds the body, onEnded receives the rooms
// the Allocator no longer holds) and drains the end and event queues, until ctx is done.
func (c *Client) Run(ctx context.Context, period time.Duration, snapshot func() Snapshot, onEnded func([]string)) {
	hb := time.NewTicker(period)
	defer hb.Stop()
	flush := time.NewTicker(time.Second)
	defer flush.Stop()
	c.heartbeat(ctx, snapshot, onEnded)
	for {
		select {
		case <-ctx.Done():
			return
		case <-hb.C:
			c.heartbeat(ctx, snapshot, onEnded)
		case <-flush.C:
			c.sendEnds(ctx)
			c.sendEvents(ctx)
		case <-c.wake:
			c.sendEnds(ctx)
		}
	}
}

func (c *Client) heartbeat(ctx context.Context, snapshot func() Snapshot, onEnded func([]string)) {
	s := snapshot()
	rooms := s.Rooms
	if rooms == nil {
		rooms = []Room{}
	}
	body := map[string]any{"relay_id": c.cfg.RelayID, "max_rooms": s.MaxRooms, "rooms_free": s.RoomsFree, "rooms": rooms}
	var answer struct {
		Ended []string `json:"ended"`
	}
	status, err := c.post(ctx, "/internal/rooms/heartbeat", body, &answer)
	if err != nil || status != http.StatusOK {
		c.m.Report(metrics.ReportHeartbeat, metrics.ReportRetry)
		c.log.Warn("relay heartbeat failed", slog.Int("status", status), slog.Any("error", err))
		return
	}
	c.m.Report(metrics.ReportHeartbeat, metrics.ReportOK)
	if len(answer.Ended) > 0 && onEnded != nil {
		onEnded(answer.Ended)
	}
}

// sendEnds tries every due end once.
func (c *Client) sendEnds(ctx context.Context) {
	now := c.now()
	c.mu.Lock()
	var due []endItem
	keep := c.ends[:0]
	for _, e := range c.ends {
		if !e.next.After(now) {
			due = append(due, e)
		} else {
			keep = append(keep, e)
		}
	}
	c.ends = keep
	c.mu.Unlock()

	var retry []endItem
	for _, e := range due {
		status, err := c.post(ctx, "/internal/rooms/"+url.PathEscape(e.roomID)+"/ended", map[string]string{"reason": e.reason}, nil)
		switch {
		case err == nil && status < 300:
			c.m.Report(metrics.ReportEnded, metrics.ReportOK)
		case err == nil && status >= 400 && status < 500:
			// The Allocator will never accept it: an unknown room or a bad body.
			c.m.Report(metrics.ReportEnded, metrics.ReportDropped)
			c.log.Warn("room end refused", slog.String("room_id", e.roomID), slog.Int("status", status))
		default:
			if now.Sub(e.first) >= endGiveUp {
				c.m.Report(metrics.ReportEnded, metrics.ReportDropped)
				continue
			}
			c.m.Report(metrics.ReportEnded, metrics.ReportRetry)
			e.attempts++
			backoff := time.Second << min(e.attempts, 5)
			e.next = now.Add(min(backoff, maxBackoff))
			retry = append(retry, e)
		}
	}
	if len(retry) > 0 {
		c.mu.Lock()
		c.ends = append(retry, c.ends...)
		if len(c.ends) > maxQueuedEnds {
			c.ends = c.ends[len(c.ends)-maxQueuedEnds:]
		}
		c.mu.Unlock()
	}
}

// sendEvents posts one batch; a failed batch goes back to the front of the queue, whose
// bound still holds.
func (c *Client) sendEvents(ctx context.Context) {
	c.mu.Lock()
	n := min(len(c.events), maxEventBatch)
	batch := append([]Event(nil), c.events[:n]...)
	c.events = c.events[n:]
	c.mu.Unlock()
	if len(batch) == 0 {
		return
	}
	status, err := c.post(ctx, "/internal/rooms/events", map[string]any{"events": batch}, nil)
	switch {
	case err == nil && status < 300:
		c.m.Report(metrics.ReportEvents, metrics.ReportOK)
	case err == nil && status >= 400 && status < 500:
		c.m.Report(metrics.ReportEvents, metrics.ReportDropped)
	default:
		c.m.Report(metrics.ReportEvents, metrics.ReportRetry)
		c.mu.Lock()
		c.events = append(batch, c.events...)
		if len(c.events) > maxQueuedEvents {
			c.events = c.events[len(c.events)-maxQueuedEvents:]
		}
		c.mu.Unlock()
	}
}

// post sends one JSON body and decodes a 200 answer into out when out is non-nil.
func (c *Client) post(ctx context.Context, path string, body, out any) (int, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+path, bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.cfg.Key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.cfg.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode %s answer: %w", path, err)
		}
	}
	return resp.StatusCode, nil
}
