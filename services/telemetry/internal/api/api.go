// Package api holds the telemetry service's HTTP handlers and the wire formats they speak.
//
// Handlers are constructors that take their dependencies as arguments, so the server package owns
// routing and the guards and this package stays testable without a listener or a database. Every 4xx and
// 5xx uses the COM-5 error envelope defined here.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"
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

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

// WriteError writes the COM-5 envelope.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	setCommon(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody{Error: errorDetail{Code: code, Message: message, RequestID: RequestID(r.Context())}})
}

// writeRetry is WriteError with a Retry-After header, for 429 and 503.
func writeRetry(w http.ResponseWriter, r *http.Request, status int, code, message string, after time.Duration) {
	secs := int(after.Seconds())
	if after > 0 && float64(secs) < after.Seconds() {
		secs++
	}
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	WriteError(w, r, status, code, message)
}

// NotFound is the fallback for every path no route matches.
func NotFound(w http.ResponseWriter, r *http.Request) {
	WriteError(w, r, http.StatusNotFound, "not_found", "no such route")
}

// setCommon sets the headers every response carries. nosniff and no-store matter more here than
// elsewhere: the bodies hold client-supplied text.
func setCommon(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	setCommon(w)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Healthz is liveness: the process is up and answering. It never consults a dependency.
func Healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

// Readyz returns the readiness handler: 200 when check returns nil, otherwise 503 with the error text,
// which names what is missing.
func Readyz(check func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if err := check(r.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(err.Error() + "\n"))
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	}
}
