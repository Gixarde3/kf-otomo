// The Steam provider (design/21 §3.1): a Steamworks Web API session ticket,
// verified by Steam's ISteamUserAuth/AuthenticateUserTicket.
//
// The game asks Steamworks for the ticket with GetAuthTicketForWebApi(identity) and
// passes it in hex. Auth sends it to Steam with this deployment's app id, identity
// string and publisher key; Steam refuses a ticket minted for another app or identity.
// The subject is the player's 64-bit SteamID. The ticket is made single use by the
// transaction that resolves the subject, from the SHA-256 this provider returns.
//
// Nothing here logs or returns the ticket, the key, the request URL (which carries the
// key) or Steam's error text. An outbound failure is reported by kind only, because
// Go's *url.Error prints the URL it failed on.

package identity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/auth/internal/store"
)

// MethodSteam is identity_binding.method for a Steam identity.
const MethodSteam = "steam"

// The shape of a ticket: hex, from 16 to 2048 bytes.
const (
	minSteamTicketHex = 32
	maxSteamTicketHex = 4096
)

// maxSteamResponse caps the body read from Steam; a real answer is a few hundred bytes.
const maxSteamResponse = 64 << 10

// providerRetryAfter is the Retry-After of a provider_unavailable answer.
const providerRetryAfter = 5 * time.Second

// maxProviderBody is the request-body cap of a provider sign-in or link: a ticket of the
// longest accepted form plus its JSON, with room to spare.
const maxProviderBody = 8 << 10

// SteamSettings is the Steam provider's configuration (design/21 §11).
type SteamSettings struct {
	APIURL          string        // AUTH_STEAM_API_URL, no trailing slash needed
	AppID           string        // AUTH_STEAM_APP_ID
	Key             string        // the publisher Web API key read from AUTH_STEAM_WEBAPI_KEY_FILE
	Identity        string        // AUTH_STEAM_IDENTITY
	Timeout         time.Duration // AUTH_STEAM_TIMEOUT
	ReplayWindow    time.Duration // AUTH_STEAM_TICKET_REPLAY_WINDOW
	RefuseVACBanned bool          // AUTH_STEAM_REFUSE_VAC_BANNED
}

// Steam verifies Steam tickets. The zero value and nil are a provider that is not
// configured, answering every request 503 provider_not_configured.
type Steam struct {
	settings SteamSettings
	client   *http.Client
	observer Observer
	log      *slog.Logger
	now      func() time.Time
}

