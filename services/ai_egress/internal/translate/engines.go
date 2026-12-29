package translate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// maxAnswerBytes bounds what chat reads from an engine. A translation of one chat message is a
// few hundred bytes; anything near this is not one.
const maxAnswerBytes = 1 << 20

// statusError classifies an HTTP status the way every engine here does: 429 and 5xx may succeed
// on a second attempt, any other refusal will not.
func statusError(resp *http.Response) error {
	e := &Error{Outcome: Permanent, Status: resp.StatusCode, Reason: "the engine refused the request"}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		e.Outcome = Retryable
		e.Reason = "the engine is busy or failing"
	}
	if s := resp.Header.Get("Retry-After"); s != "" {
		if secs, err := strconv.Atoi(s); err == nil && secs > 0 {
			e.RetryAfter = time.Duration(secs) * time.Second
		}
	}
	return e
}

// Gemini is Google's Gemini through the Interactions API (POST {base}/v1beta/interactions,
// x-goog-api-key). The request asks for a JSON answer with the schema of the languages, and for
// the interaction not to be stored.
type Gemini struct {
	HTTP        *http.Client
	BaseURL     string // https://generativelanguage.googleapis.com unless overridden
	APIKey      string
	Model       string
	APIRevision string // the Api-Revision header, when set
	Thinking    string // generation_config.thinking_level, when set
}

func (g *Gemini) Name() string { return "gemini" }

func (g *Gemini) Translate(ctx context.Context, req Request) (map[string]string, error) {
	gen := map[string]any{}
	if req.MaxOutputTokens > 0 {
		gen["max_output_tokens"] = req.MaxOutputTokens
	}
	if g.Thinking != "" {
		gen["thinking_level"] = g.Thinking
	}
	body := map[string]any{
		"model":              g.Model,
		"system_instruction": SystemInstruction(req.Languages, req.Instructions),
		"input": []any{map[string]any{
			"type":    "user_input",
			"content": []any{map[string]any{"type": "text", "text": UserText(req)}},
		}},
		"store":             false,
		"generation_config": gen,
		"response_format": map[string]any{
			"type":      "text",
			"mime_type": "application/json",
			"schema":    ResponseSchema(req.Languages),
		},
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, &Error{Outcome: Permanent, Reason: "cannot encode the request"}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(g.BaseURL, "/")+"/v1beta/interactions", bytes.NewReader(raw))
	if err != nil {
		return nil, &Error{Outcome: Permanent, Reason: "cannot build the request"}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", g.APIKey)
	if g.APIRevision != "" {
		httpReq.Header.Set("Api-Revision", g.APIRevision)
	}
	resp, err := g.HTTP.Do(httpReq)
	if err != nil {
		return nil, &Error{Outcome: Retryable, Reason: "transport: " + redact(err.Error(), g.APIKey)}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswerBytes))
		return nil, statusError(resp)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return nil, &Error{Outcome: Retryable, Status: resp.StatusCode, Reason: "reading the answer failed"}
	}
	text, err := GeminiText(data)
	if err != nil {
		return nil, err
	}
	return ParseTexts(text, req.Languages)
}

