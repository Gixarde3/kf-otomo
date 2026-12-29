package otomo_test

import (
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

func TestPlayersExportAsksSessionWithTheReason(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("admin", true))
	exit, env := h.run("players", "export", "2f1c0000-0000-4000-8000-000000000001", "--reason", "access request by email", "--env", "staging", "--yes")
	if exit != 0 {
		t.Fatalf("exit %d %+v", exit, env.Error)
	}
	w := h.srv.Writes()
	if len(w) != 1 || w[0].Method != "POST" || !strings.HasSuffix(w[0].Path, "/session/players/2f1c0000-0000-4000-8000-000000000001/data-requests") ||
		w[0].Body["kind"] != "export" || w[0].Body["reason"] != "access request by email" {
		t.Fatalf("writes = %+v", w)
	}
}

func TestPlayersEraseNeedsAdminAReasonAndConfirmation(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	if exit, env := h.run("players", "erase", "p1", "--reason", "requested by the player", "--env", "staging", "--yes"); exit == 0 || env.Error == nil {
		t.Fatalf("live_ops erased a player: %d", exit)
	}
	t.Setenv("OTOMO_TOKEN", h.token("admin", true))
	if exit, env := h.run("players", "erase", "p1", "--reason", "short", "--env", "staging", "--yes"); exit != 2 || env.Error.Code != "usage" {
		t.Fatalf("short reason: %d %+v", exit, env.Error)
	}
	if exit, env := h.run("players", "erase", "p1", "--reason", "requested by the player", "--env", "staging"); exit != 8 || env.Error.Code != "confirmation_required" {
		t.Fatalf("without --yes: %d %+v", exit, env.Error)
	}
	if len(h.srv.Writes()) != 0 {
		t.Fatalf("a refused erase was sent: %+v", h.srv.Writes())
	}
	exit, env := h.run("players", "erase", "p1", "--reason", "requested by the player", "--env", "staging", "--yes")
	if exit != 0 {
		t.Fatalf("erase: %d %+v", exit, env.Error)
	}
	if w := h.srv.Writes(); len(w) != 1 || w[0].Body["kind"] != "erase" {
		t.Fatalf("writes = %+v", w)
	}
}

func TestEraseAndDownloadAreNotMCPTools(t *testing.T) {
	for _, c := range otomo.Commands().All() {
		switch c.Name {
		case "players.erase", "players.data-requests.download":
			if !c.NoMCP {
				t.Errorf("%s is offered to agents", c.Name)
			}
		}
	}
}
