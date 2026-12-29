// device_id admission (01-auth §5.3). The server cannot measure entropy, so these
// checks reject the shapes a buggy or hand-rolled client actually produces: the wrong
// length, a character outside base64url, or a short alphabet repeated to length.

package identity

import "strings"

const (
	// deviceIDLen is what every shipped SDK sends: 32 random bytes as unpadded
	// base64url (sdk/csharp/Otomo.Sdk/Auth/FileSecretStore.cs).
	deviceIDLen = 43

	// deviceIDPrefix versions the id. A prefixed id is hashed exactly as received,
	// prefix included; only the 43-character body is checked for degeneracy.
	deviceIDPrefix = "v1_"

	// The degeneracy floor. 32 random bytes give about 31 distinct base64url
	// characters on average, and the chance of fewer than 12, or of one character
	// more than 16 times, is negligible for a real generator.
	deviceIDMinDistinct  = 12
	deviceIDMaxRepeat    = 16
	deviceIDAlphabetSize = 64
)

// Names of the check a device_id failed. They go into the refusal's log line, beside
// the observed length, and never the value.
const (
	deviceIDCheckLength   = "length"
	deviceIDCheckCharset  = "charset"
	deviceIDCheckDistinct = "distinct_characters"
	deviceIDCheckRepeat   = "repeated_character"
)

// checkDeviceID returns "" when id is admissible, or the name of the first check it
// failed.
//
// Only a 46-character value that starts with the prefix is treated as prefixed: a
// plain 43-character id that happens to begin with "v1_" is still a plain id.
func checkDeviceID(id string) string {
	body := id
	if len(id) == len(deviceIDPrefix)+deviceIDLen && strings.HasPrefix(id, deviceIDPrefix) {
		body = id[len(deviceIDPrefix):]
	}
	if len(body) != deviceIDLen {
		return deviceIDCheckLength
	}

	var counts [deviceIDAlphabetSize]int
	distinct := 0
	for i := 0; i < len(body); i++ {
		n := base64URLIndex(body[i])
		if n < 0 {
			return deviceIDCheckCharset
		}
		if counts[n] == 0 {
			distinct++
		}
		counts[n]++
	}
	if distinct < deviceIDMinDistinct {
		return deviceIDCheckDistinct
	}
	for _, c := range counts {
		if c > deviceIDMaxRepeat {
			return deviceIDCheckRepeat
		}
	}
	return ""
}

// base64URLIndex returns the position of c in the base64url alphabet, or -1.
func base64URLIndex(c byte) int {
	switch {
	case c >= 'A' && c <= 'Z':
		return int(c - 'A')
	case c >= 'a' && c <= 'z':
		return int(c-'a') + 26
	case c >= '0' && c <= '9':
		return int(c-'0') + 52
	case c == '-':
		return 62
	case c == '_':
		return 63
	}
	return -1
}
