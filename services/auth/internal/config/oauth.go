// Google and generic OAuth 2.0 / OIDC provider settings (design/21 §3.2, §11).
//
// Every URL here is operator configuration and must be https outside AUTH_ENV=dev, so a
// provider reached over plain HTTP cannot be answered by anything on the network. A
// provider is a name and a handful of variables; nothing about Discord, Twitch or a
// self-hosted OIDC server is code.

package config

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// DefaultGoogleTokenURL and DefaultGoogleJWKSURL are Google's endpoints.
const (
	DefaultGoogleTokenURL = "https://oauth2.googleapis.com/token"
	DefaultGoogleJWKSURL  = "https://www.googleapis.com/oauth2/v3/certs"
)

// MaxOAuthProviders bounds the generic providers: each adds series to the metrics.
const MaxOAuthProviders = 8

// providerName is a generic provider's name: it is the binding method, a metric label
// and part of an environment variable, so it is short, lower case and plain.
var providerName = regexp.MustCompile(`^[a-z][a-z0-9]{1,15}$`)

// ReservedMethods are binding methods a generic provider may not take: they belong to
// built-in providers, or to the fixture and the device login.
var ReservedMethods = map[string]bool{
	"device": true, "steam": true, "google": true, "apple": true, "fixture": true, "other": true, "oauth": true, "anonymous": true,
}

// OAuthProvider is one generic provider's configuration. Exactly one of UserinfoURL
// (plain OAuth 2.0) and JWKSURL with Issuers (OIDC) is set.
type OAuthProvider struct {
	Name          string
	Label         string
	ClientID      string
	SecretFile    string // a path, never the value
	TokenURL      string
	TokenAuth     string // "post" (default) or "basic"
	UserinfoURL   string
	SubjectField  string
	JWKSURL       string
	Issuers       []string
	RedirectURIs  []string
	AllowLoopback bool
	Timeout       time.Duration
	// AllowMutableSubject accepts a SubjectField the player can change (see
	// MutableSubjectFields). Off by default: it allows account takeover.
	AllowMutableSubject bool
	// DisabledReason, when set, says what is missing: the provider is off, answers 503
	// provider_not_configured, and the service logs it as a warning at startup.
	DisabledReason string
}

// MutableSubjectFields are userinfo fields that name a player but can be changed by them or
// released and re-claimed by someone else (a username, an email, a display name). A subject
// taken from one would let a new holder sign in to the old holder's account, so
// AUTH_OAUTH_<NAME>_SUBJECT_FIELD refuses them unless explicitly allowed. The subject must be
// the provider's immutable id.
var MutableSubjectFields = map[string]bool{
	"username": true, "user_name": true, "login": true, "email": true, "mail": true, "email_address": true,
	"name": true, "global_name": true, "display_name": true, "displayname": true, "nickname": true, "nick": true,
	"handle": true, "screen_name": true, "preferred_username": true, "phone": true, "phone_number": true,
	"discriminator": true, "vanity": true,
}

// loadGoogle reads the Google settings into cfg.
func (cfg *Config) loadGoogle(problems *[]string) {
	cfg.GoogleClientID = stringVar("AUTH_GOOGLE_CLIENT_ID", "")
	cfg.GoogleClientSecretFile = stringVar("AUTH_GOOGLE_CLIENT_SECRET_FILE", "")
	cfg.GoogleTokenURL = stringVar("AUTH_GOOGLE_TOKEN_URL", DefaultGoogleTokenURL)
	cfg.GoogleJWKSURL = stringVar("AUTH_GOOGLE_JWKS_URL", DefaultGoogleJWKSURL)
	cfg.GoogleTimeout = boundedPosDurVar("AUTH_GOOGLE_TIMEOUT", 5*time.Second, MaxProviderTimeout, problems)
	*problems = append(*problems, providerURLProblem("AUTH_GOOGLE_TOKEN_URL", cfg.GoogleTokenURL, cfg.Env)...)
	*problems = append(*problems, providerURLProblem("AUTH_GOOGLE_JWKS_URL", cfg.GoogleJWKSURL, cfg.Env)...)
}

// DefaultAppleJWKSURL is Apple's published key set.
const DefaultAppleJWKSURL = "https://appleid.apple.com/auth/keys"

// loadApple reads the Sign in with Apple settings into cfg. Apple is on when at least one
// client id is set; there is no secret, because the identity token is verified offline.
func (cfg *Config) loadApple(problems *[]string) {
	cfg.AppleClientIDs = splitList(os.Getenv("AUTH_APPLE_CLIENT_IDS"))
	cfg.AppleJWKSURL = stringVar("AUTH_APPLE_JWKS_URL", DefaultAppleJWKSURL)
	cfg.AppleRequireNonce = boolVar("AUTH_APPLE_REQUIRE_NONCE", true, problems)
	cfg.AppleTimeout = boundedPosDurVar("AUTH_APPLE_TIMEOUT", 5*time.Second, MaxProviderTimeout, problems)
	*problems = append(*problems, providerURLProblem("AUTH_APPLE_JWKS_URL", cfg.AppleJWKSURL, cfg.Env)...)
}

