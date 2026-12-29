// A player's data as a subject (design/41-player-data-rights.md): export everything the economy
// holds about one player, and erase it.
//
// Erasure rule. The economy's books must still add up after a player is erased, so nothing that
// records value is deleted:
//
//   - The ledger. ledger_entry and ledger_balance carry no player id; the player's
//     ledger_account rows do, and their owner_id is replaced with a fresh random UUID (one per
//     erase, used for every row of that erase and kept nowhere). The entries, amounts, times and
//     balances stay on those accounts, so reconciliation and every system account's total are
//     unchanged. A ref that contains the player id has it replaced the same way.
//   - The journals and records (inventory_event, inventory_attr_event, instance_roll,
//     inventory_item, offer_purchase, gacha_roll, claimed entitlements, match_claim,
//     match_report) are anonymised the same way: player_id (and host_player, ref, key) replaced
//     by the same random UUID. The holdings stay with that anonymous owner, so the item journal
//     still matches what is held.
//   - Operational state that only serves the living player is deleted: idempotency records,
//     faucet and reward budget rows, gacha pity, progress counters, claims and facts, unclaimed
//     entitlements, and the player's own peer-hosted match reports.
//   - Other rows that mention the player inside a JSON body (p2p_report.body,
//     p2p_settlement.result) have the id replaced in the text.
//
// The append-only triggers allow the anonymising UPDATE only inside a transaction that set
// economy.subject_erase (migration 00014), and only when nothing but player_id and ref change.
//
// The copies of the journal and the budget rows partitioned by player (migration 00018,
// design/46 §3) follow by trigger: the ref update is copied, the owner change moves every copied
// entry filed under the player to the anonymous id (to its partition), and the budget delete is
// copied. No step here names them, so an erase by the previous release cleans them too.
//
// A second erase of the same player finds nothing under the id and reports zero rows.

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"uuid"
)

// SubjectExportLimit bounds each section of an export. A section cut at the limit is reported in
// the export's truncated map; the newest rows are the ones kept.
const SubjectExportLimit = 10000

// SubjectExport is what the economy holds about one player.
type SubjectExport struct {
	Data      map[string][]json.RawMessage
	Truncated map[string]bool
}

// SubjectAction is one table's part of an erase.
type SubjectAction struct {
	Table string `json:"table"`
	Rule  string `json:"rule"` // deleted | anonymised | kept
	Rows  int64  `json:"rows"`
	Note  string `json:"note,omitempty"`
}

// exportSection is one section of an export: its name and the query that reads it, $1 the player
// id and $2 the row limit. Every query returns one jsonb per row.
type exportSection struct {
	name, sql string
}

