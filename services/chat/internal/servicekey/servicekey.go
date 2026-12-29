// Package servicekey authenticates chat's internal callers with static keys (decision D4,
// design/13-player-plane-plan.md), the scheme every internal listener in this platform
// uses. It is a copy of the matchmaker's rather than an import, because internal packages
// cannot be shared across modules; only the role list differs.
//
// Chat has exactly one kind of caller: an adapter. An adapter holds a client socket and
// speaks that client's own protocol, so it is the process that knows which player a
// message is from — it presents its key as Authorization: Bearer <key> and names the
// player in X-Otomo-Player. That is the whole of the trust here: the key identifies the
// adapter, and chat believes the adapter about the player because a compromised adapter
// can already speak as any player it serves.
//
// A missing, malformed or unknown key is 401. A key that matches a configured role the
// route does not admit is 403. The presented key is compared with every configured key in
// constant time, with no early exit.
//
// The package also reads the keys this service *presents* (LoadClientKey): session_chat,
// economy_chat and patch_chat. Reading them at start-up rather than per call is what makes
// a missing or truncated file a container that refuses to start instead of one that 401s
// every send.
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

// RoleAdapter is an adapter: the process that holds a client's socket and translates its
// chat protocol into these routes.
const RoleAdapter Role = "adapter"

// RoleSession is Session's privacy orchestrator exporting or erasing one player's chat data
// (chat_session.key, design/41). It is admitted on the two subject routes and nowhere else: the
// caller that erases a player has no business sending as one.
const RoleSession Role = "session"

// Roles are the callers chat admits. It is the one list of roles the service knows, so both
// route authorisation and key loading read it.
var Roles = []Role{RoleAdapter, RoleSession}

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

// LoadKeys reads one key per role. Every problem is reported at once and key material never
// appears in an error.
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

// LoadClientKey reads a key this service presents — CHAT_SESSION_KEY_FILE,
// CHAT_ECONOMY_KEY_FILE, CHAT_PATCH_KEY_FILE — and returns its text, trimmed, ready to be
// sent as a bearer token.
//
// It applies the same rules the accepting side applies (base64url, at least 32 bytes), so a
// truncated file, an empty one or the wrong file entirely is a start-up failure rather than
// a container that looks healthy and 401s every membership check.
func LoadClientKey(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the service key file %q: %w", path, err)
	}
	text := strings.TrimSpace(string(raw))
	key, err := decodeKey(text)
	if err != nil || len(key) < minKeyBytes {
		return "", fmt.Errorf("the service key file %q does not hold a key (want %d base64url-encoded random bytes)", path, minKeyBytes)
	}
	return text, nil
}

// Authorize checks an Authorization header against the configured keys. It returns the
// matched role and 0 when that role is in allowed, 401 when the header is missing,
// malformed or matches no key, and 403 when it matches a role allowed does not hold. A nil
// *Keys matches nothing, so a service started without keys fails closed.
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

// bearerToken returns the token of an "Authorization: Bearer ***" header.
func bearerToken(header string) (string, bool) {
	scheme, rest, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	token := strings.TrimSpace(rest)
	return token, token != ""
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
