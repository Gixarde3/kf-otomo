package token

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
)

// FederationPrefix starts a federation token: what an operator copies from the console to a
// member control plane (design/48-console-federation-and-multi-host.md). Its body is a Token's,
// with Jurisdiction the console's jurisdiction and Region the member's id, and it is checked by
// the same rules. The prefix differs so that neither kind of token is mistaken for the other by
// an operator; the control plane keeps them in different tables, so neither enrols the other's
// kind either way.
const FederationPrefix = "otomo-federate-1."

// EncodeFederation is the federation token string an operator copies.
func (t Token) EncodeFederation() string {
	raw, _ := json.Marshal(t)
	return FederationPrefix + base64.RawURLEncoding.EncodeToString(raw)
}

// ParseFederation decodes and validates a federation token string.
func ParseFederation(s string) (Token, error) {
	s = strings.TrimSpace(s)
	body, ok := strings.CutPrefix(s, FederationPrefix)
	if !ok {
		return Token{}, errors.New("not a federation token (it must start with " + FederationPrefix + ")")
	}
	// The body is a region token's; Parse checks it once the prefix is swapped.
	t, err := Parse(Prefix + body)
	if err != nil {
		return Token{}, errors.New(strings.Replace(err.Error(), "enrolment token", "federation token", 1))
	}
	return t, nil
}
