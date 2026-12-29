// The maintenance record's read and write (02-ops-gates OG-2, R25, R56).

package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/otomo-live/otomo/services/ops/internal/snapshot"
)

// maintenanceColumns is the whole row, in the order MaintenanceRow scans it. One
// list, so the snapshot's read and the admin API's read cannot disagree about the
// shape of the record.
const maintenanceColumns = `revision, mode, block_login, starts_at, ends_at, warn_lead_seconds,
	        exempt_classes, notice_id, title, message, updated_by, updated_at`

// MaintenanceWrite is one admin edit of the maintenance record: the whole editable
// state, the person to credit for it, and the note the audit trail keeps.
//
// It is the whole record rather than a patch because the record is one row with a
// revision: replacing it in one statement is what makes "the state the browser was
// looking at" and "the state it saved" the same object, and what makes the before
// image in ops_audit a complete statement of the change.
type MaintenanceWrite struct {
	Mode            string
	BlockLogin      bool
	StartsAt        *time.Time
	EndsAt          *time.Time
	WarnLeadSeconds int
	ExemptClasses   []string
	Title           map[string]string // localised, keyed by BCP-47 tag
	Message         map[string]string
	ActorID         string
	ActorName       string
	Reason          string

	// IfRevision, when set, is the revision the caller last read (02-ops-gates R48): a row
	// at any other revision is a StaleRevisionError and nothing is written.
	IfRevision *int64
	// NoticeID is the notice id the record carries (R49); "" stores NULL.
	NoticeID string
}

// StaleRevisionError is a write whose IfRevision is no longer the row's revision.
type StaleRevisionError struct{ Current int64 }

func (e *StaleRevisionError) Error() string {
	return fmt.Sprintf("maintenance is at revision %d", e.Current)
}

// ReadMaintenance reads the one maintenance row (R56: exactly one per deployment).
//
// A missing row is ErrNotFound, which the caller turns into "unavailable": it means
// the schema was never migrated, not that maintenance is off.
func (d *DB) ReadMaintenance(ctx context.Context) (snapshot.MaintenanceRow, error) {
	var m snapshot.MaintenanceRow
	err := d.Pool.QueryRow(ctx,
		`SELECT `+maintenanceColumns+` FROM ops_maintenance WHERE id = 1`).Scan(
		&m.Revision, &m.Mode, &m.BlockLogin, &m.StartsAt, &m.EndsAt, &m.WarnLeadSeconds,
		&m.ExemptClasses, &m.NoticeID, &m.Title, &m.Message, &m.UpdatedBy, &m.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return snapshot.MaintenanceRow{},
			fmt.Errorf("read maintenance: the maintenance row is missing (run ops migrate): %w", ErrNotFound)
	}
	if err != nil {
		return snapshot.MaintenanceRow{}, fmt.Errorf("read maintenance: %w", err)
	}
	return m, nil
}

