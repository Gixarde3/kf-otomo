// Package api holds the matchmaker's HTTP handlers and the wire formats they speak.
//
// Handlers are plain constructors that take their dependencies as arguments, so the
// server package owns routing and wiring and this package stays testable without a
// listener. Every 4xx and 5xx uses the COM-5 error envelope defined here.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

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

// errorBody is the COM-5 error envelope, the only error shape this service returns.
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

// WriteError writes the COM-5 envelope with status, code and message, filling
// request_id from the request context.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody{Error: errorDetail{
		Code:      code,
		Message:   message,
		RequestID: RequestID(r.Context()),
	}})
}

// NotFound is the fallback for every path no route matches: the whole public listener
// in M2, and anything unknown on the internal one. A plain 404 does not advertise what
// exists on another listener.
func NotFound(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusNotFound, "not_found", "no such route")
}

// maxBodyBytes bounds a request body. Every body this service accepts is a match id, a roster
// and a source — a few kilobytes at most — so a megabyte is generous and a bound is not
// optional: an unbounded decoder lets one caller hold a connection with a body that never ends.
const maxBodyBytes = 1 << 20

// decode reads a JSON body into v strictly: unknown fields, a second value and a body over the
// limit are all refused. Strictness is deliberate — a caller that sends `players` when the route
// takes `player_ids` must be told it was ignored, not silently registered with no roster.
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
