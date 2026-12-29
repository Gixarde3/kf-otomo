package svcacct_test

import (
	"bytes"
	"testing"

	"github.com/otomo-live/otomo/services/admin_auth/internal/svcacct"
)

// TestVerifyWithAcceptsAHashMadeUnderThePreviousKey is the overlap of a server key
// rotation: a service account whose secret was hashed under the retiring key still
// exchanges, a new hash under the current key verifies, and nothing else does.
func TestVerifyWithAcceptsAHashMadeUnderThePreviousKey(t *testing.T) {
	current := bytes.Repeat([]byte{1}, 32)
	previous := bytes.Repeat([]byte{2}, 32)
	const secret = "a-service-account-secret"

	underPrevious := svcacct.HashSecret(previous, secret)
	underCurrent := svcacct.HashSecret(current, secret)

	if !svcacct.VerifyWith(current, previous, secret, underPrevious) {
		t.Error("a hash made under the previous key is refused during the rotation")
	}
	if !svcacct.VerifyWith(current, previous, secret, underCurrent) {
		t.Error("a hash made under the current key is refused during the rotation")
	}
	if svcacct.VerifyWith(current, nil, secret, underPrevious) {
		t.Error("with no previous key, a hash made under the old key verified")
	}
	if !svcacct.VerifyWith(current, nil, secret, underCurrent) {
		t.Error("with no previous key, VerifyWith is not Verify")
	}
	if svcacct.VerifyWith(current, previous, "another-secret", underPrevious) {
		t.Error("a wrong secret verified against a previous-key hash")
	}
}
