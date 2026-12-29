package otomo

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// The staff acts on a store purchase, through Economy's staff routes. Neither moves money at
// the store: a refund here reverses what the purchase granted, by the purchase's refund
// policy, and the store's own refund is made in the store's console. Economy writes the
// reason and the staff account on the purchase's event row, which is the audit record.
//
// Both are kept out of the MCP server, as the hand-made grant is (it has no CLI command at
// all): changing what a player holds by hand is a person's decision.

// storeRefundNote is said with every refund, because "I refunded it" is easy to misread as
// "the player got their money back".
const storeRefundNote = "No money moved at the store. Refund the payment in the store's own console if that is owed too."

func purchaseCommands() []*Command {
	pPurchase := Param{Name: "purchase_id", Type: "string", Required: true, Positional: 1, Desc: "Purchase id (from `otomo economy purchases`)"}
	pReason := Param{Name: "reason", Type: "string", Required: true, Desc: "Why; kept on the purchase's event as the audit record"}

	act := func(action string) func(ctx context.Context, x *Exec, in Args) (any, error) {
		return func(ctx context.Context, x *Exec, in Args) (any, error) {
			reason := strings.TrimSpace(in.String("reason"))
			if reason == "" {
				return nil, Fail("usage", "--reason is required: it is the audit record of why the purchase was changed")
			}
			var out map[string]any
			sent, err := x.Send(ctx, Request{Method: http.MethodPost,
				Path: economyAdmin + "/purchases/" + url.PathEscape(in.String("purchase_id")) + "/" + action,
				Body: map[string]any{"reason": reason}}, &out)
			if err != nil || !sent {
				return out, err
			}
			if out == nil {
				out = map[string]any{}
			}
			if changed, _ := out["changed"].(bool); !changed {
				if action == "refund" {
					out["note"] = "Nothing to do: the purchase was not granted, so there was nothing to take back."
				} else {
					out["note"] = "Nothing to do: the purchase is already granted."
				}
			} else if action == "refund" {
				out["note"] = storeRefundNote
			}
			return out, nil
		}
	}
	return []*Command{
		{
			Name: "economy.refund", Summary: "Take back what a store purchase granted",
			Help: "Reverses the grant of a granted purchase by its refund policy: what the player still holds is taken back, and what they spent is flagged for review or recorded as a debt. The purchase becomes revoked. " +
				"It moves no money: refund the payment in the store's own console. A purchase that is not granted answers changed: false. " +
				"Always confirmed, because it takes value from a player at once; undo it with `otomo economy regrant`. Audited with your reason. Kept out of the MCP server.",
			Examples: []string{"otomo economy refund 7c2d... --reason 'chargeback confirmed by the bank' --env production"},
			MinRole:  "live_ops", Write: true, Destructive: true, Idempotent: true, NoMCP: true,
			Params: []Param{pPurchase, pReason},
			Run:    act("refund"),
		},
		{
			Name: "economy.regrant", Summary: "Grant a held, refunded or revoked purchase again",
			Help: "Pays what the purchase grants again; the purchase becomes granted. The same ceilings as any grant apply, so it can be refused (budget_exceeded, instance_limit, unknown_item) with nothing paid. " +
				"An already granted purchase answers changed: false. Audited with your reason. Kept out of the MCP server.",
			Examples: []string{"otomo economy regrant 7c2d... --reason 'guardian approved the purchase' --env production --yes"},
			MinRole:  "live_ops", Write: true, Idempotent: true, NoMCP: true,
			Params: []Param{pPurchase, pReason},
			Run:    act("regrant"),
		},
	}
}
