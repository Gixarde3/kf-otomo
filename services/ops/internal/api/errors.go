// Package api holds the ops service's HTTP handlers and the wire formats they speak.
//
// Handlers are plain constructors that take their dependencies as arguments, so the
// server package owns routing and wiring and this package stays testable without a
// listener. Every 4xx and 5xx uses the COM-5 error envelope defined here.
package api

import (
	"context"
	"encoding/json"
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
	// Details carries structured context, such as the revision a stale write lost to.
	// Absent unless set, so no existing response changes.
	Details any `json:"details,omitempty"`
}

// WriteError writes the COM-5 envelope with status, code and message, filling
// request_id from the request context.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	WriteErrorDetails(w, r, status, code, message, nil)
}

// WriteErrorDetails is WriteError with a details object; nil writes none.
func WriteErrorDetails(w http.ResponseWriter, r *http.Request, status int, code, message string, details any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody{Error: errorDetail{
		Code:      code,
		Message:   message,
		RequestID: RequestID(r.Context()),
		Details:   details,
	}})
}

// NotFound is the fallback for every path no route matches: the whole public listener
// in M2, and anything unknown on the internal one. A plain 404 does not advertise what
// exists on another listener.
func NotFound(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusNotFound, "not_found", "no such route")
}
