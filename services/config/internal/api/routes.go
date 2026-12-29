package api

import (
	"net/http"

	"github.com/otomo-live/otomo/services/config/internal/auth"
	"github.com/otomo-live/otomo/services/gatepolicy"
)

// Route is one endpoint this service serves, together with the least role that may
// call it.
//
// The path is the *external* path, prefix and all. Gateway forwards /api/admin/config/*
// without stripping the prefix — the same convention Auth's /auth/* routes follow —
// so a route registered here is the path a staff member's browser actually requests,
// and the table below can be read against design/02-config.md §5 line for line.
type Route struct {
	Method  string
	Path    string
	MinRole auth.Role
	// Class is the route's class in the ops gates' registry (02-ops-gates §9): admin.read
	// for a GET and admin.write for anything else. Neither is ever gated, so a maintenance
	// window never closes the console that ends it. A route outside the registry stops the
	// service at start-up (R26).
	Class gatepolicy.Class
}

// Pattern returns the string to register with net/http.ServeMux: "<METHOD> <path>".
func (r Route) Pattern() string {
	return r.Method + " " + r.Path
}

// CheckClasses is R26 for this service: every route names a class in the registry.
// config.go runs it before it opens anything, so a route nobody classified is a failed
// start rather than a route every window leaves open.
func CheckClasses() error { return checkClasses(Routes()) }

func checkClasses(routes []Route) error {
	for _, rt := range routes {
		if err := gatepolicy.CheckRoute(rt.Pattern(), rt.Class); err != nil {
			return err
		}
	}
	return nil
}