var exportSections = []exportSection{
	{"ledger_accounts", `
		SELECT jsonb_build_object('account_id', a.id, 'currency', a.currency, 'created_at', a.created_at,
		       'balance', COALESCE(b.balance, 0))
		FROM ledger_account a LEFT JOIN ledger_balance b ON b.account_id = a.id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid ORDER BY a.currency LIMIT $2`},
	{"ledger_entries", `
		SELECT jsonb_build_object('id', e.id, 'txn_id', e.txn_id, 'currency', a.currency, 'delta', e.delta,
		       'reason', e.reason, 'ref', e.ref, 'created_at', e.created_at)
		FROM ledger_entry e JOIN ledger_account a ON a.id = e.account_id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid ORDER BY e.created_at DESC, e.id LIMIT $2`},
	{"inventory_items", `SELECT to_jsonb(t) - 'player_id' FROM inventory_item t WHERE player_id = $1::uuid ORDER BY acquired_at DESC, id LIMIT $2`},
	{"inventory_events", `SELECT to_jsonb(t) - 'player_id' FROM inventory_event t WHERE player_id = $1::uuid ORDER BY created_at DESC, id LIMIT $2`},
	{"inventory_attr_events", `SELECT to_jsonb(t) - 'player_id' FROM inventory_attr_event t WHERE player_id = $1::uuid ORDER BY created_at DESC, id LIMIT $2`},
	{"instance_rolls", `SELECT to_jsonb(t) - 'player_id' FROM instance_roll t WHERE player_id = $1::uuid ORDER BY created_at DESC, id LIMIT $2`},
	{"offer_purchases", `SELECT to_jsonb(t) - 'player_id' FROM offer_purchase t WHERE player_id = $1::uuid ORDER BY purchased_at DESC, id LIMIT $2`},
	{"gacha_rolls", `SELECT to_jsonb(t) - 'player_id' FROM gacha_roll t WHERE player_id = $1::uuid ORDER BY created_at DESC, id LIMIT $2`},
	{"gacha_pity", `SELECT to_jsonb(t) - 'player_id' FROM gacha_pity t WHERE player_id = $1::uuid ORDER BY pool_id LIMIT $2`},
	{"progress_counters", `SELECT to_jsonb(t) - 'player_id' FROM progress_counter t WHERE player_id = $1::uuid ORDER BY updated_at DESC, counter, period LIMIT $2`},
	{"progress_claims", `SELECT to_jsonb(t) - 'player_id' FROM progress_claim t WHERE player_id = $1::uuid ORDER BY claimed_at DESC LIMIT $2`},
	{"progress_facts", `SELECT to_jsonb(t) - 'player_id' FROM progress_fact t WHERE player_id = $1::uuid ORDER BY updated_at DESC, track_id, period LIMIT $2`},
	{"entitlements", `SELECT to_jsonb(t) - 'player_id' FROM entitlement t WHERE player_id = $1::uuid ORDER BY created_at DESC, id LIMIT $2`},
	{"gift_campaigns_named_in", `SELECT jsonb_build_object('campaign_id', c.id, 'title', c.title, 'starts_at', c.starts_at, 'ends_at', c.ends_at)
		FROM gift_campaign_recipient r JOIN gift_campaign c ON c.id = r.campaign_id WHERE r.player_id = $1::uuid ORDER BY c.created_at DESC, c.id LIMIT $2`},
	{"match_claims", `SELECT to_jsonb(t) - 'player_id' FROM match_claim t WHERE player_id = $1::uuid OR host_player = $1::uuid ORDER BY created_at DESC LIMIT $2`},
	{"match_reports", `SELECT to_jsonb(t) - 'player_id' FROM match_report t WHERE player_id = $1::uuid ORDER BY received_at DESC LIMIT $2`},
	{"p2p_reports", `SELECT to_jsonb(t) - 'reporter' FROM p2p_report t WHERE reporter = $1::uuid ORDER BY received_at DESC LIMIT $2`},
	{"faucet_budget", `SELECT to_jsonb(t) - 'player_id' FROM ledger_budget t WHERE player_id = $1::uuid ORDER BY granted_at DESC, id LIMIT $2`},
	{"reward_budget", `SELECT to_jsonb(t) - 'player_id' FROM reward_budget t WHERE player_id = $1::uuid ORDER BY at DESC, id LIMIT $2`},
	{"idempotency", `SELECT to_jsonb(t) - 'player_id' FROM idempotency t WHERE player_id = $1::uuid ORDER BY created_at DESC, key LIMIT $2`},
	// Store and web purchases (design/47).
	{"store_purchases", `SELECT to_jsonb(t) - 'player_id' FROM store_purchase t WHERE player_id = $1::uuid ORDER BY created_at DESC, id LIMIT $2`},
	{"store_purchase_events", `
		SELECT to_jsonb(e) FROM store_purchase_event e JOIN store_purchase p ON p.id = e.purchase_id
		WHERE p.player_id = $1::uuid ORDER BY e.created_at DESC, e.id LIMIT $2`},
	{"payment_checkouts", `SELECT to_jsonb(t) - 'player_id' FROM payment_checkout t WHERE player_id = $1::uuid ORDER BY created_at DESC, id LIMIT $2`},
	{"store_debts", `SELECT to_jsonb(t) - 'player_id' FROM store_debt t WHERE player_id = $1::uuid ORDER BY currency LIMIT $2`},
	{"fact_reports", `SELECT to_jsonb(t) - 'player_id' FROM fact_report t WHERE player_id = $1::uuid ORDER BY received_at DESC, key LIMIT $2`},
	{"hook_runs", `SELECT to_jsonb(t) - 'player_id' FROM hook_run t WHERE player_id = $1::uuid ORDER BY created_at DESC, id LIMIT $2`},
}

// ExportSubject reads every section for playerID in one repeatable-read snapshot, timestamps in
// UTC. A player with nothing stored is every section empty.
func (d *DB) ExportSubject(ctx context.Context, playerID uuid.UUID) (SubjectExport, error) {
	tx, err := d.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return SubjectExport{}, fmt.Errorf("export subject: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL TimeZone = 'UTC'`); err != nil {
		return SubjectExport{}, fmt.Errorf("export subject: time zone: %w", err)
	}
	out := SubjectExport{Data: map[string][]json.RawMessage{}, Truncated: map[string]bool{}}
	for _, s := range exportSections {
		rows, err := tx.Query(ctx, s.sql, playerID.String(), SubjectExportLimit+1)
		if err != nil {
			return SubjectExport{}, fmt.Errorf("export subject: %s: %w", s.name, err)
		}
		list := []json.RawMessage{}
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				rows.Close()
				return SubjectExport{}, fmt.Errorf("export subject: %s: %w", s.name, err)
			}
			list = append(list, json.RawMessage(raw))
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return SubjectExport{}, fmt.Errorf("export subject: %s: %w", s.name, err)
		}
		if len(list) > SubjectExportLimit {
			list = list[:SubjectExportLimit]
			out.Truncated[s.name] = true
		}
		out.Data[s.name] = list
	}
	return out, nil
}

