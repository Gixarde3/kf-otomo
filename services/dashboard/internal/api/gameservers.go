package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/otomo-live/otomo/services/dashboard/internal/auth"
	"github.com/otomo-live/otomo/services/dashboard/internal/gamesrc"
)

// gameServersPath is the external path for GET /gameservers.
const gameServersPath = "/api/admin/dashboard/gameservers"

// gameServersPattern is the ServeMux pattern for gameServersPath, compared by For while
// the mux is assembled.
const gameServersPattern = http.MethodGet + " " + gameServersPath

// GameServerSource reads the Allocator's per-server status. *gamesrc.Allocator satisfies it.
type GameServerSource interface {
	Servers(ctx context.Context) ([]gamesrc.Server, error)
}

// ReleaseHeadSource reads the newest release id a channel serves. token is the caller's own
// staff bearer token, which Patch re-verifies for any channel but live; it is passed on to
// Patch and nowhere else. *gamesrc.Patch satisfies it.
type ReleaseHeadSource interface {
	Head(ctx context.Context, channel, token string) (releaseID string, found bool, err error)
}

// The release status of one game server, relative to the channel head.
const (
	// ReleaseCurrent: reports the head docs release and has nothing staged.
	ReleaseCurrent = "current"
	// ReleaseBehind: reports a docs release other than the head, or has a newer release
	// downloaded but not installed.
	ReleaseBehind = "behind"
	// ReleaseUnknown: reports no docs release (an older server, or one that has not
	// heartbeated since it started), or the head could not be read to compare with.
	ReleaseUnknown = "unknown"
)

// ClassifyRelease is the one rule for a server's status chip. head is "" when the channel
// head could not be read. Staged work makes a server behind even when the head is unknown:
// it is on its way to a release it has not installed.
func ClassifyRelease(docsReleaseID, docsStagedReleaseID, head string) string {
	if docsReleaseID == "" {
		return ReleaseUnknown
	}
	if docsStagedReleaseID != "" {
		return ReleaseBehind
	}
	if head == "" {
		return ReleaseUnknown
	}
	if docsReleaseID != head {
		return ReleaseBehind
	}
	return ReleaseCurrent
}

// gameServerView is one row of the response: the Allocator's row, the age of its last
// heartbeat computed on the server clock, and the status chip. The release strings are
// null when the server has not reported them.
type gameServerView struct {
	ServerID            string     `json:"server_id"`
	InternalAddr        string     `json:"internal_addr"`
	State               string     `json:"state"`
	Transport           string     `json:"transport"`
	Capacity            int        `json:"capacity"`
	PlayersConnected    int        `json:"players_connected"`
	RegisteredAt        time.Time  `json:"registered_at"`
	LastHeartbeat       time.Time  `json:"last_heartbeat"`
	HeartbeatAgeSeconds float64    `json:"heartbeat_age_seconds"`
	Build               *string    `json:"build"`
	ConfigRelease       *string    `json:"config_release"`
	DocsReleaseID       *string    `json:"docs_release_id"`
	DocsStagedReleaseID *string    `json:"docs_staged_release_id"`
	ReportedAt          *time.Time `json:"reported_at"`
	ReleaseStatus       string     `json:"release_status"`
}

// gameServerHead is the channel head the statuses were computed against. ReleaseID is null
// when ops could not be read or has nothing cached for the channel.
type gameServerHead struct {
	Channel   string  `json:"channel"`
	ReleaseID *string `json:"release_id"`
	// Reason says why ReleaseID is null when the head could not be read; it is a fixed
	// sentence, never an upstream error text.
	Reason string `json:"reason,omitempty"`
}

type gameServersResponse struct {
	GeneratedAt time.Time        `json:"generated_at"`
	Head        gameServerHead   `json:"head"`
	Servers     []gameServerView `json:"servers"`
	// Degraded names the upstreams that failed and were left out: "patch" means the head is
	// unknown and servers without staged work read as unknown.
	Degraded []string `json:"degraded"`
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// gameServers answers GET /gameservers: every live game server with what it reports and
// whether that is the head of the configured channel. Without the Allocator there is no
// view, so that is a 502; a failed ops read degrades the statuses instead, because the
// servers and what they report are still worth showing.
func (h *Handlers) gameServers(w http.ResponseWriter, r *http.Request) {
	if h.GameServers == nil {
		WriteError(w, r, http.StatusServiceUnavailable, "not_configured", "the game server view is not configured")
		return
	}

	servers, err := h.GameServers.Servers(r.Context())
	if err != nil {
		slog.WarnContext(r.Context(), "game server list unavailable",
			slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
		WriteError(w, r, http.StatusBadGateway, "upstream_error", "the allocator could not be read")
		return
	}

	now := time.Now()
	if h.Now != nil {
		now = h.Now()
	}

	resp := gameServersResponse{
		GeneratedAt: now.UTC(),
		Head:        gameServerHead{Channel: h.GameServerChannel},
		Servers:     make([]gameServerView, 0, len(servers)),
		Degraded:    []string{},
	}

	head := ""
	if h.ReleaseHead == nil {
		resp.Degraded = append(resp.Degraded, "patch")
		resp.Head.Reason = "the release head source is not configured"
	} else if id, found, err := h.ReleaseHead.Head(r.Context(), h.GameServerChannel, auth.TokenFrom(r.Context())); err != nil {
		// The error is gamesrc's, which carries no URL, key or token; the token itself
		// is never logged.
		slog.WarnContext(r.Context(), "channel head unavailable",
			slog.Any("error", err), slog.String("request_id", RequestID(r.Context())))
		resp.Degraded = append(resp.Degraded, "patch")
		resp.Head.Reason = headReason(h.GameServerChannel, err)
	} else if found {
		head = id
		resp.Head.ReleaseID = &id
	}

	for _, s := range servers {
		age := now.Sub(s.LastHeartbeat).Seconds()
		if age < 0 {
			age = 0
		}
		resp.Servers = append(resp.Servers, gameServerView{
			ServerID:            s.ServerID,
			InternalAddr:        s.InternalAddr,
			State:               s.State,
			Transport:           s.Transport,
			Capacity:            s.Capacity,
			PlayersConnected:    s.PlayersConnected,
			RegisteredAt:        s.RegisteredAt,
			LastHeartbeat:       s.LastHeartbeat,
			HeartbeatAgeSeconds: age,
			Build:               s.Build,
			ConfigRelease:       s.ConfigRelease,
			DocsReleaseID:       s.DocsReleaseID,
			DocsStagedReleaseID: s.DocsStagedReleaseID,
			ReportedAt:          s.ReportedAt,
			ReleaseStatus:       ClassifyRelease(str(s.DocsReleaseID), str(s.DocsStagedReleaseID), head),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

// headReason is the sentence staff read when the channel head is unavailable. It is chosen
// from the error's kind and never includes the error's own text.
func headReason(channel string, err error) string {
	var status *gamesrc.StatusError
	switch {
	case errors.Is(err, gamesrc.ErrNoToken):
		return fmt.Sprintf("the %s channel needs a staff token to read and this request carried none", channel)
	case errors.As(err, &status) && (status.Status == http.StatusUnauthorized || status.Status == http.StatusForbidden):
		return fmt.Sprintf("patch refused the staff token for the %s channel", channel)
	default:
		return fmt.Sprintf("patch could not be read for the %s channel", channel)
	}
}
