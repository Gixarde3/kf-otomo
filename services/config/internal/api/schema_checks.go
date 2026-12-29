// Schema save checks: what Config refuses or warns about when a schema version is
// written, beyond "is this valid JSON Schema".
//
//  1. The table keywords must make sense (design/17 §2.1): a key names a text or
//     whole-number column, a reference names a namespace and a table that exists, is
//     keyed, and has a key of the reference's type. Broken ones refuse the save (400).
//  2. A namespace that references this one must still find its table and key. A save that
//     removes a referenced table, its key, or changes the key's type is refused (400): the
//     fix is to change the referencing namespace first.
//  3. Data the new schema would break is refused with 409 breaking_change, listing each
//     value: the working draft and the latest version, validated and key- and
//     reference-checked under the old and the new schema. Only what the new schema breaks
//     counts, so a draft that was already mid-edit does not block an unrelated change.
//     Sending accept_breaking=true saves anyway; the list comes back as warnings, and the
//     audit entry records that the admin accepted it.
//
// Warnings that never block (a stray keyword, a key that is not required) come back on
// the 200 as `warnings`.

package api

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/store"
	"github.com/otomo-live/otomo/services/config/internal/tables"
)

// maxFindings bounds the findings one refusal carries.
const maxFindings = 100

// schemaFinding is one thing a schema save found: where (source names the document the
// pointer is into: "schema", "draft", "version 4", or another namespace's schema), and
// what.
type schemaFinding struct {
	Source  string `json:"source"`
	Pointer string `json:"pointer"`
	Message string `json:"message"`
}

func findingsFrom(source string, issues []schema.Issue) []schemaFinding {
	out := make([]schemaFinding, 0, len(issues))
	for _, is := range issues {
		out = append(out, schemaFinding{Source: source, Pointer: is.Pointer, Message: is.Message})
	}
	return out
}

func capFindings(f []schemaFinding) []schemaFinding {
	if len(f) > maxFindings {
		return f[:maxFindings]
	}
	return f
}

// describeFindings is a one-line summary for the error message: up to three findings.
func describeFindings(f []schemaFinding) string {
	parts := make([]string, 0, 3)
	for _, x := range f {
		if len(parts) == 3 {
			break
		}
		at := x.Pointer
		if at == "" {
			at = "/"
		}
		parts = append(parts, fmt.Sprintf("%s at %s: %s", x.Source, at, x.Message))
	}
	return strings.Join(parts, "; ")
}

// errBreakingChange is the 409 refusal: the new schema would make existing data invalid.
type errBreakingChange struct {
	findings []schemaFinding
}

func (e *errBreakingChange) Error() string {
	return fmt.Sprintf("schema change breaks %d values in existing data", len(e.findings))
}

// schemaGuard is one schema save's check. It is built per request, because what it
// learns (the warnings) goes back on that request's response.
type schemaGuard struct {
	h              *Handlers
	acceptBreaking bool
	warnings       []schemaFinding
	// accepted is the breakage acceptBreaking let through. It is also the tail of
	// warnings; a schema proposal shows it to the reviewer on its own.
	accepted []schemaFinding
}

// plainWarnings is warnings without the accepted breakage.
func (g *schemaGuard) plainWarnings() []schemaFinding {
	return g.warnings[:len(g.warnings)-len(g.accepted)]
}

// readAcceptBreaking parses the accept_breaking query parameter.
func readAcceptBreaking(r *http.Request) (bool, string) {
	raw := strings.TrimSpace(r.URL.Query().Get("accept_breaking"))
	if raw == "" {
		return false, ""
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		return false, "accept_breaking must be true or false"
	}
	return v, ""
}

// check is the store.SchemaCheck. It runs inside the save's transaction.
func (g *schemaGuard) check(env *store.SchemaEnv, next []byte) error {
	if err := schemaCheck(next); err != nil {
		return err
	}

	model, rep := tables.Read(next)
	refused := findingsFrom("schema", rep.Errors)
	g.warnings = append(g.warnings, findingsFrom("schema", rep.Warnings)...)

	outgoing, err := g.outgoing(env, model)
	if err != nil {
		return err
	}
	refused = append(refused, outgoing...)

	incoming, err := g.incoming(env, model)
	if err != nil {
		return err
	}
	refused = append(refused, incoming...)

	if len(refused) > 0 {
		refused = capFindings(refused)
		return &errSchemaRefused{
			message:  "the schema's keys or references are broken: " + describeFindings(refused),
			findings: refused,
		}
	}

	breaking, err := g.breaking(env, next, model)
	if err != nil {
		return err
	}
	if len(breaking) == 0 {
		return nil
	}
	breaking = capFindings(breaking)
	if !g.acceptBreaking {
		return &errBreakingChange{findings: breaking}
	}
	g.warnings = append(g.warnings, breaking...)
	g.accepted = breaking
	env.AuditDetails = map[string]any{"accepted_breaking": len(breaking)}
	return nil
}

