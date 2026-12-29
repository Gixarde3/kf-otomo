package server

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"net/http"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/api"
)

// withRequestID attaches an id to every request, so a refusal a client reports and the log line
// that explains it carry the same token.
func withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if id == "" {
			var buf [8]byte
			if _, err := rand.Read(buf[:]); err == nil {
				id = hex.EncodeToString(buf[:])
			}
		}
		w.Header().Set("X-Request-Id", id)
		next.ServeHTTP(w, r.WithContext(api.WithRequestID(r.Context(), id)))
	})
}

// withAccessLog writes one line per request. It is the internal listener, so every caller is an
// adapter and the volume is messages, not page views: a line each is affordable and is what makes
// "the client says it sent something" answerable.
func (s *Server) withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.log.Info("request",
			slog.String("request_id", api.RequestID(r.Context())),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.status),
			slog.Duration("took", time.Since(start)),
		)
	})
}

// withRecover turns a panic into a 500 in the COM-5 envelope rather than a dropped connection,
// and logs it with the request id so the caller's token finds it.
func (s *Server) withRecover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic serving a request",
					slog.String("request_id", api.RequestID(r.Context())),
					slog.String("path", r.URL.Path),
					slog.Any("panic", v),
				)
				api.WriteInternal(w, r)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
