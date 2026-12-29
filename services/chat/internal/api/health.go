// Liveness and readiness, served on the metrics listener only.

package api

import (
	"context"
	"net/http"
)

// Healthz is liveness: the process is up and answering. It never consults a dependency, so a
// database outage cannot get the container restarted.
func Healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte("ok\n"))
}

// Readyz returns the readiness handler: 200 when check returns nil, otherwise 503 with the
// error's text, which names what is missing.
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
