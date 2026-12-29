// Package servicekey authenticates the matchmaker's internal callers with static keys
// (decision D4, design/13-player-plane-plan.md), the scheme Patch, the Allocator, Session
// and ops already use. It is a copy of services/ops/internal/servicekey rather than an
// import, because internal packages cannot be shared across modules; only the role list
// differs.
//
// A caller presents its key as Authorization: Bearer *** Each key lives in its own
// file under deploy/secrets/service_keys/, mounted read-only, named for the service that
// accepts it and the one that presents it: matchmaker_allocator.key is accepted by the
// matchmaker and presented by the Allocator (03-matchmaker §8.3).
//
// A missing, malformed or unknown key is 401. A key that matches a configured role the
// route does not admit is 403. The presented key is compared with every configured key
// in constant time, with no early exit.
//
// The package also reads the key this service *presents* (LoadClientKey): the matchmaker's
// outbound credential is the one Economy's match-claim route admits. Reading it at start-up
// rather than per request is what makes a missing or truncated file a container that refuses to
// start instead of one that 401s every match end.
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

// The callers the internal listener admits.
const (
	// RoleAllocator is the Allocator: it registers the match it placed and the roster it was
	// given. It may not end a match — a caller that both named the roster and declared the
	// match over could settle a match it invented.
	RoleAllocator Role = "allocator"

	// RoleGameServer is a game server: it reports that the match it ran has ended. It may not
	// register a match or name a roster. The ended route answers with the roster this service
	// registered and ignores any player list the caller sends, so a game server cannot widen the
	// claim that authorises its own payout (T1).
	RoleGameServer Role = "gameserver"

	// RoleChat is the chat service reading who was in a formed match, so a match channel's
	// audience can be answered instead of guessed. It is read-only and narrow on purpose: the
	// only route it admits is the roster read, because a caller that holds a channel's audience
	// has no business registering or ending the match that audience belongs to. Its key is
	// matchmaker_chat.key, presented by chat.
	RoleChat Role = "chat"

	// RolePatch is Patch reading who was in a formed match, so a host's replay upload can be
	// checked against the roster: the players named on a replay must be a subset of it. Same
	// route and same read-only reach as chat's, with its own key so neither can use the other's.
	// Its key is matchmaker_patch.key, presented by Patch.
	RolePatch Role = "patch"

	// RoleSession is Session's privacy worker exporting and erasing one player's rows
	// (design/41-player-data-rights.md). Its key is matchmaker_session.key, presented by Session.
	// It is admitted on the two subject routes and nowhere else.
	RoleSession Role = "session"
)

// Roles are the callers the matchmaker admits. It is the one list of roles the service
// knows, so both route authorisation and key loading read it.
var Roles = []Role{RoleAllocator, RoleGameServer, RoleChat, RolePatch, RoleSession}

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
// appears in an error, and two roles sharing a key is refused: a shared key would make two
// callers indistinguishable, which is the whole thing a per-caller key exists to prevent — the
// Allocator and a game server must never hold the same secret.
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

// LoadClientKey reads a key this service presents — MATCHMAKER_ECONOMY_KEY_FILE,
// MATCHMAKER_ALLOCATOR_KEY_FILE — and returns its text, trimmed, ready to be sent as a bearer
// token.
//
// It applies the same rules the accepting side applies (base64url, at least 32 bytes), so a
// truncated file, an empty one or the wrong file entirely is a start-up failure. The alternative
// is a container that looks healthy and answers 401 to every match end, which nobody sees until a
// reward is missing.
func LoadClientKey(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the service key file %q: %w", path, err)
	}
	text := strings.TrimSpace(string(raw))
	key, err := decodeKey(text)
	if err != nil || len(key) < minKeyBytes {
		// The path is named; the content never is.
		return "", fmt.Errorf("the service key file %q does not hold a key (want %d base64url-encoded random bytes)", path, minKeyBytes)
	}
	return text, nil
}

// Authorize checks an Authorization header against the configured keys. It returns the matched
// role and 0 when that role is in allowed, 401 when the header is missing, malformed or
// matches no key, and 403 when it matches a role allowed does not hold. A nil *Keys matches
// nothing, so a service started without keys fails closed.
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
