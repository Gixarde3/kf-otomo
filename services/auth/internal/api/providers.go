// GET /auth/providers: the sign-in methods this deployment offers (design/41, P5-3 in the
// roadmap's terms: provider sets per deployment).
//
// Each deployment enables its own set by configuration alone, and this list is exactly that
// set: the device login always, and Steam, Google, Apple and each generic provider only
// when it is configured. A client asks before it draws its sign-in screen, so a build
// shipped to several deployments shows each one's buttons without a rebuild. No token is
// needed and nothing about a player is read.

package api

import (
	"net/http"
)

// ProviderInfo is one entry of the list.
type ProviderInfo struct {
	Method string `json:"method"`
	Label  string `json:"label"`
	// Kind is what the client sends: device (a device id), ticket (a Steam ticket),
	// oauth_code (an authorization code with PKCE), identity_token (an Apple token).
	Kind       string `json:"kind"`
	SignIn     bool   `json:"sign_in"`
	Link       bool   `json:"link"`
	SignInPath string `json:"sign_in_path"`
	LinkPath   string `json:"link_path,omitempty"`
}

type providersResponse struct {
	SchemaVersion int            `json:"schema_version"`
	Providers     []ProviderInfo `json:"providers"`
}

// Providers returns the GET /auth/providers handler for a list fixed at startup.
func Providers(list []ProviderInfo) http.HandlerFunc {
	if list == nil {
		list = []ProviderInfo{}
	}
	body := providersResponse{SchemaVersion: schemaVersion, Providers: list}
	return func(w http.ResponseWriter, r *http.Request) {
		// The list changes only with a restart; a minute of caching costs nothing.
		w.Header().Set("Cache-Control", "public, max-age=60")
		writeJSON(w, http.StatusOK, body)
	}
}