// eraseStep is one statement of an erase: $1 is the player id, $2 the anonymous id that replaces
// it. Every statement is safe to run again: the second time it matches nothing.
type eraseStep struct {
	table, rule, note, sql string
}

var eraseSteps = []eraseStep{
	// The journals first, while the player's accounts still carry the player's id.
	// A call writes its ref on both sides of each pair, so the faucet's or the sink's entry of the
	// player's call names the player as often as the player's own entry does: the replacement
	// covers every entry of the player's calls, not only those on the player's accounts.
	{"ledger_entry", "anonymised", "amounts and times kept; the entries stay on the player's accounts, whose owner is replaced below; a ref naming the player, on either side of the player's calls, has the id replaced", `
		UPDATE ledger_entry SET ref = replace(ref, $1::text, $2::text)
		WHERE txn_id IN (SELECT e.txn_id FROM ledger_entry e JOIN ledger_account a ON a.id = e.account_id
		                 WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid)
		  AND strpos(ref, $1::text) > 0`},
	{"ledger_account", "anonymised", "owner replaced by an anonymous id; balances and entries kept, so the books still reconcile", `
		UPDATE ledger_account SET owner_id = $2::uuid WHERE owner_kind = 'player' AND owner_id = $1::uuid`},
	{"inventory_item", "anonymised", "holdings kept under the anonymous id, so the item journal still matches them", `
		UPDATE inventory_item SET player_id = $2::uuid, ref = replace(ref, $1::text, $2::text) WHERE player_id = $1::uuid`},
	{"inventory_event", "anonymised", "append-only journal: quantities and times kept", `
		UPDATE inventory_event SET player_id = $2::uuid, ref = replace(ref, $1::text, $2::text) WHERE player_id = $1::uuid`},
	{"inventory_attr_event", "anonymised", "append-only journal: attributes and times kept", `
		UPDATE inventory_attr_event SET player_id = $2::uuid, ref = replace(ref, $1::text, $2::text) WHERE player_id = $1::uuid`},
	{"instance_roll", "anonymised", "append-only journal: rolls kept", `
		UPDATE instance_roll SET player_id = $2::uuid WHERE player_id = $1::uuid`},
	{"offer_purchase", "anonymised", "purchase records kept", `
		UPDATE offer_purchase SET player_id = $2::uuid, key = replace(key, $1::text, $2::text) WHERE player_id = $1::uuid`},
	{"gacha_roll", "anonymised", "roll records and results kept", `
		UPDATE gacha_roll SET player_id = $2::uuid WHERE player_id = $1::uuid`},
	{"entitlement", "deleted", "unclaimed rewards owed to the player", `
		DELETE FROM entitlement WHERE player_id = $1::uuid AND claimed_at IS NULL`},
	{"gift_campaign_recipient", "deleted", "the player named in a gift campaign's audience", `
		DELETE FROM gift_campaign_recipient WHERE player_id = $1::uuid`},
	{"entitlement", "anonymised", "claimed rewards kept as a record of what was paid", `
		UPDATE entitlement SET player_id = $2::uuid, idempotency = replace(idempotency, $1::text, $2::text) WHERE player_id = $1::uuid`},
	{"match_claim", "anonymised", "the platform's record of a match kept", `
		UPDATE match_claim SET player_id = CASE WHEN player_id = $1::uuid THEN $2::uuid ELSE player_id END,
		       host_player = CASE WHEN host_player = $1::uuid THEN $2::uuid ELSE host_player END
		WHERE player_id = $1::uuid OR host_player = $1::uuid`},
	{"match_report", "anonymised", "what a match report asked for and was paid kept", `
		UPDATE match_report SET player_id = $2::uuid WHERE player_id = $1::uuid`},
	{"p2p_report", "deleted", "the player's own peer-hosted match reports", `
		DELETE FROM p2p_report WHERE reporter = $1::uuid`},
	{"p2p_report", "anonymised", "other players' reports that name the player in their body", `
		UPDATE p2p_report SET body = replace(body::text, $1::text, $2::text)::jsonb WHERE strpos(body::text, $1::text) > 0`},
	{"p2p_settlement", "anonymised", "settlement results that name the player", `
		UPDATE p2p_settlement SET result = replace(result::text, $1::text, $2::text)::jsonb WHERE strpos(result::text, $1::text) > 0`},
	// Store and web purchases (design/47): the record of a payment stays, under the anonymous id, with
	// its store transaction id. The transaction id is what a refund or chargeback that arrives after
	// the erase is matched by (it is then reversed against the anonymous accounts, and the books
	// still add up), and it names a payment in the store's records, not a person in this one. The
	// account token the store carried (the player id) is never stored, so nothing else is replaced.
	{"store_purchase", "anonymised", "purchase records and their store transaction ids kept for refund matching; the player id is replaced", `
		UPDATE store_purchase SET player_id = $2::uuid WHERE player_id = $1::uuid`},
	{"payment_checkout", "anonymised", "web checkouts kept with their processor session id", `
		UPDATE payment_checkout SET player_id = $2::uuid WHERE player_id = $1::uuid`},
	{"store_debt", "deleted", "what refunds left owing; it is collected only from the player's own future purchases", `
		DELETE FROM store_debt WHERE player_id = $1::uuid`},
	{"idempotency", "deleted", "replay records", `DELETE FROM idempotency WHERE player_id = $1::uuid`},
	{"ledger_budget", "deleted", "faucet ceiling window rows", `DELETE FROM ledger_budget WHERE player_id = $1::uuid`},
	{"reward_budget", "deleted", "reward budget window rows", `DELETE FROM reward_budget WHERE player_id = $1::uuid`},
	{"gacha_pity", "deleted", "pity counters", `DELETE FROM gacha_pity WHERE player_id = $1::uuid`},
	{"progress_counter", "deleted", "task counters", `DELETE FROM progress_counter WHERE player_id = $1::uuid`},
	{"progress_claim", "deleted", "claimed task steps (what they paid is in the ledger)", `DELETE FROM progress_claim WHERE player_id = $1::uuid`},
	{"progress_fact", "deleted", "mission fact totals", `DELETE FROM progress_fact WHERE player_id = $1::uuid`},
	{"fact_report", "deleted", "recorded fact reports kept for replay (design/44)", `DELETE FROM fact_report WHERE player_id = $1::uuid`},
	{"hook_run", "anonymised", "hook audit kept: the decision and latency without the player; the idempotency key may name the player", `
		UPDATE hook_run SET player_id = $2::uuid, idem_key = replace(idem_key, $1::text, $2::text) WHERE player_id = $1::uuid`},
}