// outgoing checks each reference this schema makes lands on a keyed table of its type.
func (g *schemaGuard) outgoing(env *store.SchemaEnv, model tables.Model) ([]schemaFinding, error) {
	var out []schemaFinding
	targets := map[string]*tables.Model{}
	for _, ref := range model.Refs {
		target, seen := targets[ref.Namespace]
		if !seen {
			if ref.Namespace == env.Namespace {
				target = &model
			} else {
				s, ok, err := env.LatestSchemaOf(ref.Namespace)
				if err != nil {
					return nil, err
				}
				if ok {
					m, _ := tables.Read(s.Body)
					target = &m
				}
			}
			targets[ref.Namespace] = target
		}
		at := ref.SchemaPointer + "/" + tables.RefKeyword
		if target == nil {
			out = append(out, schemaFinding{Source: "schema", Pointer: at,
				Message: fmt.Sprintf("the namespace %s does not exist", ref.Namespace)})
			continue
		}
		if problem := tables.TargetProblem(ref, *target); problem != "" {
			out = append(out, schemaFinding{Source: "schema", Pointer: at, Message: problem})
		}
	}
	return out, nil
}

// incoming checks every other namespace's references into this one still land. A
// reference that was already broken before this change is not this change's fault and
// is left alone, so one stale namespace cannot freeze this one's schema.
func (g *schemaGuard) incoming(env *store.SchemaEnv, model tables.Model) ([]schemaFinding, error) {
	others, err := env.Referencing()
	if err != nil {
		return nil, err
	}
	before, _ := tables.Read(env.Current.Body)
	var out []schemaFinding
	for _, other := range others {
		m, _ := tables.Read(other.Body)
		for _, ref := range m.Refs {
			if ref.Namespace != env.Namespace {
				continue
			}
			problem := tables.TargetProblem(ref, model)
			if problem == "" || tables.TargetProblem(ref, before) != "" {
				continue
			}
			out = append(out, schemaFinding{
				Source:  other.Namespace + " schema",
				Pointer: ref.SchemaPointer + "/" + tables.RefKeyword,
				Message: fmt.Sprintf("%s references %s here: %s; change that namespace first",
					other.Namespace, ref.Table, problem),
			})
		}
	}
	return out, nil
}

// breaking lists what the new schema makes invalid in the draft and the latest version
// that the old schema did not.
func (g *schemaGuard) breaking(env *store.SchemaEnv, next []byte, model tables.Model) ([]schemaFinding, error) {
	newCompiled, err := schema.Compile(next)
	if err != nil {
		return nil, err
	}
	oldCompiled, err := g.h.Schemas.Get(env.Namespace, env.Current.SchemaVersion, env.Current.Body)
	if err != nil {
		return nil, fmt.Errorf("compile current schema: %w", err)
	}
	oldModel, _ := tables.Read(env.Current.Body)

	draft, err := env.Draft()
	if err != nil {
		return nil, err
	}
	type source struct {
		name string
		body []byte
	}
	sources := []source{{"draft", draft}}
	latest, ok, err := env.LatestVersion()
	if err != nil {
		return nil, err
	}
	if ok && !store.SameJSON(latest.Body, draft) {
		sources = append(sources, source{fmt.Sprintf("version %d", latest.Version), latest.Body})
	}

	var out []schemaFinding
	for _, src := range sources {
		if isEmptyObject(src.body) {
			// A new namespace's draft is {}: there is no data yet to break, and its
			// first real schema is expected to require fields the draft lacks.
			continue
		}
		after, err := documentIssues(env, newCompiled, model, src.body)
		if err != nil {
			return nil, err
		}
		if len(after) == 0 {
			continue
		}
		before, err := documentIssues(env, oldCompiled, oldModel, src.body)
		if err != nil {
			return nil, err
		}
		already := make(map[schema.Issue]bool, len(before))
		for _, is := range before {
			already[is] = true
		}
		for _, is := range after {
			if !already[is] {
				out = append(out, schemaFinding{Source: src.name, Pointer: is.Pointer, Message: is.Message})
			}
		}
	}
	return out, nil
}