// NewSteam returns a Steam provider. client may be nil for http.DefaultClient's
// transport; the per-request deadline is settings.Timeout either way.
func NewSteam(settings SteamSettings, client *http.Client, log *slog.Logger) *Steam {
	if client == nil {
		// No redirects: the request URL carries the key, and Steam's API never redirects.
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Steam{settings: settings, client: client, log: log, now: time.Now}
}

// Configured reports whether Steam sign-in can run: an app id and a non-empty key.
func (s *Steam) Configured() bool {
	return s != nil && s.settings.AppID != "" && s.settings.Key != ""
}

// SetObserver sets where the provider reports its checks. Call it before serving.
func (s *Steam) SetObserver(o Observer) {
	if s != nil {
		s.observer = o
	}
}

// Method is "steam".
func (s *Steam) Method() string { return MethodSteam }

// Usage describes the body.
func (s *Steam) Usage() string {
	return `body must be {"ticket": "<the hex Steam Web API ticket from GetAuthTicketForWebApi>"}`
}

// MaxBody is this provider's request-body cap.
func (s *Steam) MaxBody() int64 { return maxProviderBody }

type steamRequest struct {
	Ticket *string `json:"ticket"`
}

// steamAnswer is AuthenticateUserTicket's body: params on success, error otherwise.
type steamAnswer struct {
	Response struct {
		Params *struct {
			Result          string `json:"result"`
			SteamID         string `json:"steamid"`
			OwnerSteamID    string `json:"ownersteamid"`
			VACBanned       bool   `json:"vacbanned"`
			PublisherBanned bool   `json:"publisherbanned"`
		} `json:"params"`
		Error *json.RawMessage `json:"error"`
	} `json:"response"`
}

// Authenticate verifies the ticket with Steam.
func (s *Steam) Authenticate(ctx context.Context, body json.RawMessage) (Subject, error) {
	if !s.Configured() {
		s.check(CheckNotConfigured)
		return Subject{}, NotConfigured("Steam")
	}
	var req steamRequest
	if err := json.Unmarshal(body, &req); err != nil || req.Ticket == nil || !isSteamTicket(*req.Ticket) {
		return Subject{}, ErrMalformed
	}
	ticket := strings.ToLower(*req.Ticket)

	answer, refusal := s.ask(ctx, ticket)
	if refusal != nil {
		return Subject{}, refusal
	}
	p := answer.Response.Params
	if answer.Response.Error != nil || p == nil || p.Result != "OK" || !isSteamID(p.SteamID) {
		s.check(CheckInvalid)
		return Subject{}, invalidCredential(len(ticket), "steam_result")
	}
	if p.PublisherBanned || (p.VACBanned && s.settings.RefuseVACBanned) {
		s.check(CheckBanned)
		return Subject{}, &Refusal{
			Status: http.StatusForbidden, Code: "provider_banned",
			Message: "this Steam account may not sign in to this game",
			Length:  len(ticket), Check: "steam_banned",
		}
	}

	s.check(CheckOK)
	sum := sha256.Sum256([]byte(ticket))
	return Subject{
		Method:      MethodSteam,
		ExternalID:  p.SteamID,
		DisplayHint: p.SteamID,
		SingleUse:   &store.SingleUse{Method: MethodSteam, Hash: sum[:], ExpiresAt: s.now().Add(s.settings.ReplayWindow)},
	}, nil
}

// ask calls AuthenticateUserTicket, returning Steam's answer or the refusal its failure
// means.
func (s *Steam) ask(ctx context.Context, ticket string) (steamAnswer, *Refusal) {
	q := url.Values{}
	q.Set("key", s.settings.Key)
	q.Set("appid", s.settings.AppID)
	q.Set("ticket", ticket)
	q.Set("identity", s.settings.Identity)
	endpoint := strings.TrimRight(s.settings.APIURL, "/") + "/ISteamUserAuth/AuthenticateUserTicket/v1/?" + q.Encode()

	ctx, cancel := context.WithTimeout(ctx, s.settings.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		s.log.LogAttrs(ctx, slog.LevelError, "steam request could not be built; check AUTH_STEAM_API_URL")
		s.check(CheckUnavailable)
		return steamAnswer{}, Unavailable("Steam", len(ticket), "steam_request")
	}
	start := time.Now()
	resp, err := s.client.Do(req)
	if s.observer != nil {
		s.observer.ProviderRequest(MethodSteam, time.Since(start))
	}
	if err != nil {
		kind := "network"
		if errors.Is(err, context.DeadlineExceeded) {
			kind = "timeout"
		}
		s.log.LogAttrs(ctx, slog.LevelWarn, "steam unreachable", slog.String("kind", kind))
		s.check(CheckUnavailable)
		return steamAnswer{}, Unavailable("Steam", len(ticket), "steam_"+kind)
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		s.log.LogAttrs(ctx, slog.LevelError, "steam refused the publisher web api key; check AUTH_STEAM_WEBAPI_KEY_FILE",
			slog.Int("status", resp.StatusCode))
		s.check(CheckKeyRefused)
		return steamAnswer{}, Unavailable("Steam", len(ticket), "steam_key_refused")
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 ||
		(resp.StatusCode >= 300 && resp.StatusCode < 400):
		s.log.LogAttrs(ctx, slog.LevelWarn, "steam unavailable", slog.Int("status", resp.StatusCode))
		s.check(CheckUnavailable)
		return steamAnswer{}, Unavailable("Steam", len(ticket), "steam_status")
	case resp.StatusCode != http.StatusOK:
		s.check(CheckInvalid)
		return steamAnswer{}, invalidCredential(len(ticket), "steam_status")
	}

	var answer steamAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxSteamResponse)).Decode(&answer); err != nil {
		s.log.LogAttrs(ctx, slog.LevelWarn, "steam answered with a body that is not its JSON shape")
		s.check(CheckUnavailable)
		return steamAnswer{}, Unavailable("Steam", len(ticket), "steam_body")
	}
	return answer, nil
}

func (s *Steam) check(result string) {
	if s != nil && s.observer != nil {
		s.observer.ProviderCheck(MethodSteam, result)
	}
}

// NotConfigured is the refusal of a provider this deployment has not set up
// (design/21 §3.4).
func NotConfigured(name string) *Refusal {
	return &Refusal{
		Status: http.StatusServiceUnavailable, Code: "provider_not_configured",
		Message: name + " sign-in is not configured on this server",
		Check:   "not_configured",
	}
}

// Unavailable is the refusal of a provider that could not be asked, or refused this
// deployment's own credentials.
func Unavailable(name string, length int, check string) *Refusal {
	return &Refusal{
		Status: http.StatusServiceUnavailable, Code: "provider_unavailable",
		Message: name + " could not be reached; try again shortly",
		Length:  length, Check: check, RetryAfter: providerRetryAfter,
	}
}

// invalidCredential is every verification failure: one code, so the answer never says
// which check failed (design/21 §4).
func invalidCredential(length int, check string) *Refusal {
	return &Refusal{
		Status: http.StatusUnauthorized, Code: "invalid_credential",
		Message: "the credential is not valid", Length: length, Check: check,
	}
}

func isSteamTicket(t string) bool {
	if len(t) < minSteamTicketHex || len(t) > maxSteamTicketHex || len(t)%2 != 0 {
		return false
	}
	_, err := hex.DecodeString(t)
	return err == nil
}

// isSteamID reports a 64-bit SteamID in decimal: 17 digits.
func isSteamID(id string) bool {
	if len(id) != 17 {
		return false
	}
	for _, c := range id {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
