// Package api holds chat's HTTP handlers and the wire formats they speak.
//
// Handlers are plain constructors that take their dependencies as arguments, so the server
// package owns routing and wiring and this package stays testable without a listener. Every
// 4xx and 5xx response uses the COM-5 error envelope defined here, and the only refusals a
// handler writes itself are the ones about the request's shape: everything about a message or
// a channel comes from internal/chat as a *chat.Refusal, and is answered from its status and
// code.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/google/uuid"

	"github.com/otomo-live/otomo/services/chat/internal/chat"
)

// HeaderPlayer names the player an adapter is acting for.
//
// It is the one thing chat takes on trust, and it takes it from the adapter's key rather than
// from the value: an adapter has already authenticated the client it holds a socket for, and
// the alternative — chat verifying a player token itself — would mean the adapter forwarding
// the client's token on every keystroke, which is a secret in a process that has no use for
// one. A deployment that gave this key to anything but an adapter would be giving it the
// ability to speak as any player.
const HeaderPlayer = "X-Otomo-Player"

// Player returns the player id the request is for. A missing or malformed one is a 400: the
// adapter's contract is to name the player, and a request without one has no authorisation
// decision to make.
func Player(w http.ResponseWriter, r *http.Request) (string, bool) {
	raw := r.Header.Get(HeaderPlayer)
	if raw == "" {
		WriteError(w, r, http.StatusBadRequest, "invalid_request", HeaderPlayer+" is required: it names the player this call is for")
		return "", false
	}
	id, err := uuid.Parse(raw)
	if err != nil {
		WriteError(w, r, http.StatusBadRequest, "invalid_request", HeaderPlayer+" must be a player UUID")
		return "", false
	}
	return id.String(), true
}

// WriteError writes the COM-5 error envelope with the given status, code and message,
// filling request_id from the request context.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	writeErrorExtra(w, r, status, code, message, nil)
}

// WriteRefusal answers a *chat.Refusal from its own status and code, and carries Retry-After
// when the refusal names one. It reports whether err was a refusal at all.
func WriteRefusal(w http.ResponseWriter, r *http.Request, err error) bool {
	var refusal *chat.Refusal
	if !errors.As(err, &refusal) {
		return false
	}
	var headers map[string]string
	if refusal.RetryAfter > 0 {
		headers = map[string]string{"Retry-After": strconv.Itoa(refusal.RetryAfter)}
	}
	writeErrorExtra(w, r, refusal.Status, refusal.Code, refusal.Message, headers)
	return true
}

// WriteInternal answers an error that is this service's fault rather than the caller's. The
// detail goes to the log, never to the caller: a database error names tables and a caller has
// nothing to do with it.
func WriteInternal(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusInternalServerError, "internal_error", "the request could not be completed")
}

// errorBody is the COM-5 error envelope.
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

func writeErrorExtra(w http.ResponseWriter, r *http.Request, status int, code, message string, headers map[string]string) {
	for name, value := range headers {
		w.Header().Set(name, value)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody{Error: errorDetail{
		Code:      code,
		Message:   message,
		RequestID: RequestID(r.Context()),
	}})
}

// NotFound is the catch-all for every path no route matches.
func NotFound(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusNotFound, "not_found", "no such route")
}

// maxBodyBytes bounds a request body. A send is a short message and a key, so this is
// generous; the bound is what stops one caller holding a connection open with a body that
// never ends.
const maxBodyBytes = 64 << 10

// decode reads a JSON body into v strictly: unknown fields, a second value and a body over
// the limit are all refused. Strictness is a feature here — an adapter that sends `text`
// instead of `body` must be told, not silently post an empty message.
func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("the body must carry exactly one JSON object")
	}
	return nil
}

// requestIDKey is the context key the request ID is stored under.
type requestIDKey struct{}

// WithRequestID returns a copy of ctx carrying id.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey{}, id)
}

// RequestID returns the ID stored by WithRequestID, or "".
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// Decode is decode for the player listener's handlers: the same strict reading of a JSON body.
func Decode(r *http.Request, v any) error { return decode(r, v) }

// WriteJSON is writeJSON for the player listener's handlers.
func WriteJSON(w http.ResponseWriter, status int, v any) { writeJSON(w, status, v) }
