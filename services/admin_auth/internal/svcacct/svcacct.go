// Package svcacct holds the pure rules of service accounts: the secret format and its
// keyed hash, the scope model and its validation, the lifetime bounds, and the role cap.
//
// A service account is the persistent counterpart of an agent hand-off token. A person
// who is an admin creates one, it holds a long-lived secret (shown once), and the agent
// exchanges that secret for short-lived access tokens that are ordinary staff tokens
// (token.Signer.IssueCLI plus the `sa` and `scp` claims), so every verifier downstream
// keeps verifying the same JWTs. Nothing in this package touches the database or HTTP,
// which keeps every rule unit-testable without Postgres.
package svcacct

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// SecretPrefix starts every service-account secret. It lets the MCP server and the
	// CLI tell a secret from an access token, and lets log redaction find one.
	SecretPrefix = "otsa_"

	// MaxLifetime is the longest a service account may live before it must be rotated
	// or replaced. The database CHECK states the same bound.
	MaxLifetime = 90 * 24 * time.Hour
	// DefaultLifetime applies when a creator does not choose.
	DefaultLifetime = 30 * 24 * time.Hour

	// DefaultAccessTTL and MaxAccessTTL bound the access tokens an exchange issues.
	DefaultAccessTTL = 15 * time.Minute
	MaxAccessTTL     = 15 * time.Minute

	// MaxLabel and the limits below keep a scope list small enough to read and to carry.
	MaxLabel    = 64
	maxPatterns = 50
	maxPattern  = 64
)

// Roles, lowest first. The same hierarchy as every other service.
var roleRank = map[string]int{"viewer": 1, "live_ops": 2, "admin": 3}

// RoleRank returns a role's rank, 0 for an unknown one.
func RoleRank(role string) int { return roleRank[role] }

// ValidRole reports whether role is one of the three staff roles.
func ValidRole(role string) bool { return roleRank[role] > 0 }

// MinRole returns the lower of two roles; an unknown role counts as lowest.
func MinRole(a, b string) string {
	if roleRank[a] <= roleRank[b] {
		return a
	}
	return b
}

// EffectiveRole is the role a service account's tokens carry: never above its owner's
// current role and never above its own max_role. It is evaluated at every exchange and
// at every re-check, so demoting the owner or lowering max_role takes effect at once.
func EffectiveRole(ownerHighest, maxRole string) string {
	return MinRole(ownerHighest, maxRole)
}

// Channels a release can target.
var allChannels = []string{"dev", "staging", "live"}

// DefaultChannels is what an account may touch when its creator names none: the
// rehearsal channels, never live.
var DefaultChannels = []string{"dev", "staging"}

// Scopes narrow what a service account may do below its role.
//
//   - Tools: MCP tool names the agent may call (globs, `*` matches any run of
//     characters). Empty means every tool the role allows. Enforced by the MCP server
//     only; the other three are also enforced at the edge from the token's claims.
//   - Namespaces: config namespaces the account may touch (globs). Empty means all.
//   - Channels: release channels the account may touch. Defaults to dev and staging.
//   - ProposeOnly: writes that would reach players become proposals a human approves;
//     publish, promote, rollback, maintenance and the update gate are refused outright.
type Scopes struct {
	Tools       []string `json:"tools,omitempty"`
	Namespaces  []string `json:"namespaces,omitempty"`
	Channels    []string `json:"channels"`
	ProposeOnly bool     `json:"propose_only"`
}

// Claim is the part of the scopes that travels in the access token (claim `scp`): what
// the edge needs to enforce without asking the database. The tool list stays out of it
// because it is only meaningful to the MCP server and can be long.
type Claim struct {
	Namespaces  []string `json:"ns,omitempty"`
	Channels    []string `json:"ch"`
	ProposeOnly bool     `json:"po,omitempty"`
}

// Claim returns the token claim for these (already normalised) scopes.
func (s Scopes) Claim() *Claim {
	return &Claim{Namespaces: s.Namespaces, Channels: s.Channels, ProposeOnly: s.ProposeOnly}
}

// Normalize validates the scopes and fills the defaults. It returns a new value; the
// receiver is untouched.
func (s Scopes) Normalize() (Scopes, error) {
	out := Scopes{ProposeOnly: s.ProposeOnly}
	var err error
	if out.Tools, err = cleanPatterns("tools", s.Tools, true); err != nil {
		return Scopes{}, err
	}
	if out.Namespaces, err = cleanPatterns("namespaces", s.Namespaces, false); err != nil {
		return Scopes{}, err
	}
	if len(s.Channels) == 0 {
		out.Channels = append([]string(nil), DefaultChannels...)
		return out, nil
	}
	seen := map[string]bool{}
	for _, c := range s.Channels {
		c = strings.TrimSpace(c)
		known := false
		for _, k := range allChannels {
			known = known || k == c
		}
		if !known {
			return Scopes{}, fmt.Errorf("channels: %q is not one of dev, staging, live", c)
		}
		if !seen[c] {
			seen[c] = true
			out.Channels = append(out.Channels, c)
		}
	}
	return out, nil
}

