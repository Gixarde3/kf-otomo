// Package servicekey authenticates the ops service's internal callers with static keys
// (decision D4, design/13-player-plane-plan.md), the scheme Patch, the Allocator and
// Session already use. It is a copy of services/patch/internal/servicekey rather than an
// import, because internal packages cannot be shared across modules; it differs only in
// that a route may admit several roles, as the snapshot does (02-ops-gates R4).
//
// A caller presents its key as Authorization: Bearer <key>. Each key lives in its own
// file under deploy/secrets/service_keys/, mounted read-only, named for the service that
// accepts it and the one that presents it: ops_gateway.key is accepted by ops and
// presented by the gateway.
//
// A missing, malformed or unknown key is 401. A key that matches a configured role the
// route does not admit is 403. The presented key is compared with every configured key
// in constant time, with no early exit.
package servicekey

import (
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
)

// Role names a caller.
type Role string

// The enforcers that read the snapshot (02-ops-gates §13).
const (
	RoleGateway Role = "gateway"
	RoleAuth    Role = "auth"
	RoleSession Role = "session"
)

// The staff roles the maintenance API admits, mirroring the ladder the gateway and
// the admin UI use (§7: `viewer` < `live_ops` < `admin`). An operator's browser
// never holds one of these keys: the caller is whatever sits between the console
// and this service, and the key it presents states which of the three bar it is
// allowed to act at.
const (
	RoleViewer  Role = "viewer"
	RoleLiveOps Role = "live_ops"
	RoleAdmin   Role = "admin"
)

// SnapshotRoles are the callers the snapshot admits: the enforcers that read it
// (02-ops-gates §13, R4). It is the one list of roles the service knows, so both the
// route's authorisation and the start-up check of OPS_SERVICE_KEY_PATHS read it: a role
// cannot be added to one without the other, and a role not listed here cannot be
// configured at all.
var SnapshotRoles = []Role{RoleGateway, RoleAuth, RoleSession}

// RoleGameServer is a game's own backend, when it sits between its clients and otomo
// and enforces the gates for them: a game whose client predates the X-Otomo-* headers,
// or speaks a protocol the gateway does not front. It reads the same snapshot, so the
// gate the console sets is the one that game's players meet.
const RoleGameServer Role = "game_server"

// OptionalSnapshotRoles are callers the snapshot admits only when the deployment gives
// them a key. Unlike SnapshotRoles, which every deployment runs and must key, a role here
// is absent from most deployments, and leaving it out is not a misconfiguration.
var OptionalSnapshotRoles = []Role{RoleGameServer}

// SnapshotReaders is every role the snapshot route admits: the required enforcers and
// the optional ones.
func SnapshotReaders() []Role {
	return append(append([]Role{}, SnapshotRoles...), OptionalSnapshotRoles...)
}

// MaintenanceRoles are the roles the maintenance API's key set may hold. Reading the
// record is open to every staff role and writing it is a live_ops or admin act (§7,
// OG-2, OG-10), so a deployment configures one key per role here and each route
// checks what it presents.
var MaintenanceRoles = []Role{RoleViewer, RoleLiveOps, RoleAdmin}

// MaintenanceReadRoles and MaintenanceWriteRoles are what each maintenance route
// admits (OG-10: a viewer reads the current state, live_ops and admin change it).
var (
	MaintenanceReadRoles  = []Role{RoleViewer, RoleLiveOps, RoleAdmin}
	MaintenanceWriteRoles = []Role{RoleLiveOps, RoleAdmin}
)

// UpdateGateReadRoles and UpdateGateWriteRoles are what each update gate route admits
// (OG-9: a viewer reads the gate and the sync status, live_ops and admin change it).
// The ladder is deliberately the maintenance one: both are live-ops state, and a person
// who may close the game may also refuse an old build.
var (
	UpdateGateRoles      = []Role{RoleViewer, RoleLiveOps, RoleAdmin}
	UpdateGateReadRoles  = []Role{RoleViewer, RoleLiveOps, RoleAdmin}
	UpdateGateWriteRoles = []Role{RoleLiveOps, RoleAdmin}
)

// minKeyBytes is the shortest decoded key accepted: a generated key is 32 random bytes.
const minKeyBytes = 32

// Keys is the set of accepted keys, one per role. Read-only after LoadKeys and safe for
// concurrent use.
type Keys struct {
	byRole map[Role][]byte
	// previous holds, per role, the key a rotation is retiring (PreviousSuffix), when
	// its file is present. It is accepted beside byRole's key and never presented.
	previous map[Role][]byte
	roles    []Role // fixed order, so every request compares in the same order
}

// decodeKey turns a key file's text into bytes; padded and unpadded base64url both work.
func decodeKey(text string) ([]byte, error) {
	text = strings.TrimRight(strings.TrimSpace(text), "=")
	return base64.RawURLEncoding.DecodeString(text)
}

