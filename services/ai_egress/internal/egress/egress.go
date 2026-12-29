// Package egress is the one path a provider call takes (design/45-ai-features.md §3): the master
// switch, the kill switch, the feature's policy and owner, the allowed models, the daily budgets,
// the scrubber, the call, and the usage record, in that order. A handler never calls a provider
// directly; it calls a Gateway method, so no feature can skip a step.
package egress

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/ai_egress/internal/policy"
	"github.com/otomo-live/otomo/services/ai_egress/internal/provider"
	"github.com/otomo-live/otomo/services/ai_egress/internal/scrub"
	"github.com/otomo-live/otomo/services/ai_egress/internal/store"
	"github.com/otomo-live/otomo/services/ai_egress/internal/translate"
)

// Store is what the gateway needs from the database.
type Store interface {
	Switch(ctx context.Context) (store.Switch, error)
	Reserve(ctx context.Context, day time.Time, limits []store.Limit) error
	Settle(ctx context.Context, day time.Time, scopes []store.Scope, tokens int64) error
	Record(ctx context.Context, u store.Usage) error
}

// Caller is who is asking. A deployment-key feature is called by a service (ID "service:chat",
// Role "chat"); a team-key feature by a staff member (ID the account id, Role their highest role).
type Caller struct {
	Owner policy.Owner
	ID    string
	Role  string
}

// Refusal codes, which are also the COM-5 error codes the API answers with.
const (
	CodeDisabled        = "ai_disabled"    // AI_EGRESS_ENABLED is false
	CodeKilled          = "ai_killed"      // the kill switch is pulled
	CodeFeatureOff      = "ai_feature_off" // the policy does not turn the feature on
	CodeWrongOwner      = "ai_wrong_owner" // a service asked for a staff feature, or the reverse
	CodeNoProvider      = "ai_no_provider" // no provider is configured for the feature's owner
	CodeModelNotAllowed = "ai_model_not_allowed"
	CodeBudget          = "ai_budget_exhausted"
	CodeProvider        = "ai_provider_error"
)

// Refused is a call the gateway did not make, or one the provider failed.
type Refused struct {
	Code    string
	Message string
	// Retryable is true for a provider failure that may succeed on another attempt.
	Retryable  bool
	RetryAfter time.Duration
}

func (r *Refused) Error() string { return r.Code + ": " + r.Message }

// Gateway is the service's core.
type Gateway struct {
	// Enabled is the master switch (AI_EGRESS_ENABLED). Off by default: nothing leaves.
	Enabled bool
	Policy  *policy.Policy
	// Clients are the configured providers by owner: the deployment's key and the team's key.
	Clients map[policy.Owner]provider.Client
	Store   Store
	Now     func() time.Time
	Log     *slog.Logger
}

func (g *Gateway) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *Gateway) log() *slog.Logger {
	if g.Log != nil {
		return g.Log
	}
	return slog.Default()
}

// admitted is a call that passed every check and holds a reserved request.
type admitted struct {
	feature policy.Feature
	client  provider.Client
	scopes  []store.Scope
	day     time.Time
	usage   store.Usage
	start   time.Time
}

// admit runs every check before a call and reserves one request on each budget the call is charged
// to. A refusal is recorded in the usage record too, so an operator can see what was turned away.
func (g *Gateway) admit(ctx context.Context, name string, c Caller) (*admitted, error) {
	u := store.Usage{Feature: name, Owner: string(c.Owner), Caller: c.ID, CallerRole: c.Role}
	refuse := func(outcome, code, msg string) (*admitted, error) {
		u.Outcome = outcome
		g.record(ctx, u)
		return nil, &Refused{Code: code, Message: msg}
	}
	owner, known := policy.Features[name]
	if !known {
		return nil, &Refused{Code: CodeFeatureOff, Message: "no such feature"}
	}
	if owner != c.Owner {
		return nil, &Refused{Code: CodeWrongOwner, Message: fmt.Sprintf("%s is a %s-key feature", name, owner)}
	}
	if !g.Enabled {
		return refuse("refused_off", CodeDisabled, "AI features are off in this deployment (AI_EGRESS_ENABLED)")
	}
	sw, err := g.Store.Switch(ctx)
	if err != nil {
		return nil, fmt.Errorf("read the kill switch: %w", err)
	}
	if sw.Killed {
		return refuse("refused_killed", CodeKilled, "AI features are stopped by the kill switch")
	}
	f, on := g.Policy.Feature(name)
	if !on {
		if f.Enabled && !g.Policy.ModelAllowed(f.Model) {
			return refuse("refused_model", CodeModelNotAllowed, "the feature's model is not on the allowed list")
		}
		return refuse("refused_off", CodeFeatureOff, "the AI policy does not turn this feature on")
	}
	u.Model = f.Model
	client := g.Clients[owner]
	if client == nil {
		return refuse("refused_off", CodeNoProvider, fmt.Sprintf("no provider is configured for the %s key", owner))
	}
	u.Provider = client.Kind()

	limits := []store.Limit{{Scope: store.Scope{Kind: "feature", Key: name}, Requests: f.Daily.Requests, Tokens: f.Daily.Tokens}}
	if owner == policy.OwnerTeam {
		b := g.Policy.StaffBudget(c.Role)
		if !b.Allows() {
			return refuse("refused_budget", CodeBudget, fmt.Sprintf("the %s role has no daily AI budget", c.Role))
		}
		limits = append(limits, store.Limit{Scope: store.Scope{Kind: "staff", Key: c.ID}, Requests: b.Requests, Tokens: b.Tokens})
	}
	day := store.Day(g.now())
	if err := g.Store.Reserve(ctx, day, limits); err != nil {
		var ex *store.Exhausted
		if errors.As(err, &ex) {
			return refuse("refused_budget", CodeBudget, ex.Error())
		}
		return nil, fmt.Errorf("reserve the budget: %w", err)
	}
	scopes := make([]store.Scope, len(limits))
	for i, l := range limits {
		scopes[i] = l.Scope
	}
	return &admitted{feature: f, client: client, scopes: scopes, day: day, usage: u, start: g.now()}, nil
}

