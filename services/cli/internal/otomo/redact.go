package otomo

import (
	"regexp"
	"strings"
	"sync"
)

// Secrets never leave the process in output, errors or MCP messages. Redact is applied
// to every message built from outside text and, as a final pass, to every byte the CLI
// and the MCP server write; it removes anything shaped like a JWT plus every secret
// value the process has registered (the token in use, a refresh cookie).

var jwtShape = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]{4,}\.[A-Za-z0-9_-]*`)

// secretShape matches a service-account secret, whether or not it was registered.
var secretShape = regexp.MustCompile(`otsa_[0-9a-f]{32}_[A-Za-z0-9_-]{43}`)

var (
	secretsMu sync.RWMutex
	secrets   []string
)

// RegisterSecret adds a value that must never be printed. Short values are ignored so
// a redaction cannot eat ordinary words.
func RegisterSecret(s string) {
	if len(s) < 12 {
		return
	}
	secretsMu.Lock()
	defer secretsMu.Unlock()
	for _, x := range secrets {
		if x == s {
			return
		}
	}
	secrets = append(secrets, s)
}

// Redact returns s with every token-shaped value and registered secret replaced.
func Redact(s string) string {
	s = jwtShape.ReplaceAllString(s, "[redacted-token]")
	s = secretShape.ReplaceAllString(s, "[redacted-secret]")
	secretsMu.RLock()
	defer secretsMu.RUnlock()
	for _, x := range secrets {
		s = strings.ReplaceAll(s, x, "[redacted]")
	}
	return s
}

// RedactBytes is Redact for an output buffer.
func RedactBytes(b []byte) []byte {
	return []byte(Redact(string(b)))
}
