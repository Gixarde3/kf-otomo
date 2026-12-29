// Package api holds the economy service's HTTP handlers and the wire formats they speak.
//
// Handlers are plain constructors that take their dependencies as arguments, so the server
// package owns routing and wiring and this package stays testable without a listener. Every
// 4xx and 5xx uses the COM-5 error envelope defined here.
//
// Scope: this package carries the ledger's routes only — a player's own wallet, and the two
// internal routes a caller uses to be paid. The shop, inventory, gacha, loot-table and admin
// routes are EC-B3…EC-B8 and are deliberately absent; the catalogue they will read is not
// built yet, and a route that answers a made-up price would be worse than one that 404s.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// maxBodyBytes bounds a request body. Every body this service accepts is a handful of fields;
// a megabyte of JSON is a mistake or an attack, and either way it is refused before it is read
// into memory.
const maxBodyBytes = 64 << 10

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

// WriteError writes the COM-5 envelope with status, code and message, filling request_id from
// the request context.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody{Error: errorDetail{
		Code:      code,
		Message:   message,
		RequestID: RequestID(r.Context()),
	}})
}

// NotFound is the fallback for every path no route matches: anything unknown on either
// listener. A plain 404 does not advertise what exists on the other listener.
func NotFound(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusNotFound, "not_found", "no such route")
}

// decode reads a JSON body into v strictly: unknown fields, a second value and a body over the
// limit are all refused. Strictness is deliberate here — a caller that sends `amount` when the
// route takes `class` (T2) must be told it was ignored, not silently paid nothing.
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

// writeJSON answers 200 with v encoded.
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