// LoadKeys reads one key per role. Every problem is reported at once, key material never
// appears in an error, and two roles sharing a key is refused.
func LoadKeys(paths map[Role]string) (*Keys, error) {
	roles := make([]Role, 0, len(paths))
	for role := range paths {
		roles = append(roles, role)
	}
	sort.Slice(roles, func(i, j int) bool { return roles[i] < roles[j] })

	var problems []string
	keys := &Keys{byRole: make(map[Role][]byte, len(roles))}
	seen := map[string]Role{}
	for _, role := range roles {
		path := paths[role]
		raw, err := os.ReadFile(path)
		if err != nil {
			problems = append(problems, fmt.Sprintf("read %s key file %q: %v", role, path, err))
			continue
		}
		key, err := decodeKey(string(raw))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s key file %q is not base64url", role, path))
			continue
		}
		if len(key) < minKeyBytes {
			problems = append(problems, fmt.Sprintf("%s key file %q holds %d bytes, want at least %d", role, path, len(key), minKeyBytes))
			continue
		}
		if other, dup := seen[string(key)]; dup {
			problems = append(problems, fmt.Sprintf("%s and %s share a key", other, role))
			continue
		}
		seen[string(key)] = role
		keys.byRole[role] = key
		prev, problem := loadPrevious(role, path, seen)
		if problem != "" {
			problems = append(problems, problem)
			continue
		}
		if prev != nil {
			if keys.previous == nil {
				keys.previous = make(map[Role][]byte)
			}
			seen[string(prev)] = role
			keys.previous[role] = prev
		}
		keys.roles = append(keys.roles, role)
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("invalid service keys: %s", strings.Join(problems, "; "))
	}
	return keys, nil
}

// Authorize checks an Authorization header against the configured keys. It returns the
// matched role and 0 when that role is in allowed, 401 when the header is missing,
// malformed or matches no key, and 403 when it matches a role allowed does not hold. A
// nil *Keys matches nothing, so a service started without keys fails closed.
func (k *Keys) Authorize(header string, allowed ...Role) (Role, int) {
	token, ok := bearerToken(header)
	if !ok {
		return "", http.StatusUnauthorized
	}
	presented, decodeErr := decodeKey(token)

	var matched Role
	found := false
	if k != nil {
		// Every configured key is compared, whatever an earlier comparison found, so the
		// time taken does not depend on which key matched or on how much of it did.
		for _, candidate := range k.roles {
			same := k.matches(candidate, presented)
			if same && decodeErr == nil {
				matched, found = candidate, true
			}
		}
	}
	if !found {
		return "", http.StatusUnauthorized
	}
	if !slices.Contains(allowed, matched) {
		return matched, http.StatusForbidden
	}
	return matched, 0
}

// bearerToken returns the token of an "Authorization: Bearer <token>" header.
func bearerToken(header string) (string, bool) {
	scheme, rest, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token := strings.TrimSpace(rest)
	return token, token != ""
}

// ReadKey returns the key text in path, the one ops presents to another service. Like
// LoadKeys it refuses a short or malformed key, and its error never carries the key.
func ReadKey(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read service key: %w", err)
	}
	text := strings.TrimSpace(string(raw))
	key, err := decodeKey(text)
	if err != nil {
		return "", fmt.Errorf("service key %s is not base64url", path)
	}
	if len(key) < minKeyBytes {
		return "", fmt.Errorf("service key %s is too short", path)
	}
	return text, nil
}

// PreviousSuffix is appended to a key file's path to name the key a rotation is retiring.
// While that file exists, the service that accepts the key admits both for the role, so the
// caller can be restarted onto the new key without a refused call. Only the accepting side
// reads it; the presenting side always reads the key file itself. docs/guide/key-rotation.md
// has the procedure.
const PreviousSuffix = ".previous"

// loadPrevious reads path+PreviousSuffix under the rules LoadKeys applies to the key itself.
// No such file is the normal case and returns nil. A previous key that is another role's key
// is refused like any shared key; one equal to the role's own key is harmless. The problem,
// when not empty, names the role and the path and never the key.
func loadPrevious(role Role, path string, seen map[string]Role) ([]byte, string) {
	prevPath := path + PreviousSuffix
	raw, err := os.ReadFile(prevPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ""
	}
	if err != nil {
		return nil, fmt.Sprintf("read %s previous key file %q: %v", role, prevPath, err)
	}
	key, err := decodeKey(string(raw))
	if err != nil {
		return nil, fmt.Sprintf("%s previous key file %q is not base64url", role, prevPath)
	}
	if len(key) < minKeyBytes {
		return nil, fmt.Sprintf("%s previous key file %q holds %d bytes, want at least %d", role, prevPath, len(key), minKeyBytes)
	}
	if other, dup := seen[string(key)]; dup && other != role {
		return nil, fmt.Sprintf("%s and %s share a key", other, role)
	}
	return key, ""
}

// matches reports whether presented is role's key or, during a rotation, its previous key.
// Both comparisons run whenever a previous key is loaded, so the time taken does not say
// which of the two matched.
func (k *Keys) matches(role Role, presented []byte) bool {
	same := subtle.ConstantTimeCompare(presented, k.byRole[role])
	if prev, ok := k.previous[role]; ok {
		same |= subtle.ConstantTimeCompare(presented, prev)
	}
	return same == 1
}
