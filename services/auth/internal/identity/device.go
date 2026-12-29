// The device provider: POST /auth/anonymous. The client sends the device_id it
// generated on first launch; the same device_id always resolves to the same account, and
// so to the same `sub`.

package identity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"

	"github.com/otomo-live/otomo/services/auth/internal/pepper"
	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// Device authenticates a device_id.
type Device struct {
	// Pepper keys every device external_id. Required.
	Pepper *pepper.Pepper
	// LegacyLookup is AUTH_DEVICE_LEGACY_LOOKUP: also offer the pre-pepper SHA-256
	// form, so a binding stored under it is found and converted.
	LegacyLookup bool
}

// deviceRequest is the request body. DeviceID is a secret: it is the player's only
// credential, so it is never logged and never stored in the clear. It is a pointer so
// a body with no device_id at all (the wrong shape) can be told from one whose value
// fails admission.
type deviceRequest struct {
	DeviceID *string `json:"device_id"`
}

// Method is "device".
func (Device) Method() string { return store.MethodDevice }

// Usage describes the body.
func (Device) Usage() string { return `body must be {"device_id": "<device id>"}` }

// Authenticate admits the device_id (01-auth §5.3) and returns the peppered subject.
func (d Device) Authenticate(_ context.Context, body json.RawMessage) (Subject, error) {
	var req deviceRequest
	if err := json.Unmarshal(body, &req); err != nil || req.DeviceID == nil {
		return Subject{}, ErrMalformed
	}
	deviceID := *req.DeviceID
	if failed := checkDeviceID(deviceID); failed != "" {
		// One code and one message for every failed check: which one failed is not
		// something a well-behaved client needs, and the SDK generates the value. The
		// length and the check are for the operator's log line.
		return Subject{}, &Refusal{
			Status:  http.StatusBadRequest,
			Code:    "invalid_device_id",
			Message: "device_id must be 43 base64url characters, optionally prefixed v1_",
			Length:  len(deviceID),
			Check:   failed,
		}
	}
	s := Subject{Method: store.MethodDevice, ExternalID: deviceExternalID(d.Pepper, deviceID)}
	if d.LegacyLookup {
		s.LegacyExternalID = legacyDeviceExternalID(deviceID)
	}
	return s, nil
}

// deviceExternalIDPrefix marks every external_id written under the pepper, so a
// legacy row is identifiable by inspection and a partial migration shows in one query.
const deviceExternalIDPrefix = "hmac2:"

// deviceExternalID is the identity_binding.external_id for a device login:
// "hmac2:" + hex(HMAC-SHA256(pepper, "device:" || device_id)) (01-auth §5.4). The
// device_id is hashed exactly as received, a v1_ prefix included.
func deviceExternalID(p *pepper.Pepper, deviceID string) string {
	return deviceExternalIDPrefix + hex.EncodeToString(p.Derive(pepper.NamespaceDevice, deviceID))
}

// legacyDeviceExternalID is the form rows were written in before the pepper: the bare
// hex SHA-256 of the device_id. It is only ever looked up, never written.
func legacyDeviceExternalID(deviceID string) string {
	sum := sha256.Sum256([]byte(deviceID))
	return hex.EncodeToString(sum[:])
}
