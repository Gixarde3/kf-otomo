// Package api: the handler table.

package api

import "net/http"

// Handlers returns one handler per route in Routes(), keyed by route pattern. It is the only
// place a route is bound to a handler, so a route added to the table without a handler is a
// start-up failure in server.Run rather than a 404 nobody notices — and a handler added here
// without a route is caught by the same test that checks the table both ways.
func Handlers(d Deps) map[string]http.Handler {
	return map[string]http.Handler{
		http.MethodPost + " " + InternalPrefix + "/matches":             RegisterMatch(d),
		http.MethodPost + " " + InternalPrefix + "/matches/{id}/ended":  MatchEnded(d),
		http.MethodGet + " " + InternalPrefix + "/matches/{id}/players": MatchPlayers(d),

		http.MethodGet + " " + InternalPrefix + "/subjects/{player_id}":    SubjectExport(d),
		http.MethodDelete + " " + InternalPrefix + "/subjects/{player_id}": SubjectErase(d),
	}
}
