package curation

import (
	"fmt"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/patch/internal/recording"
)

// builder accumulates a statement and its arguments, numbering placeholders as they are
// added so a filter can be appended without knowing how many came before it.
type builder struct {
	args []any
}

func (b *builder) arg(v any) string {
	b.args = append(b.args, v)
	return fmt.Sprintf("$%d", len(b.args))
}

// metaAt is the SQL expression for the value at a dotted path: NULL when the path does not
// exist, and the jsonb 'null' when the key exists and holds JSON null, so "missing" and
// "present but null" stay different things, which is what `exists` is defined on.
func (b *builder) metaAt(path string) string {
	return fmt.Sprintf("(r.meta #> %s::text[])", b.arg(pathElems(path)))
}

// num is the SQL expression for the value at x as a number, or NULL when it is not a JSON
// number. The CASE is not decoration: SQL does not promise to evaluate the arms of an AND
// in order, and casting a string to numeric would abort the whole statement, so the type
// test and the cast must be one expression that evaluates the cast only when it is safe.
func num(x string) string {
	return fmt.Sprintf("(CASE WHEN jsonb_typeof(%[1]s) = 'number' THEN (%[1]s)::numeric END)", x)
}

// selectSQL builds the statement that selects a rule's recordings: the window bound, every
// filter (all must hold), the order with its tie-break, and the limit.
//
// Everything variable travels as a bind argument: tag values, path elements, operands. The
// only text spliced into the statement is the fixed vocabulary below (an operator picked
// from a switch, a direction picked from a switch), so no field of a rule can alter the
// statement's shape. A rule has already passed validation by the time it gets here.
func selectSQL(c *Compiled, cutoff time.Time) (string, []any) {
	b := &builder{}
	// Listable, as the player list routes apply it: a recording staff withdrew, or a player
	// upload nobody approved, is never put in a list, whatever its tags and meta say.
	where := []string{"r.created_at >= " + b.arg(cutoff), recording.Listable}

	for _, f := range c.Filters {
		switch {
		case f.Tag != nil && f.Tag.Equals != nil:
			// Containment, the form the GIN index on tags answers.
			where = append(where, fmt.Sprintf("r.tags @> ARRAY[%s]::text[]", b.arg(*f.Tag.Equals)))
		case f.Tag != nil:
			// starts_with, not LIKE: '_' is a legal tag character and a LIKE wildcard.
			where = append(where, fmt.Sprintf(
				"EXISTS (SELECT 1 FROM unnest(r.tags) AS t(tag) WHERE starts_with(t.tag, %s))", b.arg(*f.Tag.Prefix)))
		default:
			where = append(where, metaPredicate(b, f.Meta))
		}
	}

	order := "r.created_at DESC, r.recording_id"
	if c.Order != nil {
		dir := "DESC"
		if c.Order.Direction == Asc {
			dir = "ASC"
		}
		// Records without a number sort last in either direction; the tie-break is the
		// same newest-first order the other list routes use.
		order = fmt.Sprintf("%s %s NULLS LAST, %s", num(b.metaAt(c.Order.Meta)), dir, order)
	}

	sql := fmt.Sprintf(`SELECT r.recording_id, r.created_at, r.tags, r.meta
		FROM recording r
		WHERE %s
		ORDER BY %s
		LIMIT %s`, strings.Join(where, "\n\t\t  AND "), order, b.arg(c.Limit))
	return sql, b.args
}

// metaPredicate renders one meta filter. A missing path fails every operator except
// `exists: false`, which is true exactly when the path is missing.
func metaPredicate(b *builder, m *MetaFilter) string {
	x := b.metaAt(m.Path)
	switch m.Op {
	case OpExists:
		if string(m.Value) == "false" {
			return x + " IS NULL"
		}
		return x + " IS NOT NULL"
	case OpEq:
		return fmt.Sprintf("(%s IS NOT NULL AND %s = %s::text::jsonb)", x, x, b.arg(string(m.Value)))
	case OpNe:
		return fmt.Sprintf("(%s IS NOT NULL AND %s <> %s::text::jsonb)", x, x, b.arg(string(m.Value)))
	case OpIn:
		return fmt.Sprintf("(%s IS NOT NULL AND EXISTS (SELECT 1 FROM jsonb_array_elements(%s::text::jsonb) AS e(v) WHERE e.v = %s))",
			x, b.arg(string(m.Value)), x)
	default:
		cmp := map[string]string{OpGt: ">", OpGte: ">=", OpLt: "<", OpLte: "<="}[m.Op]
		return fmt.Sprintf("(%s %s %s::text::numeric)", num(x), cmp, b.arg(string(m.Value)))
	}
}
