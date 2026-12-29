package api

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/otomo-live/otomo/services/fleet/internal/auth"
	"github.com/otomo-live/otomo/services/fleet/internal/federation"
	"github.com/otomo-live/otomo/services/fleet/internal/pki"
	"github.com/otomo-live/otomo/services/fleet/internal/store"
	"github.com/otomo-live/otomo/services/fleet/internal/token"
)

// Console federation's staff routes (design/48-console-federation-and-multi-host.md §4). Every one is
// admin, like the region writes: adding a member and minting its token decide which other control
// planes this console may operate. They ride gateway_dev's /api/admin/fleet/ row, which is admin.

// FederationPrefix is where the federation routes live.
const FederationPrefix = AdminPrefix + "/federation"

// FederationRoutes is the federation half of the route table.
func FederationRoutes() []Route {
	return []Route{
		{Method: http.MethodGet, Path: FederationPrefix, MinRole: auth.RoleAdmin, Class: "admin.write"},
		{Method: http.MethodPost, Path: FederationPrefix + "/members", MinRole: auth.RoleAdmin, Class: "admin.write"},
		{Method: http.MethodPost, Path: FederationPrefix + "/members/{member}/tokens", MinRole: auth.RoleAdmin, Class: "admin.write"},
		{Method: http.MethodDelete, Path: FederationPrefix + "/members/{member}", MinRole: auth.RoleAdmin, Class: "admin.write"},
	}
}

// AllRoutes is the whole table the server registers: the regions' routes and federation's.
func AllRoutes() []Route { return append(Routes(), FederationRoutes()...) }

// FederationDeps is what the federation handlers need beyond Deps.
type FederationDeps struct {
	Store   store.FederationStore
	Console *federation.Console
}

func federationHandlers(d Deps) map[string]http.Handler {
	r := FederationRoutes()
	if d.Federation == nil {
		off := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			WriteError(w, r, http.StatusNotFound, "not_available", "console federation is not set up on this control plane")
		})
		out := map[string]http.Handler{}
		for _, rt := range r {
			out[rt.Pattern()] = off
		}
		return out
	}
	return map[string]http.Handler{
		r[0].Pattern(): http.HandlerFunc(d.federationView),
		r[1].Pattern(): http.HandlerFunc(d.createMember),
		r[2].Pattern(): http.HandlerFunc(d.mintMemberToken),
		r[3].Pattern(): http.HandlerFunc(d.removeMember),
	}
}

type memberOut struct {
	ID           string     `json:"id"`
	Label        string     `json:"label"`
	URL          string     `json:"url"`
	Status       string     `json:"status"` // pending (no certificate yet), enrolled, removed
	CreatedAt    time.Time  `json:"created_at"`
	RemovedAt    *time.Time `json:"removed_at"`
	CertNotAfter *time.Time `json:"cert_not_after"`
	Warnings     []string   `json:"warnings"`
}

type federationView struct {
	Console  string      `json:"console"`
	LinkURL  string      `json:"link_url"`
	CAPin    string      `json:"ca_pin"`
	Members  []memberOut `json:"members"`
	Boundary string      `json:"boundary"`
}

// memberCertWarning is how long before a member's listener certificate expires the view warns: a
// member renews by enrolling again, which takes an operator.
const memberCertWarning = 14 * 24 * time.Hour

func (d Deps) federationView(w http.ResponseWriter, r *http.Request) {
	fs := d.Federation.Store
	members, err := fs.ListMembers(r.Context())
	if err != nil {
		d.internal(w, r, "list members", err)
		return
	}
	certs, err := fs.ListMemberCerts(r.Context())
	if err != nil {
		d.internal(w, r, "list member certificates", err)
		return
	}
	now := d.Now()
	latest := map[string]time.Time{}
	for _, c := range certs {
		if c.RevokedAt == nil && c.NotAfter.After(latest[c.Member]) {
			latest[c.Member] = c.NotAfter
		}
	}
	out := federationView{
		Console: d.Jurisdiction, LinkURL: d.LinkURL, CAPin: d.CA.Pin(), Members: []memberOut{},
		Boundary: "operational data only: health, versions, capacity, releases, alerts and aggregate metrics; never a member's players",
	}
	for _, m := range members {
		mo := memberOut{ID: m.ID, Label: m.Label, URL: m.URL, CreatedAt: m.CreatedAt, RemovedAt: m.RemovedAt, Warnings: []string{}}
		switch na, ok := latest[m.ID]; {
		case !m.Active():
			mo.Status = "removed"
		case !ok:
			mo.Status = "pending"
			mo.Warnings = append(mo.Warnings, "not_enrolled")
		default:
			mo.Status = "enrolled"
			mo.CertNotAfter = &na
			switch {
			case !now.Before(na):
				mo.Warnings = append(mo.Warnings, "cert_expired")
			case na.Sub(now) < memberCertWarning:
				mo.Warnings = append(mo.Warnings, "cert_expiring")
			}
		}
		out.Members = append(out.Members, mo)
	}
	writeJSON(w, http.StatusOK, out)
}

type memberBody struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	URL   string `json:"url"`
}

