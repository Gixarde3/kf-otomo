// Package scrub removes personal data from client-supplied text before it is stored.
//
// Every string a client sends is hostile and may carry what the player never meant to share: the
// account name inside a home-directory path (a stack frame's file name is the usual way), an
// e-mail address typed into a log line, an IP address, a token pasted into a message. This package
// replaces those with fixed placeholders. It replaces and never rejects: a crash report that
// cannot be scrubbed is more useful scrubbed than lost, and the placeholder says what was removed.
//
// The rules are deliberately conservative in one direction. A false positive (a hex-looking
// identifier replaced by <token>) costs a little grouping precision; a false negative leaks a
// player's name. Where the two conflict, privacy wins.
//
// The SDK carries the same rules and applies them before anything leaves the device. The service
// applies them again because it cannot know the client did.
package scrub

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Placeholders. They are plain ASCII with no regexp or SQL meaning.
const (
	User   = "<user>"
	Email  = "<email>"
	IP     = "<ip>"
	Token  = "<token>"
	Secret = "<redacted>"
)

var (
	// A JSON Web Token: three base64url segments, the first beginning eyJ ('{"').
	reJWT = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{6,}\.[A-Za-z0-9_-]{3,}`)

	// "Bearer xyz", and "password=xyz" style assignments. The value runs to the next space,
	// quote, comma or semicolon so a whole token is removed rather than its first segment.
	reBearer = regexp.MustCompile(`(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{8,}`)
	reSecret = regexp.MustCompile(`(?i)\b(authorization|auth[_-]?token|access[_-]?token|refresh[_-]?token|id[_-]?token|api[_-]?key|secret|passwd|password|token)\b(\s*[:=]\s*)["']?[^\s"',;&]+`)

	// Unicode letters and digits: josé@example.com and 田中@example.jp are addresses too.
	reEmail = regexp.MustCompile(`[\p{L}\p{N}._%+\-]+@[\p{L}\p{N}\-]+(?:\.[\p{L}\p{N}\-]+)*\.\p{L}{2,}`)

	// Home directories. The user-name segment is whatever follows up to the next separator or a
	// character that cannot be in a name. Separators are matched in runs because a path that was
	// JSON-encoded twice carries doubled backslashes.
	reWinHome  = regexp.MustCompile(`(?i)([A-Za-z]:[\\/]+(?:Users|Documents and Settings)[\\/]+)[^\\/\r\n"'<>|:*?]+`)
	reWinHome2 = regexp.MustCompile(`(?i)((?:^|[^A-Za-z0-9])[\\/]+Users[\\/]+)[^\\/\r\n"'<>|:*?\s]+`)
	reUnixHome = regexp.MustCompile(`(/(?:home|Users)/)[^/\s"'<>|:*?]+`)
	reRootHome = regexp.MustCompile(`(/var/home/|/data/data/|/storage/emulated/|/run/media/|/media/)[^/\s"'<>|:*?]+`)

	// A name an earlier pass (the SDK's, say) cut at a space: C:\Users\<user> Smith\ . The rest of the
	// segment is part of the name, so it goes too.
	reUserTail = regexp.MustCompile(`(?i)((?:Users|Documents and Settings|home)[\\/]+)<user>[^\\/\r\n"'<>|:*?]+`)
	// \\server\share\name\: the third segment is the person on a home share.
	reUNC = regexp.MustCompile(`(\\\\[^\\/\s?]+\\[^\\/\s]+\\)[^\\/\s]+`)
	// A path inside a URL or a query string: C%3A%5CUsers%5Cjohn, /home%2Fjohn.
	reURLHome = regexp.MustCompile(`(?i)((?:Users|home)(?:%5C|%2F)+)(?:[^%\s"'&]|%20)+`)
	// DOMAIN\user, the form a Windows login takes in a log line.
	reDomainUser = regexp.MustCompile(`\b[A-Z][A-Z0-9-]{1,14}\\[A-Za-z0-9._$-]+`)

	reIPv4 = regexp.MustCompile(`\b(?:(?:25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\.){3}(?:25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\b`)
	// IPv6, full and compressed. A bare "::" or a MAC-like aa:bb:cc is not matched.
	reIPv6 = regexp.MustCompile(`(?i)(?:\b(?:[0-9a-f]{1,4}:){7}[0-9a-f]{1,4}\b|\b(?:[0-9a-f]{1,4}:){1,6}:(?:[0-9a-f]{1,4}(?::[0-9a-f]{1,4}){0,5})\b|\b(?:[0-9a-f]{1,4}:){1,7}:(?:\s|$)|(?:\s|^)::(?:[0-9a-f]{1,4}(?::[0-9a-f]{1,4}){0,6})\b)`)

	// A long run of identifier characters that mixes letters and digits is more likely a key or
	// a session secret than a name. Checked in code (Go's regexp has no look-ahead).
	reLong = regexp.MustCompile(`[A-Za-z0-9_\-+/=]{32,}`)
)

// Text scrubs free text: a message, a stack frame, a log line. It applies every rule.
func Text(s string) string {
	if s == "" {
		return s
	}
	s = strings.ToValidUTF8(s, "�")
	s = reJWT.ReplaceAllString(s, Token)
	s = reBearer.ReplaceAllString(s, "Bearer "+Secret)
	s = reSecret.ReplaceAllString(s, "${1}${2}"+Secret)
	s = reEmail.ReplaceAllString(s, Email)
	s = paths(s)
	s = reIPv6.ReplaceAllStringFunc(s, keepEdges(IP))
	s = reIPv4.ReplaceAllString(s, IP)
	s = reLong.ReplaceAllStringFunc(s, func(m string) string {
		if looksLikeSecret(m) {
			return Token
		}
		return m
	})
	return s
}

// Label scrubs a short descriptive field (an OS or GPU name). It applies the personal-data rules
// but not the IPv4 or long-token ones, because a version such as "10.0.19045.0" is not a
// network address and a device string is never a secret.
func Label(s string) string {
	if s == "" {
		return s
	}
	s = strings.ToValidUTF8(s, "�")
	s = reJWT.ReplaceAllString(s, Token)
	s = reEmail.ReplaceAllString(s, Email)
	return paths(s)
}

func paths(s string) string {
	s = reWinHome.ReplaceAllString(s, "${1}"+User)
	s = reWinHome2.ReplaceAllString(s, "${1}"+User)
	s = reUnixHome.ReplaceAllString(s, "${1}"+User)
	s = reRootHome.ReplaceAllString(s, "${1}"+User)
	s = reUserTail.ReplaceAllString(s, "${1}"+User)
	s = reUNC.ReplaceAllString(s, "${1}"+User)
	s = reURLHome.ReplaceAllString(s, "${1}"+User)
	s = reDomainUser.ReplaceAllString(s, User)
	return s
}

// keepEdges replaces the address but keeps the whitespace the IPv6 pattern may have consumed on
// either side, so a line's layout survives.
func keepEdges(repl string) func(string) string {
	return func(m string) string {
		lead, trail := "", ""
		if len(m) > 0 && isSpace(m[0]) {
			lead = m[:1]
		}
		if len(m) > 1 && isSpace(m[len(m)-1]) {
			trail = m[len(m)-1:]
		}
		return lead + repl + trail
	}
}

func isSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

// looksLikeSecret is true for a run that contains both a digit and a letter. A 40-character
// all-letter identifier (a long type name) is left alone; an all-digit run is a number.
func looksLikeSecret(s string) bool {
	var digit, letter bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			digit = true
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
			letter = true
		}
		if digit && letter {
			return true
		}
	}
	return false
}

// ControlFree reports whether s has no control character other than the three whitespace ones a
// message legitimately contains (tab, line feed, carriage return), and is valid UTF-8.
func ControlFree(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r < 0x20 && r != '\t' && r != '\n' && r != '\r' {
			return false
		}
		if r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return false
		}
	}
	return true
}

// Strict reports whether s has no control character at all (not even a newline). It is the
// rule for single-line fields.
func Strict(s string) bool {
	if !ControlFree(s) {
		return false
	}
	return !strings.ContainsAny(s, "\t\n\r")
}

// SanitizeLog makes an uploaded log safe to store and to show as text: invalid UTF-8 is replaced,
// control characters other than tab, line feed and carriage return become '?', a lone carriage
// return is kept. The ANSI escape introducer (0x1b) is among those replaced, so a terminal that
// is ever shown the file does not interpret it.
func SanitizeLog(s string) string {
	s = strings.ToValidUTF8(s, "�")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0):
			b.WriteByte('?')
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}
