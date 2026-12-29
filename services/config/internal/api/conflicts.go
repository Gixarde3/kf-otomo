// The change-set wire contract for concurrent editing: design/18-concurrent-editing.md
// §2.1, §2.2 and §2.5.
//
// A save sends changes, not a document. This file holds the request shape both save
// endpoints accept, the 409 body the merge editor is built from, and the small amount of
// conversion between the store's decoded values and the wire's.

package api

import (
	"net/http"
	"time"

	"github.com/otomo-live/otomo/services/config/internal/auth"
	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// changeSetRequest is the PATCH body: §2.1's change set. Which base it must carry depends
// on the endpoint — a draft save sends base_revision, a schema save base_schema_version —
// so each handler checks that itself rather than the decoder guessing.
type changeSetRequest struct {
	BaseRevision      *int           `json:"base_revision"`
	BaseSchemaVersion *int           `json:"base_schema_version"`
	Changes           []store.Change `json:"changes"`
}

// draftChangeSet turns the request into a store change set, or explains what is wrong.
// A draft save is based on a revision, so a body carrying the schema spelling is refused
// instead of being silently ignored.
func (req changeSetRequest) draftChangeSet() (*store.ChangeSet, *validationError) {
	switch {
	case req.BaseRevision == nil && req.BaseSchemaVersion != nil:
		return nil, &validationError{"base_revision", "a draft save is based on base_revision, not base_schema_version"}
	case req.BaseRevision == nil:
		return nil, &validationError{"base_revision", "base_revision is required"}
	case *req.BaseRevision < 1:
		return nil, &validationError{"base_revision", "base_revision must be at least 1"}
	}
	return buildChangeSet(req.Changes, func(cs *store.ChangeSet) { cs.BaseRevision = *req.BaseRevision })
}

// schemaChangeSet is draftChangeSet's twin for §2.6.
func (req changeSetRequest) schemaChangeSet() (*store.ChangeSet, *validationError) {
	switch {
	case req.BaseSchemaVersion == nil && req.BaseRevision != nil:
		return nil, &validationError{"base_schema_version", "a schema save is based on base_schema_version, not base_revision"}
	case req.BaseSchemaVersion == nil:
		return nil, &validationError{"base_schema_version", "base_schema_version is required"}
	case *req.BaseSchemaVersion < 1:
		return nil, &validationError{"base_schema_version", "base_schema_version must be at least 1"}
	}
	return buildChangeSet(req.Changes, func(cs *store.ChangeSet) { cs.BaseSchemaVersion = *req.BaseSchemaVersion })
}

// buildChangeSet is the part both spellings share: a save has to carry at least one
// change, because an empty set would advance the revision and say nothing.
func buildChangeSet(changes []store.Change, withBase func(*store.ChangeSet)) (*store.ChangeSet, *validationError) {
	if len(changes) == 0 {
		return nil, &validationError{"changes", "changes must not be empty"}
	}
	cs := &store.ChangeSet{Changes: changes}
	withBase(cs)
	return cs, nil
}

// actorFrom is the audit actor for a verified request. A handler reached without claims
// (the server's own tests build requests that way) still saves, with an empty name; the
// alternative is refusing a request the gateway already authorized, which is the wrong
// layer to be strict in.
func actorFrom(r *http.Request) store.Entry {
	claims := auth.ClaimsFrom(r.Context())
	if claims == nil {
		return store.Entry{}
	}
	e := store.Entry{ActorID: claims.Subject, ActorName: claims.ActorName()}
	if claims.IsServiceAccount() {
		e.ActorKind, e.OnBehalfOf, e.ServiceAccountID = "service_account", claims.Subject, claims.SA
	}
	if claims.CLI {
		// The MCP server annotates its calls. The headers are client-asserted, so they
		// are recorded only for an agent token, as annotations, and never decide anything.
		e.Tool = r.Header.Get(HeaderTool)
		e.MCPRequestID = r.Header.Get(HeaderMCPRequestID)
		e.DryRun = r.Header.Get(HeaderDryRun) == "true"
	}
	return e
}

// Headers the MCP server sets on the calls it makes for an agent. Audit annotations only.
const (
	HeaderTool         = "X-Otomo-Tool"
	HeaderMCPRequestID = "X-Otomo-Mcp-Request-Id"
	HeaderDryRun       = "X-Otomo-Dry-Run"
)

// saveSummary is one row of §2.2's `saves` list: what a save produced, who made it, and
// the version the draft was built from.
type saveSummary struct {
	Revision    int       `json:"revision"`
	Actor       string    `json:"actor"`
	At          time.Time `json:"at"`
	BaseVersion *int      `json:"base_version"`
}

// saveSummaries maps the saved log onto the wire, newest last.
func saveSummaries(saves []store.SaveRef) []saveSummary {
	out := make([]saveSummary, 0, len(saves))
	for _, s := range saves {
		out = append(out, saveSummary{
			Revision:    s.Revision,
			Actor:       s.ActorName,
			At:          s.At,
			BaseVersion: s.BaseVersion,
		})
	}
	return out
}

// changedBy names the save that last touched a conflicted path (§2.3).
type changedBy struct {
	Revision int    `json:"revision"`
	Actor    string `json:"actor"`
}

// conflictEntry is one conflict in the 409 body. Path is a list of segments, as the client
// sent it: a string is an object property, an integer an array position.
//
// An absent `was` or `current` is written as null: JSON has one null, and the merge editor
// shows both as "nothing there", which is the right reading for a property that does not
// exist yet.
type conflictEntry struct {
	Change int   `json:"change"`
	Path   []any `json:"path"`
	// Op is the operation that was refused, so a resolution can be resent as the
	// operation that now holds (an add whose property appeared becomes a set).
	Op      store.OpVerb `json:"op"`
	Was     any          `json:"was"`
	Current any          `json:"current"`
	// WasPresent and CurrentPresent tell null apart from absent. The merge editor
	// needs the difference when it resends a resolved change: an element that is not
	// there holds differently from one that is null.
	WasPresent     bool   `json:"was_present"`
	CurrentPresent bool   `json:"current_present"`
	WholeArray     bool   `json:"whole_array,omitempty"`
	Reason         string `json:"reason"`
	// LastChangedBy is null when no retained save touched the path.
	LastChangedBy *changedBy `json:"last_changed_by"`
}

// pathSegments renders a decoded path as the wire's segment list.
func pathSegments(path []store.Segment) []any {
	out := make([]any, 0, len(path))
	for _, seg := range path {
		if seg.IsIndex {
			out = append(out, seg.Index)
		} else {
			out = append(out, seg.Key)
		}
	}
	return out
}

// conflictEntries maps the store's conflict reports onto the wire.
func conflictEntries(reports []store.ConflictReport) []conflictEntry {
	out := make([]conflictEntry, 0, len(reports))
	for _, r := range reports {
		entry := conflictEntry{
			Change:         r.Index,
			Path:           pathSegments(r.Path),
			Op:             r.Op,
			Current:        r.Current.JSON,
			WasPresent:     r.Was.Present,
			CurrentPresent: r.Current.Present,
			WholeArray:     r.WholeArray,
			Reason:         r.Reason,
		}
		if r.Was.Present {
			entry.Was = r.Was.JSON
		}
		if r.LastChangedBy != nil {
			entry.LastChangedBy = &changedBy{
				Revision: r.LastChangedBy.Revision,
				Actor:    r.LastChangedBy.ActorName,
			}
		}
		out = append(out, entry)
	}
	return out
}

// conflictDetails is the 409's details object. Exactly one of Draft and Schema is set: the
// editor needs the document as it now stands to resolve against.
type conflictDetails struct {
	Draft     *draftResponse  `json:"draft,omitempty"`
	Schema    *schemaResponse `json:"schema,omitempty"`
	Conflicts []conflictEntry `json:"conflicts"`
	Saves     []saveSummary   `json:"saves"`
}

// errSchemaRefused carries the compiler's sentence from the store's validate hook out to
// the handler, so a schema save whose result is not a valid JSON Schema is a 400 about the
// document rather than a 500 about the service.
type errSchemaRefused struct {
	message string
	// findings locates each problem when there is more than one place to fix (the table
	// keywords); nil for a compile failure, whose message already names its places.
	findings []schemaFinding
}

func (e *errSchemaRefused) Error() string { return e.message }

// schemaCheck refuses a merged schema that does not compile. It is the first step of
// schemaGuard.check (schema_checks.go), which is what the store runs.
func schemaCheck(body []byte) error {
	if _, err := schema.Compile(body); err != nil {
		return &errSchemaRefused{message: "schema is not a valid JSON Schema: " + describeCompileError(err)}
	}
	return nil
}
