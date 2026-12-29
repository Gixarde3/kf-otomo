// Package token is the one-time enrolment token: what an operator copies from the
// console to a new region host (design/40-regions-and-topology.md §6.1).
//
// A token is self-describing, so that the region host needs nothing else to join:
//
//	otomo-enrol-1.<base64url(JSON)>
//
//	{"j":   jurisdiction id,
//	 "r":   region id,
//	 "id":  the token's id (16 hex digits, the row the control plane keeps),
//	 "s":   the secret (32 random bytes, base64url),
//	 "pin": the control plane CA's pin (pki.PinOf),
//	 "url": the control plane's link address, https://host:port (optional)}
//
// The control plane stores the id and a SHA-256 of the secret, never the secret, so a
// copy of its database cannot enrol anything. The pin is what makes the first
// connection safe without any CA file on the region host: the region refuses a link
// listener whose chain does not contain a CA with that public key.
//
// A token is a bearer credential until it is used or expires. It is single use (the
// control plane marks it used in the same transaction that records the certificate it
// paid for) and short-lived (24 hours by default).
package token

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/otomo-live/otomo/services/fleet/internal/pki"
)

// Prefix starts every token; the digit is the format version.
const Prefix = "otomo-enrol-1."

var (
	idPattern  = regexp.MustCompile(`^[0-9a-f]{16}$`)
	pinPattern = regexp.MustCompile(`^sha256:[A-Za-z0-9_-]{43}$`)
)

// Token is a decoded enrolment token.
type Token struct {
	Jurisdiction string `json:"j"`
	Region       string `json:"r"`
	ID           string `json:"id"`
	Secret       string `json:"s"`
	Pin          string `json:"pin"`
	URL          string `json:"url,omitempty"`
}

// New makes a token for region in jurisdiction with a fresh id and secret.
func New(jurisdiction, region, pin, linkURL string) (Token, error) {
	id := make([]byte, 8)
	secret := make([]byte, 32)
	if _, err := rand.Read(id); err != nil {
		return Token{}, err
	}
	if _, err := rand.Read(secret); err != nil {
		return Token{}, err
	}
	t := Token{
		Jurisdiction: jurisdiction, Region: region,
		ID: hex.EncodeToString(id), Secret: base64.RawURLEncoding.EncodeToString(secret),
		Pin: pin, URL: linkURL,
	}
	return t, t.Validate()
}

// Encode is the string an operator copies.
func (t Token) Encode() string {
	raw, _ := json.Marshal(t)
	return Prefix + base64.RawURLEncoding.EncodeToString(raw)
}

// Parse decodes and validates a token string. Surrounding white space (a trailing
// newline from a file or a paste) is ignored.
func Parse(s string) (Token, error) {
	s = strings.TrimSpace(s)
	body, ok := strings.CutPrefix(s, Prefix)
	if !ok {
		return Token{}, errors.New("not an enrolment token (it must start with " + Prefix + ")")
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return Token{}, errors.New("the enrolment token is damaged: its body is not base64url")
	}
	var t Token
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return Token{}, errors.New("the enrolment token is damaged: its body is not the expected JSON")
	}
	return t, t.Validate()
}

// Validate checks every field's shape.
func (t Token) Validate() error {
	switch {
	case !pki.ValidID(t.Jurisdiction):
		return fmt.Errorf("token: bad jurisdiction %q", t.Jurisdiction)
	case !pki.ValidID(t.Region):
		return fmt.Errorf("token: bad region %q", t.Region)
	case !idPattern.MatchString(t.ID):
		return errors.New("token: bad id")
	case !pinPattern.MatchString(t.Pin):
		return errors.New("token: bad CA pin")
	}
	if b, err := base64.RawURLEncoding.DecodeString(t.Secret); err != nil || len(b) != 32 {
		return errors.New("token: bad secret")
	}
	if t.URL != "" {
		u, err := url.Parse(t.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.Path != "" && u.Path != "/" {
			return fmt.Errorf("token: the link address %q is not https://host:port", t.URL)
		}
	}
	return nil
}

// SecretHash is what the control plane stores for a token's secret.
func SecretHash(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// SecretMatches compares a presented secret with a stored hash in constant time.
func SecretMatches(secret string, stored []byte) bool {
	return subtle.ConstantTimeCompare(SecretHash(secret), stored) == 1
}