// loadOAuthProviders reads AUTH_OAUTH_PROVIDERS and each named provider's variables.
func (cfg *Config) loadOAuthProviders(problems *[]string) {
	raw := os.Getenv("AUTH_OAUTH_PROVIDERS")
	if strings.TrimSpace(raw) == "" {
		return
	}
	seen := map[string]bool{}
	for _, name := range splitList(raw) {
		switch {
		case !providerName.MatchString(name):
			*problems = append(*problems, fmt.Sprintf("AUTH_OAUTH_PROVIDERS name %q must be 2 to 16 lower-case letters and digits, starting with a letter", name))
			continue
		case ReservedMethods[name]:
			*problems = append(*problems, fmt.Sprintf("AUTH_OAUTH_PROVIDERS name %q is reserved", name))
			continue
		case seen[name]:
			*problems = append(*problems, fmt.Sprintf("AUTH_OAUTH_PROVIDERS names %q twice", name))
			continue
		}
		seen[name] = true
		if len(seen) > MaxOAuthProviders {
			*problems = append(*problems, fmt.Sprintf("AUTH_OAUTH_PROVIDERS names more than %d providers", MaxOAuthProviders))
			return
		}
		cfg.OAuthProviders = append(cfg.OAuthProviders, loadOAuthProvider(name, cfg.Env, problems))
	}
}

func loadOAuthProvider(name, env string, problems *[]string) OAuthProvider {
	pre := "AUTH_OAUTH_" + strings.ToUpper(name) + "_"
	p := OAuthProvider{
		Name:                name,
		Label:               stringVar(pre+"LABEL", name),
		ClientID:            stringVar(pre+"CLIENT_ID", ""),
		SecretFile:          stringVar(pre+"CLIENT_SECRET_FILE", ""),
		TokenURL:            stringVar(pre+"TOKEN_URL", ""),
		TokenAuth:           strings.ToLower(stringVar(pre+"TOKEN_AUTH", "post")),
		UserinfoURL:         stringVar(pre+"USERINFO_URL", ""),
		SubjectField:        stringVar(pre+"SUBJECT_FIELD", "id"),
		JWKSURL:             stringVar(pre+"JWKS_URL", ""),
		Issuers:             splitList(os.Getenv(pre + "ISSUERS")),
		RedirectURIs:        splitList(os.Getenv(pre + "REDIRECT_URIS")),
		AllowLoopback:       boolVar(pre+"ALLOW_LOOPBACK", false, problems),
		AllowMutableSubject: boolVar(pre+"ALLOW_MUTABLE_SUBJECT", false, problems),
		Timeout:             boundedPosDurVar(pre+"TIMEOUT", 5*time.Second, MaxProviderTimeout, problems),
	}
	// Real misconfiguration that could be unsafe stops startup: a non-https URL outside dev,
	// a redirect entry that is not an absolute URI, and a mutable subject field.
	if p.TokenURL != "" {
		*problems = append(*problems, providerURLProblem(pre+"TOKEN_URL", p.TokenURL, env)...)
	}
	if p.TokenAuth != "post" && p.TokenAuth != "basic" {
		*problems = append(*problems, fmt.Sprintf("%sTOKEN_AUTH %q is not post or basic", pre, p.TokenAuth))
	}
	if p.UserinfoURL != "" {
		*problems = append(*problems, providerURLProblem(pre+"USERINFO_URL", p.UserinfoURL, env)...)
		if MutableSubjectFields[strings.ToLower(p.SubjectField)] && !p.AllowMutableSubject {
			*problems = append(*problems, fmt.Sprintf(
				"%sSUBJECT_FIELD %q is a field the player can change or release, so another player could claim it and take the account over; "+
					"use the provider's immutable numeric id (or set %sALLOW_MUTABLE_SUBJECT=true to accept that risk)", pre, p.SubjectField, pre))
		}
	}
	if p.JWKSURL != "" {
		*problems = append(*problems, providerURLProblem(pre+"JWKS_URL", p.JWKSURL, env)...)
	}
	for _, u := range p.RedirectURIs {
		if pu, err := url.Parse(u); err != nil || pu.Scheme == "" || pu.Fragment != "" || pu.User != nil {
			*problems = append(*problems, fmt.Sprintf("%sREDIRECT_URIS entry %q is not an absolute URI without user info or fragment", pre, u))
		}
	}

	// What is merely missing or ambiguous disables this provider, with a warning at startup
	// naming it, and leaves device login and every other provider running.
	var missing []string
	if p.TokenURL == "" {
		missing = append(missing, pre+"TOKEN_URL")
	}
	switch {
	case p.UserinfoURL != "" && (p.JWKSURL != "" || len(p.Issuers) > 0):
		missing = append(missing, "only one of "+pre+"USERINFO_URL or "+pre+"JWKS_URL with "+pre+"ISSUERS (both are set)")
	case p.UserinfoURL == "" && (p.JWKSURL == "" || len(p.Issuers) == 0):
		missing = append(missing, pre+"USERINFO_URL, or "+pre+"JWKS_URL and "+pre+"ISSUERS")
	}
	if len(p.RedirectURIs) == 0 && !p.AllowLoopback {
		missing = append(missing, pre+"REDIRECT_URIS or "+pre+"ALLOW_LOOPBACK=true")
	}
	if len(missing) > 0 {
		p.DisabledReason = "missing or inconsistent: " + strings.Join(missing, ", ")
	}
	return p
}

// splitList splits a comma-separated value, dropping blanks.
func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
