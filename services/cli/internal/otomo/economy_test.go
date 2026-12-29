package otomo_test

import (
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/cli/internal/otomo"
)

const purchaseID = "7c2d0000-0000-4000-8000-000000000001"

func TestEconomyPurchasesIsAViewerReadOfThePlayersPurchases(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("viewer", true))
	exit, env := h.run("economy", "purchases", "2f1c0000-0000-4000-8000-000000000001", "--env", "staging")
	if exit != 0 {
		t.Fatalf("exit %d %+v", exit, env.Error)
	}
	if env.Result["path"] != "/economy/players/2f1c0000-0000-4000-8000-000000000001/purchases" {
		t.Fatalf("read %v", env.Result["path"])
	}
	if len(h.srv.Writes()) != 0 {
		t.Fatalf("a read wrote: %+v", h.srv.Writes())
	}
}

func TestEconomyRefundNeedsLiveOpsAReasonAndConfirmation(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("viewer", true))
	if exit, env := h.run("economy", "refund", purchaseID, "--reason", "chargeback", "--env", "staging", "--yes"); exit == 0 || env.Error == nil {
		t.Fatalf("a viewer refunded a purchase: %d", exit)
	}
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	if exit, env := h.run("economy", "refund", purchaseID, "--reason", "   ", "--env", "staging", "--yes"); exit != 2 || env.Error.Code != "usage" {
		t.Fatalf("blank reason: %d %+v", exit, env.Error)
	}
	// A refund takes value from a player at once, so it is confirmed even off production.
	if exit, env := h.run("economy", "refund", purchaseID, "--reason", "chargeback", "--env", "staging"); exit != 8 || env.Error.Code != "confirmation_required" {
		t.Fatalf("without --yes: %d %+v", exit, env.Error)
	}
	if len(h.srv.Writes()) != 0 {
		t.Fatalf("a refused refund was sent: %+v", h.srv.Writes())
	}
	exit, env := h.run("economy", "refund", purchaseID, "--reason", "  chargeback confirmed  ", "--env", "staging", "--yes")
	if exit != 0 {
		t.Fatalf("refund: %d %+v", exit, env.Error)
	}
	w := h.srv.Writes()
	if len(w) != 1 || w[0].Method != "POST" || !strings.HasSuffix(w[0].Path, "/economy/purchases/"+purchaseID+"/refund") ||
		len(w[0].Body) != 1 || w[0].Body["reason"] != "chargeback confirmed" {
		t.Fatalf("writes = %+v", w)
	}
}

func TestEconomyRegrantPostsTheReasonAndDryRunSendsNothing(t *testing.T) {
	h := newHarness(t)
	t.Setenv("OTOMO_TOKEN", h.token("live_ops", true))
	exit, env := h.run("economy", "regrant", purchaseID, "--reason", "guardian approved", "--env", "staging", "--dry-run")
	if exit != 0 || !env.DryRun {
		t.Fatalf("dry run: %d %+v", exit, env.Error)
	}
	if len(h.srv.Writes()) != 0 {
		t.Fatalf("a dry run wrote: %+v", h.srv.Writes())
	}
	if exit, env := h.run("economy", "regrant", purchaseID, "--reason", "guardian approved", "--env", "production"); exit != 8 || env.Error.Code != "confirmation_required" {
		t.Fatalf("production without --yes: %d %+v", exit, env.Error)
	}
	exit, env = h.run("economy", "regrant", purchaseID, "--reason", "guardian approved", "--env", "staging")
	if exit != 0 {
		t.Fatalf("regrant: %d %+v", exit, env.Error)
	}
	if w := h.srv.Writes(); len(w) != 1 || !strings.HasSuffix(w[0].Path, "/economy/purchases/"+purchaseID+"/regrant") || w[0].Body["reason"] != "guardian approved" {
		t.Fatalf("writes = %+v", w)
	}
}

// The hand-made grant has no CLI command at all; changing what a player holds by hand is a
// person's act, so refund and regrant are not offered to agents either.
func TestRefundAndRegrantAreNotMCPTools(t *testing.T) {
	for _, name := range []string{"economy.refund", "economy.regrant"} {
		c, ok := otomo.Commands().Get(name)
		if !ok {
			t.Fatalf("%s is not a command", name)
		}
		if !c.NoMCP || !c.Write || c.MinRole != "live_ops" {
			t.Errorf("%s: NoMCP=%v Write=%v MinRole=%q", name, c.NoMCP, c.Write, c.MinRole)
		}
	}
	if c, _ := otomo.Commands().Get("economy.refund"); !c.Destructive {
		t.Error("economy.refund must always be confirmed")
	}
	if c, _ := otomo.Commands().Get("economy.purchases"); c == nil || c.Write || c.MinRole != "viewer" {
		t.Errorf("economy.purchases must be a viewer read: %+v", c)
	}
}
