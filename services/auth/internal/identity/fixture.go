// The fixture provider (01-auth §11.7, AUTH-3): the proof that a second way to log in
// is one Provider and one route, with no handler, store or issuer change. It serves
// POST /auth/prototype, only when AUTH_PROTOTYPE_ENABLED=true and AUTH_ENV=dev, and is
// otherwise not registered at all.

package identity

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"net/http"
)

// FixtureCredential is the one credential the fixture provider accepts. It is a
// published test value, not a secret, which is exactly why the provider may never run
// outside dev.
const FixtureCredential = "otomo-prototype-fixture"

// Fixture authenticates FixtureCredential as ("fixture", "subject-1").
type Fixture struct{}

type fixtureRequest struct {
	Credential *string `json:"credential"`
}

// Method is "fixture".
func (Fixture) Method() string { return "fixture" }

// Usage describes the body.
func (Fixture) Usage() string { return `body must be {"credential": "<fixture credential>"}` }

// Authenticate accepts FixtureCredential and refuses anything else.
func (Fixture) Authenticate(_ context.Context, body json.RawMessage) (Subject, error) {
	var req fixtureRequest
	if err := json.Unmarshal(body, &req); err != nil || req.Credential == nil {
		return Subject{}, ErrMalformed
	}
	if subtle.ConstantTimeCompare([]byte(*req.Credential), []byte(FixtureCredential)) != 1 {
		return Subject{}, &Refusal{
			Status:  http.StatusUnauthorized,
			Code:    "invalid_credential",
			Message: "the credential is not valid",
			Length:  len(*req.Credential),
			Check:   "credential",
		}
	}
	return Subject{Method: "fixture", ExternalID: "subject-1"}, nil
}