func cleanPatterns(field string, in []string, tool bool) ([]string, error) {
	if len(in) > maxPatterns {
		return nil, fmt.Errorf("%s: at most %d entries", field, maxPatterns)
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range in {
		p = strings.TrimSpace(p)
		if p == "" || len(p) > maxPattern {
			return nil, fmt.Errorf("%s: entries must be 1-%d characters", field, maxPattern)
		}
		for _, c := range p {
			ok := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.' || c == '*'
			if !ok {
				return nil, fmt.Errorf("%s: %q may hold only a-z, 0-9, _ - . and *", field, p)
			}
		}
		if p == "*" && !tool {
			// A bare * is the same as the empty list for namespaces; refuse the
			// spelling so a reader of the stored scopes sees "all" only one way.
			return nil, fmt.Errorf("%s: leave the list empty to allow every namespace", field)
		}
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out, nil
}

// Match reports whether name matches a glob where `*` stands for any run of characters
// (including none). Everything else is literal.
func Match(pattern, name string) bool {
	if pattern == "" {
		return name == ""
	}
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == name
	}
	if !strings.HasPrefix(name, parts[0]) {
		return false
	}
	name = name[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(name, mid)
		if i < 0 {
			return false
		}
		name = name[i+len(mid):]
	}
	return strings.HasSuffix(name, last) && len(name) >= len(last)
}

// MatchAny reports whether name matches any pattern. An empty list matches nothing;
// callers decide what an empty allow-list means.
func MatchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if Match(p, name) {
			return true
		}
	}
	return false
}

// ValidLabel accepts 1-64 characters of letters, digits, space and ._:@/+- so the label
// is safe in a token claim, an audit row and a log line (the agent-token rule).
func ValidLabel(s string) bool {
	if s == "" || len(s) > MaxLabel {
		return false
	}
	for _, c := range s {
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			strings.ContainsRune(" ._:@/+-", c)
		if !ok {
			return false
		}
	}
	return true
}

// ClampLifetime turns a requested number of days into a duration within
// (0, MaxLifetime]; 0 means the default.
func ClampLifetime(days int) (time.Duration, error) {
	if days == 0 {
		return DefaultLifetime, nil
	}
	if days < 1 || time.Duration(days)*24*time.Hour > MaxLifetime {
		return 0, fmt.Errorf("expires_in_days must be between 1 and %d", int(MaxLifetime/(24*time.Hour)))
	}
	return time.Duration(days) * 24 * time.Hour, nil
}

// ---------------------------------------------------------------------------
// Secrets
// ---------------------------------------------------------------------------

// NewID returns a random version-4 UUID string. The id is generated here, not by the
// database, because the secret embeds it.
func NewID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("read random: %w", err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

// NewSecret returns a fresh secret for the account id: "otsa_<id without dashes>_<43
// base64url characters of 256 random bits>". The id part is public (it selects the row);
// the random part is the credential.
func NewSecret(id string) (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("read random: %w", err)
	}
	return SecretPrefix + strings.ReplaceAll(id, "-", "") + "_" + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// ErrMalformedSecret is returned by ParseSecret for anything that is not a secret.
var ErrMalformedSecret = errors.New("malformed service account secret")

// ParseSecret returns the account id (with dashes) a secret names. It does not check the
// credential part; Verify does that against the stored hash.
func ParseSecret(secret string) (string, error) {
	rest, ok := strings.CutPrefix(secret, SecretPrefix)
	if !ok || len(rest) != 32+1+43 || rest[32] != '_' {
		return "", ErrMalformedSecret
	}
	h := rest[:32]
	for _, c := range h {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", ErrMalformedSecret
		}
	}
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:], nil
}

// HashSecret returns the stored form of a secret: hex(HMAC-SHA256(k, secret)) with k
// derived from the server's sealing key. The secret already carries 256 random bits, so
// a slow password hash would add nothing but latency; the server key means a leaked
// table alone cannot be used to confirm a guessed secret, and the derivation keeps this
// use of the key separate from the TOTP sealing it was provisioned for.
func HashSecret(serverKey []byte, secret string) string {
	d := hmac.New(sha256.New, serverKey)
	d.Write([]byte("otomo/service-account-secret/v1"))
	k := d.Sum(nil)
	m := hmac.New(sha256.New, k)
	m.Write([]byte(secret))
	return hex.EncodeToString(m.Sum(nil))
}

// Verify compares a presented secret with a stored hash in constant time. Pass the
// hash of a dummy when the row does not exist, so the work done does not tell a caller
// whether the id was real.
func Verify(serverKey []byte, secret, storedHash string) bool {
	got := HashSecret(serverKey, secret)
	return subtle.ConstantTimeCompare([]byte(got), []byte(storedHash)) == 1
}

// VerifyWith is Verify during a rotation of the server key: a hash made under previous
// (ADMIN_AUTH_TOTP_KEY_PREVIOUS_PATH) also matches, so service accounts keep working
// until each is rotated or expires. New hashes are only ever made under serverKey. Both
// comparisons run when previous is set, so the time taken does not say which key the
// stored hash was made under. With previous nil it is exactly Verify.
func VerifyWith(serverKey, previous []byte, secret, storedHash string) bool {
	match := Verify(serverKey, secret, storedHash)
	if len(previous) > 0 {
		old := Verify(previous, secret, storedHash)
		match = match || old
	}
	return match
}