// finish settles the tokens and writes the usage row.
func (g *Gateway) finish(ctx context.Context, a *admitted, usage provider.Usage, callErr error) error {
	u := a.usage
	u.InputTokens, u.OutputTokens, u.Estimated = usage.InputTokens, usage.OutputTokens, usage.Estimated
	u.DurationMS = int(g.now().Sub(a.start).Milliseconds())
	u.Outcome = "ok"
	if callErr != nil {
		u.Outcome = "provider_error"
	}
	if err := g.Store.Settle(context.WithoutCancel(ctx), a.day, a.scopes, usage.Total()); err != nil {
		g.log().Error("could not charge a finished AI call to its budgets", slog.Any("error", err), slog.String("feature", u.Feature))
	}
	g.record(ctx, u)
	if callErr != nil {
		r := &Refused{Code: CodeProvider, Message: callErr.Error(), Retryable: translate.IsRetryable(callErr)}
		var te *translate.Error
		if errors.As(callErr, &te) {
			r.RetryAfter = te.RetryAfter
		}
		return r
	}
	return nil
}

func (g *Gateway) record(ctx context.Context, u store.Usage) {
	if u.Caller == "" {
		u.Caller = "unknown"
	}
	if err := g.Store.Record(context.WithoutCancel(ctx), u); err != nil {
		g.log().Error("could not write the AI usage record", slog.Any("error", err), slog.String("feature", u.Feature))
	}
}

// Translate is chat's translation feature (deployment key). The message and its context are
// scrubbed of personal details before they leave.
func (g *Gateway) Translate(ctx context.Context, c Caller, req translate.Request) (map[string]string, error) {
	a, err := g.admit(ctx, policy.FeatureChatTranslation, c)
	if err != nil {
		return nil, err
	}
	n := 0
	req.Text, n = Scrub(req.Text)
	a.usage.Scrubbed += n
	lines := make([]translate.Line, len(req.Context))
	for i, l := range req.Context {
		lines[i] = l
		lines[i].Text, n = Scrub(l.Text)
		a.usage.Scrubbed += n
	}
	req.Context = lines
	if a.feature.MaxOutputTokens > 0 && (req.MaxOutputTokens <= 0 || req.MaxOutputTokens > a.feature.MaxOutputTokens) {
		req.MaxOutputTokens = a.feature.MaxOutputTokens
	}
	texts, usage, callErr := a.client.Translate(ctx, a.feature.Model, req)
	if err := g.finish(ctx, a, usage, callErr); err != nil {
		return nil, err
	}
	return texts, nil
}

// Complete is a team-key completion for a staff feature. system is the feature's fixed prompt, built
// by the service; user is the caller's text and is scrubbed.
func (g *Gateway) Complete(ctx context.Context, feature string, c Caller, req provider.Request) (provider.Response, error) {
	a, err := g.admit(ctx, feature, c)
	if err != nil {
		return provider.Response{}, err
	}
	var n int
	req.User, n = Scrub(req.User)
	a.usage.Scrubbed += n
	req.Model = a.feature.Model
	if a.feature.MaxOutputTokens > 0 && (req.MaxOutputTokens <= 0 || req.MaxOutputTokens > a.feature.MaxOutputTokens) {
		req.MaxOutputTokens = a.feature.MaxOutputTokens
	}
	resp, callErr := a.client.Complete(ctx, req)
	if err := g.finish(ctx, a, resp.Usage, callErr); err != nil {
		return provider.Response{}, err
	}
	return resp, nil
}

// placeholders are what the scrubber writes in place of what it removes.
var placeholders = []string{scrub.User, scrub.Email, scrub.IP, scrub.Token, scrub.Secret}

// Scrub removes personal details from text with telemetry's scrubber and says how many it replaced.
func Scrub(s string) (string, int) {
	out := scrub.Text(s)
	n := 0
	for _, p := range placeholders {
		n += strings.Count(out, p) - strings.Count(s, p)
	}
	return out, max(n, 0)
}
