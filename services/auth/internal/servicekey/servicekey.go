// Package servicekey authenticates Auth's internal callers with static keys: the scheme of
// services/session/internal/servicekey and services/patch/internal/servicekey (decision D4
// in design/13-player-plane-plan.md), kept here because Auth imports nothing from another
// service.
//
// A caller presents its key as Authorization: Bearer <key>. Each key lives in its own file
// under deploy/secrets/service_keys/, mounted read-only, and is valid for one role only.
// The file is named for the service that accepts it and the one that presents it:
// auth_session.key is accepted by Auth and presented by Session (design/21 §9).
//
// A missing, malformed or unknown key is 401. A key that belongs to another configured role
// is 403. The presented key is compared with every configured key in constant time, with no
// early exit.
package servicekey

import (
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/otomo-live/otomo/services/auth/internal/api"
)

// Role names a caller.
type Role string

// RoleSession is Session reading a player's linked accounts for the staff player page
// (design/21 §9).
const RoleSession Role = "session"

// minKeyBytes is the shortest decoded key accepted: a generated key is 32 random bytes.
const minKeyBytes = 32

// Keys is the set of accepted keys, one per role. Build it with LoadKeys; it is read-only
// afterwards and safe for concurrent use.
type Keys struct {
	byRole map[Role][]byte
	// previous holds, per role, the key a rotation is retiring (PreviousSuffix), when
	// its file is present. It is accepted beside byRole's key and never presented.
	previous map[Role][]byte
	roles    []Role // fixed order, so every request compares in the same order
}

func decodeKey(text string) ([]byte, error) {
	text = strings.TrimRight(strings.TrimSpace(text), "=")
	return base64.RawURLEncoding.DecodeString(text)
}

// LoadKeys reads one key file per role. Every problem is reported at once, and two roles
// sharing a key is refused, because the key is what tells the roles apart.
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

// FromBytes builds Keys from raw keys, for tests.
func FromBytes(byRole map[Role][]byte) *Keys {
	k := &Keys{byRole: map[Role][]byte{}}
	for role, key := range byRole {
		k.byRole[role] = key
		k.roles = append(k.roles, role)
	}
	sort.Slice(k.roles, func(i, j int) bool { return k.roles[i] < k.roles[j] })
	return k
}

// Require admits a request only with role's key.
func (k *Keys) Require(role Role, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r.Header.Get("Authorization"))
		if !ok {
			api.WriteError(w, r, http.StatusUnauthorized, "unauthorized", "missing or malformed bearer token")
			return
		}
		presented, decodeErr := decodeKey(token)

		var matched Role
		found := false
		if k != nil {
			for _, candidate := range k.roles {
				same := k.matches(candidate, presented)
				if same && decodeErr == nil {
					matched, found = candidate, true
				}
			}
		}
		if !found {
			api.WriteError(w, r, http.StatusUnauthorized, "unauthorized", "unknown key")
			return
		}
		if matched != role {
			api.WriteError(w, r, http.StatusForbidden, "forbidden", "key is not valid for this route")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func bearerToken(header string) (string, bool) {
	scheme, rest, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	return rest, rest != ""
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