func (d Deps) createMember(w http.ResponseWriter, r *http.Request) {
	var body memberBody
	if !decode(w, r, &body) {
		return
	}
	if !pki.ValidID(body.ID) {
		WriteError(w, r, http.StatusBadRequest, "invalid_member", "a member id is its jurisdiction id: 1-32 lowercase letters, digits and dashes")
		return
	}
	if body.ID == d.Jurisdiction {
		WriteError(w, r, http.StatusConflict, "member_exists", "that is this control plane's own jurisdiction")
		return
	}
	if err := federation.ValidURL(body.URL); err != nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_url", err.Error())
		return
	}
	label := strings.TrimSpace(body.Label)
	if len(label) > 80 || strings.IndexFunc(label, func(c rune) bool { return !unicode.IsPrint(c) }) >= 0 {
		WriteError(w, r, http.StatusBadRequest, "invalid_label", "a label is at most 80 printable characters")
		return
	}
	m := store.Member{ID: body.ID, Label: label, URL: body.URL, CreatedAt: d.Now(), CreatedBy: actor(r)}
	switch err := d.Federation.Store.CreateMember(r.Context(), m); {
	case errors.Is(err, store.ErrExists):
		WriteError(w, r, http.StatusConflict, "member_exists", "a member with this id exists or existed; ids are not reused")
		return
	case err != nil:
		d.internal(w, r, "create member", err)
		return
	}
	d.Log.LogAttrs(r.Context(), slog.LevelInfo, "federation member added", slog.String("member", m.ID), slog.String("actor", m.CreatedBy))
	d.syncFederation(r)
	writeJSON(w, http.StatusCreated, memberOut{ID: m.ID, Label: m.Label, URL: m.URL, Status: "pending", CreatedAt: m.CreatedAt, Warnings: []string{"not_enrolled"}})
}

func (d Deps) mintMemberToken(w http.ResponseWriter, r *http.Request) {
	member := r.PathValue("member")
	var body tokenBody
	if r.ContentLength != 0 && !decode(w, r, &body) {
		return
	}
	ttl := d.TokenTTL
	if body.TTL != "" {
		v, err := time.ParseDuration(body.TTL)
		if err != nil || v < 5*time.Minute || v > d.TokenMaxTTL {
			WriteError(w, r, http.StatusBadRequest, "invalid_ttl", "ttl is a duration from 5m to "+d.TokenMaxTTL.String())
			return
		}
		ttl = v
	}
	tok, err := token.New(d.Jurisdiction, member, d.CA.Pin(), d.LinkURL)
	if err != nil {
		WriteError(w, r, http.StatusNotFound, "member_not_found", "no such member")
		return
	}
	now := d.Now()
	rec := store.MemberToken{ID: tok.ID, Member: member, SecretHash: token.SecretHash(tok.Secret), CreatedAt: now, CreatedBy: actor(r), ExpiresAt: now.Add(ttl)}
	switch err := d.Federation.Store.CreateMemberToken(r.Context(), rec); {
	case errors.Is(err, store.ErrNotFound):
		WriteError(w, r, http.StatusNotFound, "member_not_found", "no such member")
		return
	case errors.Is(err, store.ErrRemoved):
		WriteError(w, r, http.StatusConflict, "member_removed", "the member has been removed")
		return
	case err != nil:
		d.internal(w, r, "create member token", err)
		return
	}
	d.Log.LogAttrs(r.Context(), slog.LevelInfo, "federation token minted",
		slog.String("member", member), slog.String("token_id", tok.ID), slog.Time("expires_at", rec.ExpiresAt), slog.String("actor", rec.CreatedBy))
	writeJSON(w, http.StatusCreated, map[string]any{
		"token": tok.EncodeFederation(), "token_id": tok.ID, "console": d.Jurisdiction, "member": member,
		"expires_at": rec.ExpiresAt, "link_url": d.LinkURL,
	})
}

func (d Deps) removeMember(w http.ResponseWriter, r *http.Request) {
	member := r.PathValue("member")
	switch err := d.Federation.Store.RemoveMember(r.Context(), member, actor(r), d.Now()); {
	case errors.Is(err, store.ErrNotFound):
		WriteError(w, r, http.StatusNotFound, "member_not_found", "no such member")
		return
	case errors.Is(err, store.ErrRemoved):
		WriteError(w, r, http.StatusConflict, "member_removed", "the member has already been removed")
		return
	case err != nil:
		d.internal(w, r, "remove member", err)
		return
	}
	d.Log.LogAttrs(r.Context(), slog.LevelWarn, "federation member removed: the console stops reaching it at the next sync",
		slog.String("member", member), slog.String("actor", actor(r)))
	d.syncFederation(r)
	writeJSON(w, http.StatusOK, map[string]any{"id": member, "status": "removed"})
}

// syncFederation rewrites the console directory at once, so a removal reaches gateway_dev now and
// not at the next periodic sync.
func (d Deps) syncFederation(r *http.Request) {
	if d.Federation.Console == nil {
		return
	}
	if err := d.Federation.Console.Sync(r.Context()); err != nil {
		d.Log.LogAttrs(r.Context(), slog.LevelWarn, "federation: cannot write the console directory", slog.Any("error", err))
	}
}
