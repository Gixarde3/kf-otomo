package identity_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/identity"
	"github.com/otomo-live/otomo/services/auth/internal/pepper"
	"github.com/otomo-live/otomo/services/auth/internal/store"
)

const sdkDeviceID = "q3JqN1mG4c8u9xYwT0bVn5dKs2LpR7eHf6AzWiUoQyE" // 01-auth R6's example

func testPepper(t *testing.T) *pepper.Pepper {
	t.Helper()
	p, err := pepper.FromBytes(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func body(v string) json.RawMessage { return json.RawMessage(v) }

// 01-auth §11.2: the device provider verifies the credential and returns a subject; it
// never sees an account. Its subject is today's: "device" and the peppered external_id,
// plus the legacy SHA-256 form only while the legacy lookup is on (R9, R10).
func TestTheDeviceProviderReturnsThePepperedSubject(t *testing.T) {
	p := identity.Device{Pepper: testPepper(t), LegacyLookup: true}
	s, err := p.Authenticate(context.Background(), body(`{"device_id":"`+sdkDeviceID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, bytes.Repeat([]byte{7}, 32))
	mac.Write([]byte("device:" + sdkDeviceID))
	legacy := sha256.Sum256([]byte(sdkDeviceID))
	want := identity.Subject{
		Method:           store.MethodDevice,
		ExternalID:       "hmac2:" + hex.EncodeToString(mac.Sum(nil)),
		LegacyExternalID: hex.EncodeToString(legacy[:]),
	}
	if s != want {
		t.Errorf("subject = %+v, want %+v", s, want)
	}
	if p.Method() != store.MethodDevice {
		t.Errorf("Method() = %q", p.Method())
	}

	off := identity.Device{Pepper: testPepper(t)}
	if s, _ := off.Authenticate(context.Background(), body(`{"device_id":"`+sdkDeviceID+`"}`)); s.LegacyExternalID != "" {
		t.Error("a legacy form was offered with the legacy lookup off")
	}
}

// R6: a device_id outside the admission rules is a refusal carrying the code and the
// two facts that may be logged, the length and the failed check, never the value. A body
// of the wrong shape is ErrMalformed.
func TestTheDeviceProviderRefusesBadIDsAndMalformedBodies(t *testing.T) {
	p := identity.Device{Pepper: testPepper(t)}
	_, err := p.Authenticate(context.Background(), body(`{"device_id":"`+strings.Repeat("a", 43)+`"}`))
	var refusal *identity.Refusal
	if !errors.As(err, &refusal) || refusal.Code != "invalid_device_id" || refusal.Status != 400 ||
		refusal.Length != 43 || refusal.Check != "distinct_characters" {
		t.Errorf("43 a's: %v %+v, want an invalid_device_id refusal naming the check", err, refusal)
	}
	if strings.Contains(refusal.Error(), strings.Repeat("a", 43)) || strings.Contains(refusal.Message, "aaaa") {
		t.Error("the refusal carries the value")
	}
	for _, b := range []string{`{}`, `{"device_id":null}`, `{"device_id":42}`, `[]`, `"x"`, `null`} {
		if _, err := p.Authenticate(context.Background(), body(b)); !errors.Is(err, identity.ErrMalformed) {
			t.Errorf("%s: %v, want ErrMalformed", b, err)
		}
	}
	if !strings.Contains(p.Usage(), "device_id") {
		t.Errorf("Usage() = %q", p.Usage())
	}
}

// recordingStore is the one store call Resolve makes, recorded.
type recordingStore struct {
	in  store.LoginInput
	res store.LoginResult
}

func (r *recordingStore) Login(_ context.Context, in store.LoginInput) (store.LoginResult, error) {
	r.in = in
	return r.res, nil
}

// §11.2 and §11.7: Resolve turns a subject into exactly one account in one login
// transaction, together with the start of the session it was given, and with
// createIfMissing false it never creates.
func TestResolveRunsOneLoginForTheSubjectAndTheSessionStart(t *testing.T) {
	st := &recordingStore{res: store.LoginResult{AccountID: "a", FamilyID: "f", Created: true}}
	r := identity.Resolver{Logins: st}
	s := identity.Subject{Method: "device", ExternalID: "hmac2:x", LegacyExternalID: "y"}
	start := identity.Start{
		RefreshHash:      []byte{1},
		RefreshExpiresAt: time.Unix(10, 0),
		Event:            store.LoginEvent{RequestID: "req"},
		Quota:            &store.CreateQuota{Limit: 5},
	}
	res, err := r.Resolve(context.Background(), s, true, start)
	if err != nil || res.AccountID != "a" || !res.Created {
		t.Fatalf("Resolve = %+v, %v", res, err)
	}
	in := st.in
	if in.Method != "device" || in.ExternalID != "hmac2:x" || in.LegacyExternalID != "y" || in.NoCreate ||
		!bytes.Equal(in.RefreshHash, []byte{1}) || in.Event.RequestID != "req" || in.Quota.Limit != 5 {
		t.Errorf("store input = %+v", in)
	}

	st.res = store.LoginResult{NotFound: true}
	if _, err := r.Resolve(context.Background(), s, false, start); !errors.Is(err, identity.ErrNotFound) {
		t.Errorf("Resolve without create of a missing subject = %v, want ErrNotFound", err)
	}
	if !st.in.NoCreate {
		t.Error("createIfMissing false did not reach the store as NoCreate")
	}
}
