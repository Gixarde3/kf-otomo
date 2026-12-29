// Package provider is how the AI egress service talks to a model provider.
//
// Two shapes of call leave the deployment. A translation (chat's) goes through the translate
// package's engines, which are chat's own, copied here and kept identical by
// ci/scripts/shared-package-drift.sh: the prompt, the answer schema and the parsing a deployment has
// already tuned do not change because the key moved. Everything else is a completion: a fixed system
// prompt, one user text, an optional JSON schema for the answer, and the token counts the provider
// reports, which is what the budgets are charged in.
//
// The adapters are Anthropic's Messages API (the official SDK), Google's Gemini Interactions API, a
// plain HTTP webhook the deployment runs itself, and any OpenAI-compatible chat-completions endpoint,
// which is what most self-hosted model servers speak. Which one runs, and with which key, is the
// operator's (AI_EGRESS_DEPLOYMENT_* and AI_EGRESS_TEAM_*); the model is the policy's.
package provider

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/otomo-live/otomo/services/ai_egress/internal/translate"
)

// Request is one completion.
type Request struct {
	Model           string
	System          string
	User            string
	MaxOutputTokens int
	// Schema, when set, asks for a JSON answer of this shape where the provider supports it.
	Schema map[string]any
}

// Usage is what one call cost. Estimated is true when the provider did not report counts and the
// service estimated them from the text (a quarter of the characters each way), which is how a budget
// is still charged for a webhook that reports nothing.
type Usage struct {
	InputTokens  int64
	OutputTokens int64
	Estimated    bool
}

// Total is input plus output.
func (u Usage) Total() int64 { return u.InputTokens + u.OutputTokens }

// Response is a completion's answer.
type Response struct {
	Text  string
	Usage Usage
}

// Client is one configured provider with one key.
type Client interface {
	// Kind is the provider kind: anthropic, gemini, http or openai.
	Kind() string
	Complete(ctx context.Context, req Request) (Response, error)
	// Translate runs chat's translation with the given model.
	Translate(ctx context.Context, model string, req translate.Request) (map[string]string, Usage, error)
}

// Config is one owner's provider settings.
type Config struct {
	Kind    string // none, anthropic, gemini, http, openai
	BaseURL string
	Key     string
	Timeout time.Duration
	// ResponseFormat is the openai adapter's answer format: json_schema (default), json_object or
	// none, for servers that support less.
	ResponseFormat string
}

// Kinds the service accepts.
var Kinds = []string{"none", "anthropic", "gemini", "http", "openai"}

// New builds a client; Kind "" or "none" is no client (nil, nil).
func New(cfg Config) (Client, error) {
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	httpClient := &http.Client{
		Timeout: cfg.Timeout,
		// A provider never redirects an API call; following one would send the key elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	switch cfg.Kind {
	case "", "none":
		return nil, nil
	case "anthropic", "gemini":
		if cfg.Key == "" {
			return nil, fmt.Errorf("the %s provider needs a key", cfg.Kind)
		}
	case "http":
		if cfg.BaseURL == "" {
			return nil, fmt.Errorf("the http provider needs a URL")
		}
	case "openai":
		if cfg.BaseURL == "" {
			return nil, fmt.Errorf("the openai provider needs a base URL (the hosted API's, or a self-hosted server's)")
		}
		switch cfg.ResponseFormat {
		case "", "json_schema", "json_object", "none":
		default:
			return nil, fmt.Errorf("the openai response format %q is not json_schema, json_object or none", cfg.ResponseFormat)
		}
		return &OpenAI{HTTP: httpClient, BaseURL: cfg.BaseURL, APIKey: cfg.Key, ResponseFormat: cfg.ResponseFormat}, nil
	default:
		return nil, fmt.Errorf("unknown provider %q (none, anthropic, gemini, http, openai)", cfg.Kind)
	}
	return &engineClient{cfg: cfg, http: httpClient, engines: map[string]translate.Engine{}}, nil
}

// engineClient adapts the translate package's engines (anthropic, gemini, http) and adds the
// completion call for each.
type engineClient struct {
	cfg  Config
	http *http.Client

	mu      sync.Mutex
	engines map[string]translate.Engine // by model
}

func (c *engineClient) Kind() string { return c.cfg.Kind }

func (c *engineClient) engine(model string) (translate.Engine, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.engines[model]; ok {
		return e, nil
	}
	e, err := translate.NewEngine(c.cfg.Kind, c.cfg.BaseURL, c.cfg.Key, model, "", "", c.cfg.Timeout)
	if err != nil {
		return nil, err
	}
	c.engines[model] = e
	return e, nil
}

func (c *engineClient) Translate(ctx context.Context, model string, req translate.Request) (map[string]string, Usage, error) {
	e, err := c.engine(model)
	if err != nil {
		return nil, Usage{}, &translate.Error{Outcome: translate.Permanent, Reason: err.Error()}
	}
	out, err := e.Translate(ctx, req)
	if err != nil {
		return nil, Usage{}, err
	}
	// The engines report no token counts; estimate from the prompt and the answer.
	in := translate.SystemInstruction(req.Languages, req.Instructions) + translate.UserText(req)
	answer := ""
	for _, t := range out {
		answer += t
	}
	return out, Estimate(in, answer), nil
}

func (c *engineClient) Complete(ctx context.Context, req Request) (Response, error) {
	switch c.cfg.Kind {
	case "anthropic":
		return anthropicComplete(ctx, c.cfg, c.http, req)
	case "gemini":
		return geminiComplete(ctx, c.cfg, c.http, req)
	default:
		return webhookComplete(ctx, c.cfg, c.http, req)
	}
}

// Estimate is the fallback token count: one token per four characters, at least one each way.
func Estimate(input, output string) Usage {
	in := int64(utf8.RuneCountInString(input)+3) / 4
	out := int64(utf8.RuneCountInString(output)+3) / 4
	return Usage{InputTokens: max(in, 1), OutputTokens: max(out, 1), Estimated: true}
}
