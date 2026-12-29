package gatepolicy

import "fmt"

// Class is one route class of 02-ops-gates §9. A class is a property of a route in code,
// so it cannot drift from the path.
type Class string

// The closed vocabulary (R27). Adding a class touches this module and every consumer.
const (
	ClassPatchRead         Class = "patch.read"
	ClassAuthLogin         Class = "auth.login"
	ClassAuthRefresh       Class = "auth.refresh"
	ClassSessionBoot       Class = "session.boot"
	ClassSessionRead       Class = "session.read"
	ClassSessionWrite      Class = "session.write"
	ClassMatchStart        Class = "match.start"
	ClassMatchResult       Class = "match.result"
	ClassEconomyRead       Class = "economy.read"
	ClassEconomyWrite      Class = "economy.write"
	ClassDiagnosticsUpload Class = "diagnostics.upload"
	ClassTelemetryWrite    Class = "telemetry.write"
	ClassAdminRead         Class = "admin.read"
	ClassAdminWrite        Class = "admin.write"
	ClassInternal          Class = "internal"
)

// ClassInfo describes one class.
type ClassInfo struct {
	Name string
	// Gated is false for the classes maintenance never blocks: patch.read and
	// auth.refresh (always exempt, R23) and admin.* and internal (never gated).
	Gated bool
	// Bound lists the routes the class is bound to today (§9), for the preview.
	Bound []string
}

// Classes is the registry (G3: the 02-ops-gates names). Exemptions are checked against
// it, and a service refuses to start with a route whose class is not in it (R26).
var Classes = []ClassInfo{
	{"patch.read", false, []string{"GET /patch/v1/{channel}/manifest", "GET /patch/v1/{channel}/client", "GET /patch/v1/blob/{sha256}"}},
	{"auth.login", true, []string{"POST /auth/anonymous", "POST /auth/steam", "POST /auth/identities/steam", "POST /auth/google", "POST /auth/identities/google", "POST /auth/oauth/{provider}", "POST /auth/identities/oauth/{provider}"}},
	{"auth.refresh", false, []string{"POST /auth/refresh", "POST /auth/logout", "GET /.well-known/jwks.json", "GET /auth/identities"}},
	{"session.boot", true, []string{"POST /api/player/session/me/init", "GET /api/player/session/me", "PATCH /api/player/session/me", "POST /api/player/session/presence/heartbeat"}},
	{"session.read", true, []string{"GET /api/player/session/friends", "GET /api/player/session/blocks", "GET /api/player/session/party", "GET /api/player/session/events", "GET /api/player/session/rank"}},
	{"session.write", true, []string{"friend, block and party mutations", "DELETE /auth/account", "DELETE /auth/identities/{method}", "PATCH /api/player/session/party/settings", "POST /api/player/session/party/ready"}},
	{"match.start", true, []string{"POST /api/player/session/party/launch", "POST /api/player/session/party/launch/ticket"}},
	{"match.result", true, nil},
	// Economy's player surface is served (#202), so the gateway binds it by method. Economy
	// enforcing on its own routes is still to be built (R40).
	{"economy.read", true, []string{"GET /api/player/economy/"}},
	{"economy.write", true, []string{"every other method on /api/player/economy/"}},
	// The crash upload binds the class that was reserved for client diagnostics; the telemetry batch
	// has a class of its own, so a maintenance window can exempt one without the other (design/36).
	{"diagnostics.upload", true, []string{"POST /api/player/telemetry/crash"}},
	{"telemetry.write", true, []string{"POST /api/player/telemetry/batch"}},
	{"admin.read", false, []string{"staff routes on gateway_dev, Session /api/admin/session/*, Config"}},
	{"admin.write", false, []string{"staff writes on gateway_dev, Session /api/admin/session/*, Config"}},
	{"internal", false, []string{"service-key routes: Patch /internal/*, Session's internal listener", "store and payment processor webhooks: POST /webhooks/economy/*"}},
}

// ClassNamed returns the class called name.
func ClassNamed(name string) (ClassInfo, bool) {
	for _, c := range Classes {
		if c.Name == name {
			return c, true
		}
	}
	return ClassInfo{}, false
}

// CheckRoute is R26 for one route: an error naming route unless c is in the registry. A
// service runs it over its table before it listens, so a route nobody classified is a
// failed start, and the guard test over the same table makes it a failed build.
func CheckRoute(route string, c Class) error {
	if c == "" {
		return fmt.Errorf("route %s has no class", route)
	}
	if _, ok := ClassNamed(string(c)); !ok {
		return fmt.Errorf("route %s: class %q is not in the registry", route, c)
	}
	return nil
}

// AlwaysExempt reports the two classes R23 says are exempt whatever a record says.
func AlwaysExempt(name string) bool { return name == "patch.read" || name == "auth.refresh" }

// NeverGated reports the classes R31's first rule allows outright: not maintenance and
// not the update check either. auth.refresh is exempt from maintenance alone, because a
// refresh is a client request too (R37). It is checked before any snapshot is read, so
// an enforcer with no snapshot still serves these (R36).
func NeverGated(c Class) bool {
	switch c {
	case ClassPatchRead, ClassAdminRead, ClassAdminWrite, ClassInternal:
		return true
	}
	return false
}
