package matchhandoff

import (
	"errors"
	"fmt"
	"net/http"
)

// Code names why a handoff step was refused. A Code is stable: callers switch on it, and
// the HTTP layer maps it to a status. The Message is for people and may change.
type Code string

const (
	// Placing the match.
	CodeInvalidRequest       Code = "invalid_request"       // the request breaks the contract
	CodeNoCapacity           Code = "no_capacity"           // no server or room to place it
	CodeTransportUnavailable Code = "transport_unavailable" // the transport did not answer in time, or at all
	CodeConflict             Code = "match_conflict"        // the match id exists with different members

	// Presenting a credential.
	CodeClaimInvalid Code = "claim_invalid" // forged, malformed or unknown
	CodeClaimExpired Code = "claim_expired" // genuine, but past its expiry
	CodeClaimReused  Code = "claim_reused"  // genuine, but already used to join
	CodeClaimRefused Code = "claim_refused" // genuine and current, but not admitted here: wrong target or region, or not a member

	// The match itself.
	CodeUnknownMatch   Code = "unknown_match"
	CodeMatchCancelled Code = "match_cancelled"
	CodeMatchEnded     Code = "match_ended"
)

// Error is a typed refusal. Compare with errors.Is against the sentinels below: two
// errors are the same kind when their Codes are equal, whatever their messages say.
type Error struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return fmt.Sprintf("handoff: %s: %s", e.Code, e.Message) }

// Is reports whether target is an *Error with the same Code.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t.Code == e.Code
}

// The sentinels, for errors.Is. A refusal a module returns is a new *Error with a message
// that fits the case and the same Code.
var (
	ErrInvalidRequest       = &Error{Code: CodeInvalidRequest, Message: "the request breaks the handoff contract"}
	ErrNoCapacity           = &Error{Code: CodeNoCapacity, Message: "no capacity to place the match"}
	ErrTransportUnavailable = &Error{Code: CodeTransportUnavailable, Message: "the transport is unavailable"}
	ErrConflict             = &Error{Code: CodeConflict, Message: "the match exists with different members"}
	ErrClaimInvalid         = &Error{Code: CodeClaimInvalid, Message: "the credential is not valid"}
	ErrClaimExpired         = &Error{Code: CodeClaimExpired, Message: "the credential has expired"}
	ErrClaimReused          = &Error{Code: CodeClaimReused, Message: "the credential has already been used"}
	ErrClaimRefused         = &Error{Code: CodeClaimRefused, Message: "the credential is not admitted here"}
	ErrUnknownMatch         = &Error{Code: CodeUnknownMatch, Message: "no such match"}
	ErrMatchCancelled       = &Error{Code: CodeMatchCancelled, Message: "the match was cancelled"}
	ErrMatchEnded           = &Error{Code: CodeMatchEnded, Message: "the match has ended"}
)

func newError(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Message: fmt.Sprintf(format, args...)}
}

func invalidf(format string, args ...any) *Error {
	return newError(CodeInvalidRequest, format, args...)
}

// CodeOf returns the Code of err, or "" when err is not a handoff error.
func CodeOf(err error) Code {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// HTTPStatus is the status Session answers with when it reports this refusal to a client
// (reissuing a credential, say). A refusal at the transport itself is not an HTTP answer
// from Session and has no status of its own.
func (c Code) HTTPStatus() int {
	switch c {
	case CodeInvalidRequest:
		return http.StatusBadRequest
	case CodeUnknownMatch:
		return http.StatusNotFound
	case CodeConflict:
		return http.StatusConflict
	case CodeMatchCancelled, CodeMatchEnded:
		// Gone for good: the credential can never be reissued.
		return http.StatusGone
	case CodeNoCapacity, CodeTransportUnavailable:
		return http.StatusServiceUnavailable
	case CodeClaimInvalid, CodeClaimExpired, CodeClaimReused, CodeClaimRefused:
		return http.StatusUnauthorized
	default:
		return http.StatusInternalServerError
	}
}

// LaunchFailReason is the reason Session puts in party.launch_failed for a placement that
// failed, using the names doc 14 §7 already gave clients so none of them has to change.
// ok is false for a Code that is not a launch failure.
func (c Code) LaunchFailReason() (reason string, ok bool) {
	switch c {
	case CodeNoCapacity:
		return "no_capacity", true
	case CodeTransportUnavailable:
		return "allocator_unavailable", true
	default:
		return "", false
	}
}