// Routes returns this service's route table: design/02-config.md §5, in the document's
// order, as the single place where a path and its required role are stated.
//
// Phase A registers the whole table with 501 placeholders behind it. Doing that now
// rather than as each handler lands is deliberate: the role boundaries are part of the
// service's external contract, they are what CFG-E3's Hurl tests assert, and a route
// that exists but is unimplemented is a much smaller problem than a route that is
// implemented but accidentally reachable by the wrong role.
//
// A fresh slice is returned per call so no caller can mutate the table for another.
func Routes() []Route {
	const (
		prefix = "/api/admin/config"

		read  = gatepolicy.ClassAdminRead
		write = gatepolicy.ClassAdminWrite
	)

	return []Route{
		// Namespaces.
		{http.MethodGet, prefix + "/namespaces", auth.RoleViewer, read},
		{http.MethodPost, prefix + "/namespaces", auth.RoleAdmin, write},

		// Archiving is the only way a namespace leaves the working set (there is no delete),
		// and it changes what a release may contain, so it is an admin act. Both are idempotent.
		{http.MethodPost, prefix + "/namespaces/{ns}/archive", auth.RoleAdmin, write},
		{http.MethodPost, prefix + "/namespaces/{ns}/unarchive", auth.RoleAdmin, write},

		// Schema: replacing one creates a new schema_version, so it is an admin act,
		// and so is merging a change set into it (design/18 §2.6).
		{http.MethodGet, prefix + "/namespaces/{ns}/schema", auth.RoleViewer, read},
		{http.MethodPut, prefix + "/namespaces/{ns}/schema", auth.RoleAdmin, write},
		{http.MethodPatch, prefix + "/namespaces/{ns}/schema", auth.RoleAdmin, write},

		// Drafts. Reading is open to viewers; saving is a live_ops act. PUT replaces
		// the document, PATCH merges a change set; the editor saves with PATCH from
		// every tab, and PUT stays for callers that mean "make it equal this"
		// (design/18 §2.1, E5).
		{http.MethodGet, prefix + "/namespaces/{ns}/draft", auth.RoleViewer, read},
		{http.MethodPut, prefix + "/namespaces/{ns}/draft", auth.RoleLiveOps, write},
		{http.MethodPatch, prefix + "/namespaces/{ns}/draft", auth.RoleLiveOps, write},
		{http.MethodPost, prefix + "/namespaces/{ns}/draft/validate", auth.RoleLiveOps, write},

		// Versions and diff.
		{http.MethodPost, prefix + "/namespaces/{ns}/versions", auth.RoleLiveOps, write},
		{http.MethodGet, prefix + "/namespaces/{ns}/versions", auth.RoleViewer, read},
		{http.MethodGet, prefix + "/namespaces/{ns}/versions/{v}", auth.RoleViewer, read},
		{http.MethodGet, prefix + "/namespaces/{ns}/diff", auth.RoleViewer, read},

		// Assets (§4a): opaque, typed content. /packs is the deprecated name for the same
		// two routes, kept for the deprecation window with the same roles.
		{http.MethodPost, prefix + "/assets", auth.RoleLiveOps, write},
		{http.MethodGet, prefix + "/assets", auth.RoleViewer, read},
		{http.MethodPost, prefix + "/packs", auth.RoleLiveOps, write},
		{http.MethodGet, prefix + "/packs", auth.RoleViewer, read},

		// A stored PNG or WebP, served to staff as a row icon (design/17 CFG-F5). Uploading
		// one is POST /assets?mode=image above; reading one is a viewer read.
		{http.MethodGet, prefix + "/images/{sha256}", auth.RoleViewer, read},

		// Chunked, resumable asset uploads (§4c): the same bar as the single-request upload.
		// Reading a session's progress is part of uploading, so it is live_ops too.
		{http.MethodPost, prefix + "/assets/uploads", auth.RoleLiveOps, write},
		{http.MethodGet, prefix + "/assets/uploads/{id}", auth.RoleLiveOps, read},
		{http.MethodPut, prefix + "/assets/uploads/{id}", auth.RoleLiveOps, write},
		{http.MethodDelete, prefix + "/assets/uploads/{id}", auth.RoleLiveOps, write},
		{http.MethodPost, prefix + "/assets/uploads/{id}/complete", auth.RoleLiveOps, write},

		// Releases. §5 gives publishing to `live` a higher bar than publishing to
		// `dev` or `staging`, and the table expresses that structurally rather than
		// in a handler: the literal path below is more specific than the wildcard
		// one, so ServeMux resolves a live publish against RoleAdmin. Gateway's
		// admin table is written the same way, with the same two entries.
		{http.MethodPost, prefix + "/channels/live/releases", auth.RoleAdmin, write},
		{http.MethodPost, prefix + "/channels/{ch}/releases", auth.RoleLiveOps, write},
		{http.MethodGet, prefix + "/channels/{ch}/releases", auth.RoleViewer, read},
		// What the release form prefills: a suggested message and minimum client version.
		{http.MethodGet, prefix + "/releases/suggest", auth.RoleViewer, read},

		// The update gate (02-ops-gates R14). The gate-only republish is
		// live_ops on every channel so a message can be fixed at 02:00; the handler keeps
		// minimums and the latest version at admin. The preview has no side effects.
		{http.MethodPost, prefix + "/channels/{ch}/client_update", auth.RoleLiveOps, write},
		{http.MethodPost, prefix + "/channels/{ch}/client_update/preview", auth.RoleViewer, write},

		// Rollback and promote change what live players receive, so both are admin.
		{http.MethodPost, prefix + "/channels/{ch}/rollback", auth.RoleAdmin, write},
		{http.MethodPost, prefix + "/channels/{ch}/promote", auth.RoleAdmin, write},

		// Change proposals: live_ops propose a release, promote or rollback and an admin
		// approves it. Withdrawing is the author's (the handler checks), so it is live_ops;
		// deciding is admin.
		{http.MethodPost, prefix + "/proposals", auth.RoleLiveOps, write},
		{http.MethodGet, prefix + "/proposals", auth.RoleViewer, read},
		{http.MethodGet, prefix + "/proposals/{id}", auth.RoleViewer, read},
		{http.MethodPost, prefix + "/proposals/{id}/withdraw", auth.RoleLiveOps, write},
		{http.MethodPost, prefix + "/proposals/{id}/approve", auth.RoleAdmin, write},
		{http.MethodPost, prefix + "/proposals/{id}/reject", auth.RoleAdmin, write},

		// The audit log, read by staff and by Dashboard.
		{http.MethodGet, prefix + "/audit", auth.RoleViewer, read},
	}
}