// WriteMaintenance replaces the maintenance row and records who changed it, in one
// transaction.
//
// The row is read FOR UPDATE and the new revision comes from nextRevision, so two
// operators saving at once are serialised into two revisions rather than one lost
// update, the revision the snapshot carries (R6) still names one policy, and it is
// above every revision stored or held by an enforcer, which they would otherwise refuse.
// The audit row holds the record before and after (R25): the before image is the row
// as this transaction found it, not as the browser last saw it, so the trail is
// correct even when the writer was working from a stale screen.
func (d *DB) WriteMaintenance(ctx context.Context, w MaintenanceWrite) (snapshot.MaintenanceRow, error) {
	title, err := marshalLocales(w.Title)
	if err != nil {
		return snapshot.MaintenanceRow{}, fmt.Errorf("write maintenance: title: %w", err)
	}
	message, err := marshalLocales(w.Message)
	if err != nil {
		return snapshot.MaintenanceRow{}, fmt.Errorf("write maintenance: message: %w", err)
	}
	exempt := append([]string{}, w.ExemptClasses...)
	sort.Strings(exempt)

	tx, err := d.Pool.Begin(ctx)
	if err != nil {
		return snapshot.MaintenanceRow{}, fmt.Errorf("write maintenance: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var before snapshot.MaintenanceRow
	err = tx.QueryRow(ctx,
		`SELECT `+maintenanceColumns+` FROM ops_maintenance WHERE id = 1 FOR UPDATE`).Scan(
		&before.Revision, &before.Mode, &before.BlockLogin, &before.StartsAt, &before.EndsAt,
		&before.WarnLeadSeconds, &before.ExemptClasses, &before.NoticeID, &before.Title,
		&before.Message, &before.UpdatedBy, &before.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return snapshot.MaintenanceRow{},
			fmt.Errorf("write maintenance: the maintenance row is missing (run ops migrate): %w", ErrNotFound)
	}
	if err != nil {
		return snapshot.MaintenanceRow{}, fmt.Errorf("write maintenance: read for update: %w", err)
	}
	if w.IfRevision != nil && *w.IfRevision != before.Revision {
		return snapshot.MaintenanceRow{}, &StaleRevisionError{Current: before.Revision}
	}
	// A write of the state the row already holds changes nothing: no new revision, no
	// audit row (R25, R48), so saving an unchanged form does not churn the enforcers.
	if sameMaintenance(before, w, exempt, title, message) {
		return before, nil
	}

	revision, err := nextRevision(ctx, tx)
	if err != nil {
		return snapshot.MaintenanceRow{}, fmt.Errorf("write maintenance: %w", err)
	}
	var after snapshot.MaintenanceRow
	err = tx.QueryRow(ctx,
		`UPDATE ops_maintenance
		    SET mode = $1, block_login = $2, starts_at = $3, ends_at = $4,
		        warn_lead_seconds = $5, exempt_classes = $6, title = $7::jsonb,
		        message = $8::jsonb, revision = $11,
		        updated_by = $9, updated_at = now(), notice_id = NULLIF($10, '')
		  WHERE id = 1
		 RETURNING `+maintenanceColumns,
		w.Mode, w.BlockLogin, w.StartsAt, w.EndsAt, w.WarnLeadSeconds, exempt,
		string(title), string(message), w.ActorID, w.NoticeID, revision).Scan(
		&after.Revision, &after.Mode, &after.BlockLogin, &after.StartsAt, &after.EndsAt,
		&after.WarnLeadSeconds, &after.ExemptClasses, &after.NoticeID, &after.Title,
		&after.Message, &after.UpdatedBy, &after.UpdatedAt)
	if err != nil {
		return snapshot.MaintenanceRow{}, fmt.Errorf("write maintenance: update: %w", err)
	}

	if err := insertMaintenanceAudit(ctx, tx, before, after, w); err != nil {
		return snapshot.MaintenanceRow{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return snapshot.MaintenanceRow{}, fmt.Errorf("write maintenance: commit: %w", err)
	}
	return after, nil
}

// AuditAction is the action every maintenance edit records in ops_audit. One value,
// so a reader of the trail does not have to guess which spellings mean the same act.
const AuditAction = "maintenance.update"

// maintenanceAuditBody is the jsonb shape ops_audit keeps for a maintenance row: the
// policy, without the audit's own bookkeeping about who wrote it.
type maintenanceAuditBody struct {
	Revision        int64             `json:"revision"`
	Mode            string            `json:"mode"`
	BlockLogin      bool              `json:"block_login"`
	StartsAt        *string           `json:"starts_at"`
	EndsAt          *string           `json:"ends_at"`
	WarnLeadSeconds int               `json:"warn_lead_seconds"`
	ExemptClasses   []string          `json:"exempt_classes"`
	Title           map[string]string `json:"title"`
	Message         map[string]string `json:"message"`
	UpdatedBy       string            `json:"updated_by"`
	UpdatedAt       string            `json:"updated_at"`
}

// insertMaintenanceAudit writes the before and after images. json.Marshal sorts a
// map's keys, so the same policy always produces the same bytes and two audit rows
// can be compared without decoding them.
func insertMaintenanceAudit(ctx context.Context, tx pgx.Tx, before, after snapshot.MaintenanceRow, w MaintenanceWrite) error {
	beforeBody, err := marshalAuditBody(before)
	if err != nil {
		return fmt.Errorf("write maintenance: audit before: %w", err)
	}
	afterBody, err := marshalAuditBody(after)
	if err != nil {
		return fmt.Errorf("write maintenance: audit after: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO ops_audit (actor_id, actor_name, action, reason, before, after)
		 VALUES ($1, $2, $3, $4, $5::jsonb, $6::jsonb)`,
		w.ActorID, w.ActorName, AuditAction, w.Reason, string(beforeBody), string(afterBody)); err != nil {
		return fmt.Errorf("write maintenance: audit: %w", err)
	}
	return nil
}

func marshalAuditBody(m snapshot.MaintenanceRow) ([]byte, error) {
	title := Locales(m.Title)
	message := Locales(m.Message)
	exempt := append([]string{}, m.ExemptClasses...)
	sort.Strings(exempt)
	return json.Marshal(maintenanceAuditBody{
		Revision:        m.Revision,
		Mode:            m.Mode,
		BlockLogin:      m.BlockLogin,
		StartsAt:        rfc3339(m.StartsAt),
		EndsAt:          rfc3339(m.EndsAt),
		WarnLeadSeconds: m.WarnLeadSeconds,
		ExemptClasses:   exempt,
		Title:           title,
		Message:         message,
		UpdatedBy:       m.UpdatedBy,
		UpdatedAt:       m.UpdatedAt.UTC().Format(time.RFC3339),
	})
}

// marshalLocales encodes a localised map for a jsonb column. A nil map is '{}', which
// is the column's own default rather than SQL NULL: the snapshot reads it as "no
// text", and a NULL would make every reader handle a second empty case.
func marshalLocales(m map[string]string) ([]byte, error) {
	if len(m) == 0 {
		return []byte(`{}`), nil
	}
	// json.Marshal escapes <, > and & into \u003c and friends, which would reach a
	// player's screen as those characters. The snapshot's encode() avoids the same
	// thing for the same reason, so the two agree byte for byte.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	if n := len(out); n > 0 && out[n-1] == '\n' {
		out = out[:n-1]
	}
	return out, nil
}

// Locales reads a jsonb localised map. Anything that is not a map decodes as empty
// rather than as an error: the column is written only through this package, but a
// hand-edited row must not make the console and the snapshot fail to load. Exported
// because the admin API renders the same column to a screen, and two decoders would
// eventually disagree about a value the other one dropped.
func Locales(raw []byte) map[string]string {
	out := map[string]string{}
	if len(raw) == 0 {
		return out
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return out
	}
	for key, value := range decoded {
		if text, ok := value.(string); ok && text != "" {
			out[key] = text
		}
	}
	return out
}

func rfc3339(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// sameMaintenance reports whether w would store exactly what before holds.
func sameMaintenance(before snapshot.MaintenanceRow, w MaintenanceWrite, exempt []string, title, message []byte) bool {
	held := append([]string{}, before.ExemptClasses...)
	sort.Strings(held)
	noticeID := ""
	if before.NoticeID != nil {
		noticeID = *before.NoticeID
	}
	return before.Mode == w.Mode && before.BlockLogin == w.BlockLogin &&
		sameInstant(before.StartsAt, w.StartsAt) && sameInstant(before.EndsAt, w.EndsAt) &&
		before.WarnLeadSeconds == w.WarnLeadSeconds && slices.Equal(held, exempt) && noticeID == w.NoticeID &&
		maps.Equal(Locales(before.Title), Locales(title)) && maps.Equal(Locales(before.Message), Locales(message))
}

func sameInstant(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}