// EraseSubject anonymises and deletes what the economy holds about playerID, in one transaction,
// by the rule at the top of this file. It reports each table's part; a repeat reports zero rows.
func (d *DB) EraseSubject(ctx context.Context, playerID uuid.UUID) ([]SubjectAction, error) {
	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("erase subject: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SET LOCAL economy.subject_erase = 'on'`); err != nil {
		return nil, fmt.Errorf("erase subject: %w", err)
	}
	// The player's ledger rows are locked first, in the order a spend takes them, so an erase and
	// a spend in flight serialise instead of deadlocking.
	if _, err := tx.Exec(ctx, `
		SELECT b.account_id FROM ledger_balance b JOIN ledger_account a ON a.id = b.account_id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid ORDER BY b.account_id FOR UPDATE OF b`,
		playerID.String()); err != nil {
		return nil, fmt.Errorf("erase subject: lock balances: %w", err)
	}
	var entries int64
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM ledger_entry e JOIN ledger_account a ON a.id = e.account_id
		WHERE a.owner_kind = 'player' AND a.owner_id = $1::uuid`, playerID.String()).Scan(&entries); err != nil {
		return nil, fmt.Errorf("erase subject: count entries: %w", err)
	}

	anon := uuid.New()
	actions := make([]SubjectAction, 0, len(eraseSteps)+1)
	for _, s := range eraseSteps {
		args := []any{playerID.String()}
		if strings.Contains(s.sql, "$2") {
			args = append(args, anon.String())
		}
		tag, err := tx.Exec(ctx, s.sql, args...)
		if err != nil {
			return nil, fmt.Errorf("erase subject: %s (%s): %w", s.table, s.rule, err)
		}
		rows := tag.RowsAffected()
		if s.table == "ledger_entry" {
			// The entries leave the player with their accounts; the count is of those entries, of
			// which the ref replacement touches only the few that named the player.
			rows = entries
		}
		actions = append(actions, SubjectAction{Table: s.table, Rule: s.rule, Rows: rows, Note: s.note})
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("erase subject: commit: %w", err)
	}
	return actions, nil
}