// GeminiText extracts the text of the "model_output" step of an Interactions answer. A status of
// "incomplete" is the token limit, which a retry with the same limit will hit again.
func GeminiText(data []byte) (string, error) {
	var answer struct {
		Status string `json:"status"`
		Steps  []struct {
			Type    string `json:"type"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(data, &answer); err != nil {
		return "", &Error{Outcome: Permanent, Status: 200, Reason: "the answer is not the documented JSON"}
	}
	if strings.EqualFold(answer.Status, "incomplete") {
		return "", &Error{Outcome: Permanent, Status: 200, Reason: "the answer is incomplete (output token limit)"}
	}
	for _, step := range answer.Steps {
		if step.Type != "model_output" {
			continue
		}
		for _, part := range step.Content {
			if part.Type == "text" && part.Text != "" {
				return part.Text, nil
			}
		}
	}
	return "", &Error{Outcome: Permanent, Status: 200, Reason: "the answer has no model output"}
}

// Webhook is any translator a deployment runs itself: chat POSTs the request as JSON and reads
// {"translations": {"<lang>": "<text>", ...}} back. The prompt fields are included so a
// webhook in front of a language model can use them, and ignored by one that is not.
//
// Request body:
//
//	{"languages": ["en","ja"], "text": "...", "author": "p1",
//	 "context": [{"author": "p2", "text": "..."}],
//	 "instructions": "<the game's own text>", "system_instruction": "<the platform prompt>",
//	 "user_text": "<the per-message prompt>"}
type Webhook struct {
	HTTP  *http.Client
	URL   string
	Token string // sent as "Authorization: Bearer <token>" when set
}

func (w *Webhook) Name() string { return "http" }

func (w *Webhook) Translate(ctx context.Context, req Request) (map[string]string, error) {
	type line struct {
		Author string `json:"author"`
		Text   string `json:"text"`
	}
	ctxLines := make([]line, 0, len(req.Context))
	for _, l := range req.Context {
		ctxLines = append(ctxLines, line{l.Author, l.Text})
	}
	raw, err := json.Marshal(map[string]any{
		"languages":          req.Languages,
		"text":               req.Text,
		"author":             req.Author,
		"context":            ctxLines,
		"instructions":       req.Instructions,
		"system_instruction": SystemInstruction(req.Languages, req.Instructions),
		"user_text":          UserText(req),
	})
	if err != nil {
		return nil, &Error{Outcome: Permanent, Reason: "cannot encode the request"}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(raw))
	if err != nil {
		return nil, &Error{Outcome: Permanent, Reason: "cannot build the request"}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if w.Token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+w.Token)
	}
	resp, err := w.HTTP.Do(httpReq)
	if err != nil {
		return nil, &Error{Outcome: Retryable, Reason: "transport: " + redact(err.Error(), w.Token)}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswerBytes))
		return nil, statusError(resp)
	}
	var answer struct {
		Translations json.RawMessage `json:"translations"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return nil, &Error{Outcome: Retryable, Status: resp.StatusCode, Reason: "reading the answer failed"}
	}
	if err := json.Unmarshal(data, &answer); err != nil || len(answer.Translations) == 0 {
		return nil, &Error{Outcome: Permanent, Status: resp.StatusCode, Reason: `the answer is not {"translations": {...}}`}
	}
	return ParseTexts(string(answer.Translations), req.Languages)
}

// redact keeps a secret out of an error string that may be logged.
func redact(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[redacted]")
}

// NewEngine builds the engine a deployment names. "" and "none" are no engine (nil, nil).
func NewEngine(provider, baseURL, key, model, revision, thinking string, timeout time.Duration) (Engine, error) {
	client := &http.Client{Timeout: timeout}
	switch provider {
	case "", "none":
		return nil, nil
	case "gemini":
		if key == "" {
			return nil, fmt.Errorf("the gemini engine needs an API key")
		}
		if baseURL == "" {
			baseURL = "https://generativelanguage.googleapis.com"
		}
		if model == "" {
			return nil, fmt.Errorf("the gemini engine needs a model")
		}
		return &Gemini{HTTP: client, BaseURL: baseURL, APIKey: key, Model: model, APIRevision: revision, Thinking: thinking}, nil
	case "anthropic":
		if key == "" {
			return nil, fmt.Errorf("the anthropic engine needs an API key")
		}
		if model == "" {
			return nil, fmt.Errorf("the anthropic engine needs a model")
		}
		return &Anthropic{Client: newAnthropicClient(baseURL, key, client), Model: model}, nil
	case "http":
		if baseURL == "" {
			return nil, fmt.Errorf("the http engine needs a URL")
		}
		return &Webhook{HTTP: client, URL: baseURL, Token: key}, nil
	default:
		return nil, fmt.Errorf("unknown translation provider %q (none, gemini, anthropic, http)", provider)
	}
}