// documentIssues is everything wrong with doc under one schema: JSON Schema, keys and
// references (against each target's latest version).
func documentIssues(env *store.SchemaEnv, compiled *jsonschema.Schema, model tables.Model, body []byte) ([]schema.Issue, error) {
	issues, err := schema.Validate(compiled, body)
	if err != nil {
		return nil, err
	}
	more, err := tableIssues(env, model, body)
	if err != nil {
		return nil, err
	}
	return append(issues, more...), nil
}

// tableIssues is doc's key and reference problems under model, with references resolved
// against each target namespace's latest version (D3). It reads nothing when the schema
// declares no keys or references.
func tableIssues(env *store.SchemaEnv, model tables.Model, body []byte) ([]schema.Issue, error) {
	if !model.HasAnnotations() {
		return nil, nil
	}
	doc, err := tables.Decode(body)
	if err != nil {
		return nil, err
	}
	issues := tables.KeyIssues(model, doc)
	resolve, failed := latestResolver(env, model, doc)
	issues = append(issues, tables.RefIssues(model, doc, resolve)...)
	if *failed != nil {
		return nil, *failed
	}
	return issues, nil
}

// latestResolver resolves references against the latest version of each target, and a
// reference into the document's own namespace against the document itself. A read error
// is kept in *failed rather than reported as a dangling reference.
func latestResolver(env *store.SchemaEnv, self tables.Model, selfDoc any) (tables.Resolver, *error) {
	var failed error
	cache := map[[2]string]tables.Target{}
	resolve := func(ref tables.Ref) tables.Target {
		key := [2]string{ref.Namespace, ref.Table}
		if t, ok := cache[key]; ok {
			return t
		}
		t := func() tables.Target {
			if ref.Namespace == env.Namespace {
				table, ok := self.TableAt(ref.Table)
				if !ok || table.Key == "" {
					return tables.Target{Problem: tables.TargetProblem(ref, self)}
				}
				return tables.Target{Keys: tables.Keys(table, selfDoc)}
			}
			v, ok, err := env.LatestVersionOf(ref.Namespace)
			if err != nil {
				failed = err
				return tables.Target{Keys: map[string]bool{}}
			}
			if !ok {
				return tables.Target{Problem: fmt.Sprintf("%s has no version yet, so there are no rows to reference", ref.Namespace)}
			}
			return targetFrom(ref, v)
		}()
		cache[key] = t
		return t
	}
	return resolve, &failed
}

// targetFrom reads the keys a reference can match from one version of its target, under
// the schema that version was cut with.
func targetFrom(ref tables.Ref, v store.VersionData) tables.Target {
	m, _ := tables.Read(v.SchemaBody)
	if problem := tables.TargetProblem(ref, m); problem != "" {
		return tables.Target{Problem: fmt.Sprintf("%s version %d: %s", ref.Namespace, v.Version, problem)}
	}
	table, _ := m.TableAt(ref.Table)
	doc, err := tables.Decode(v.Body)
	if err != nil {
		return tables.Target{Problem: fmt.Sprintf("%s version %d is not readable", ref.Namespace, v.Version)}
	}
	return tables.Target{Keys: tables.Keys(table, doc)}
}

func isEmptyObject(body []byte) bool {
	doc, err := tables.Decode(body)
	if err != nil {
		return false
	}
	obj, ok := doc.(map[string]any)
	return ok && len(obj) == 0
}

// writeSchemaGuardError answers the guard's refusals and reports whether err was one.
func writeSchemaGuardError(w http.ResponseWriter, r *http.Request, err error, warnings []schemaFinding) bool {
	var refused *errSchemaRefused
	if errors.As(err, &refused) {
		var details any
		if len(refused.findings) > 0 {
			details = map[string]any{"errors": refused.findings}
		}
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", refused.message, details)
		return true
	}
	var breaking *errBreakingChange
	if errors.As(err, &breaking) {
		if warnings == nil {
			warnings = []schemaFinding{}
		}
		WriteErrorDetails(w, r, http.StatusConflict, "breaking_change",
			fmt.Sprintf("this schema would make %d value(s) in existing data invalid: %s. Fix the data first, or save again with accept_breaking=true",
				len(breaking.findings), describeFindings(breaking.findings)),
			map[string]any{"errors": breaking.findings, "warnings": warnings})
		return true
	}
	return false
}
