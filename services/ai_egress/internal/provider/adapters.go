package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/otomo-live/otomo/services/ai_egress/internal/translate"
)

// maxAnswerBytes bounds what the service reads from a provider.
const maxAnswerBytes = 1 << 20

// statusError classifies an HTTP refusal the way the translate engines do: 429 and 5xx may succeed
// on a second attempt, anything else will not.
func statusError(resp *http.Response) error {
	e := &translate.Error{Outcome: translate.Permanent, Status: resp.StatusCode, Reason: "the provider refused the request"}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		e.Outcome = translate.Retryable
		e.Reason = "the provider is busy or failing"
	}
	if s := resp.Header.Get("Retry-After"); s != "" {
		if secs, err := strconv.Atoi(s); err == nil && secs > 0 {
			e.RetryAfter = time.Duration(secs) * time.Second
		}
	}
	return e
}

// redact keeps a secret out of an error string that may be logged.
func redact(s, secret string) string {
	if secret == "" {
		return s
	}
	return strings.ReplaceAll(s, secret, "[redacted]")
}

// postJSON sends body and returns the answer's bytes, classifying failures.
func postJSON(ctx context.Context, client *http.Client, url string, headers map[string]string, secret string, body any) ([]byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, &translate.Error{Outcome: translate.Permanent, Reason: "cannot encode the request"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, &translate.Error{Outcome: translate.Permanent, Reason: "cannot build the request"}
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, &translate.Error{Outcome: translate.Retryable, Reason: "transport: " + redact(err.Error(), secret)}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxAnswerBytes))
		return nil, statusError(resp)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return nil, &translate.Error{Outcome: translate.Retryable, Status: resp.StatusCode, Reason: "reading the answer failed"}
	}
	return data, nil
}

// --- Anthropic -------------------------------------------------------------------------------

func anthropicComplete(ctx context.Context, cfg Config, httpClient *http.Client, req Request) (Response, error) {
	opts := []option.RequestOption{option.WithAPIKey(cfg.Key), option.WithMaxRetries(0), option.WithHTTPClient(httpClient)}
	if cfg.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}
	client := anthropic.NewClient(opts...)
	maxTokens := int64(req.MaxOutputTokens)
	if maxTokens <= 0 {
		maxTokens = 4096
	}
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(req.Model),
		MaxTokens: maxTokens,
		System:    []anthropic.BetaTextBlockParam{{Text: req.System}},
		Messages: []anthropic.BetaMessageParam{
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(req.User)),
		},
	}
	if req.Schema != nil {
		schema := map[string]any{}
		for k, v := range req.Schema {
			schema[k] = v
		}
		params.OutputConfig = anthropic.BetaOutputConfigParam{Format: anthropic.BetaJSONOutputFormatParam{Schema: schema}}
	}
	msg, err := client.Beta.Messages.New(ctx, params)
	if err != nil {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) {
			e := &translate.Error{Outcome: translate.Permanent, Status: apiErr.StatusCode, Reason: "the provider refused the request"}
			if apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode >= 500 {
				e.Outcome = translate.Retryable
				e.Reason = "the provider is busy or failing"
			}
			return Response{}, e
		}
		return Response{}, &translate.Error{Outcome: translate.Retryable, Reason: "transport: " + redact(err.Error(), cfg.Key)}
	}
	switch msg.StopReason {
	case anthropic.BetaStopReasonRefusal:
		return Response{}, &translate.Error{Outcome: translate.Permanent, Status: 200, Reason: "the model declined the request"}
	case anthropic.BetaStopReasonMaxTokens:
		return Response{}, &translate.Error{Outcome: translate.Permanent, Status: 200, Reason: "the answer is incomplete (output token limit)"}
	}
	var text strings.Builder
	for _, block := range msg.Content {
		if tb, ok := block.AsAny().(anthropic.BetaTextBlock); ok {
			text.WriteString(tb.Text)
		}
	}
	if strings.TrimSpace(text.String()) == "" {
		return Response{}, &translate.Error{Outcome: translate.Permanent, Status: 200, Reason: "the answer has no text"}
	}
	return Response{Text: text.String(), Usage: Usage{InputTokens: msg.Usage.InputTokens, OutputTokens: msg.Usage.OutputTokens}}, nil
}

// --- Gemini ----------------------------------------------------------------------------------

func geminiComplete(ctx context.Context, cfg Config, httpClient *http.Client, req Request) (Response, error) {
	base := cfg.BaseURL
	if base == "" {
		base = "https://generativelanguage.googleapis.com"
	}
	gen := map[string]any{}
	if req.MaxOutputTokens > 0 {
		gen["max_output_tokens"] = req.MaxOutputTokens
	}
	body := map[string]any{
		"model":              req.Model,
		"system_instruction": req.System,
		"input": []any{map[string]any{
			"type":    "user_input",
			"content": []any{map[string]any{"type": "text", "text": req.User}},
		}},
		"store":             false,
		"generation_config": gen,
	}
	if req.Schema != nil {
		body["response_format"] = map[string]any{"type": "text", "mime_type": "application/json", "schema": req.Schema}
	}
	data, err := postJSON(ctx, httpClient, strings.TrimRight(base, "/")+"/v1beta/interactions",
		map[string]string{"x-goog-api-key": cfg.Key}, cfg.Key, body)
	if err != nil {
		return Response{}, err
	}
	text, err := translate.GeminiText(data)
	if err != nil {
		return Response{}, err
	}
	var usage struct {
		Usage struct {
			Input  int64 `json:"total_input_tokens"`
			Output int64 `json:"total_output_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(data, &usage)
	if usage.Usage.Input > 0 || usage.Usage.Output > 0 {
		return Response{Text: text, Usage: Usage{InputTokens: usage.Usage.Input, OutputTokens: usage.Usage.Output}}, nil
	}
	return Response{Text: text, Usage: Estimate(req.System+req.User, text)}, nil
}

// --- webhook ---------------------------------------------------------------------------------

// webhookComplete posts a completion to the deployment's own endpoint, the same URL the translation
// webhook uses, told apart by "task":
//
//	{"task": "complete", "model": "...", "system": "...", "user": "...", "max_output_tokens": 0,
//	 "schema": {...}}
//
// and reads {"text": "...", "usage": {"input_tokens": 0, "output_tokens": 0}} back; usage is
// optional and estimated when absent.
func webhookComplete(ctx context.Context, cfg Config, httpClient *http.Client, req Request) (Response, error) {
	headers := map[string]string{}
	if cfg.Key != "" {
		headers["Authorization"] = "Bearer " + cfg.Key
	}
	data, err := postJSON(ctx, httpClient, cfg.BaseURL, headers, cfg.Key, map[string]any{
		"task": "complete", "model": req.Model, "system": req.System, "user": req.User,
		"max_output_tokens": req.MaxOutputTokens, "schema": req.Schema,
	})
	if err != nil {
		return Response{}, err
	}
	var answer struct {
		Text  string `json:"text"`
		Usage *struct {
			Input  int64 `json:"input_tokens"`
			Output int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &answer); err != nil || strings.TrimSpace(answer.Text) == "" {
		return Response{}, &translate.Error{Outcome: translate.Permanent, Status: 200, Reason: `the answer is not {"text": "..."}`}
	}
	if answer.Usage != nil && (answer.Usage.Input > 0 || answer.Usage.Output > 0) {
		return Response{Text: answer.Text, Usage: Usage{InputTokens: answer.Usage.Input, OutputTokens: answer.Usage.Output}}, nil
	}
	return Response{Text: answer.Text, Usage: Estimate(req.System+req.User, answer.Text)}, nil
}

// --- OpenAI-compatible -----------------------------------------------------------------------

// OpenAI is any endpoint that speaks the chat-completions API (POST {base}/v1/chat/completions):
// the hosted API, or a self-hosted model server, which is how a deployment keeps every call on its
// own hardware. The key is sent as a bearer token when one is configured; a local server often needs
// none.
type OpenAI struct {
	HTTP    *http.Client
	BaseURL string
	APIKey  string
	// ResponseFormat: json_schema (default), json_object or none.
	ResponseFormat string
}

func (o *OpenAI) Kind() string { return "openai" }

func (o *OpenAI) Complete(ctx context.Context, req Request) (Response, error) {
	body := map[string]any{
		"model": req.Model,
		"messages": []any{
			map[string]any{"role": "system", "content": req.System},
			map[string]any{"role": "user", "content": req.User},
		},
	}
	if req.MaxOutputTokens > 0 {
		body["max_tokens"] = req.MaxOutputTokens
	}
	if req.Schema != nil {
		switch o.ResponseFormat {
		case "", "json_schema":
			body["response_format"] = map[string]any{
				"type":        "json_schema",
				"json_schema": map[string]any{"name": "answer", "schema": req.Schema, "strict": true},
			}
		case "json_object":
			body["response_format"] = map[string]any{"type": "json_object"}
		}
	}
	headers := map[string]string{}
	if o.APIKey != "" {
		headers["Authorization"] = "Bearer " + o.APIKey
	}
	data, err := postJSON(ctx, o.HTTP, strings.TrimRight(o.BaseURL, "/")+"/v1/chat/completions", headers, o.APIKey, body)
	if err != nil {
		return Response{}, err
	}
	var answer struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content *string `json:"content"`
				Refusal *string `json:"refusal"`
			} `json:"message"`
		} `json:"choices"`
		Usage *struct {
			Prompt     int64 `json:"prompt_tokens"`
			Completion int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(data, &answer); err != nil || len(answer.Choices) == 0 {
		return Response{}, &translate.Error{Outcome: translate.Permanent, Status: 200, Reason: "the answer is not a chat completion"}
	}
	choice := answer.Choices[0]
	if choice.Message.Refusal != nil && *choice.Message.Refusal != "" {
		return Response{}, &translate.Error{Outcome: translate.Permanent, Status: 200, Reason: "the model declined the request"}
	}
	if choice.FinishReason == "length" {
		return Response{}, &translate.Error{Outcome: translate.Permanent, Status: 200, Reason: "the answer is incomplete (output token limit)"}
	}
	if choice.Message.Content == nil || strings.TrimSpace(*choice.Message.Content) == "" {
		return Response{}, &translate.Error{Outcome: translate.Permanent, Status: 200, Reason: "the answer has no text"}
	}
	text := *choice.Message.Content
	if answer.Usage != nil && (answer.Usage.Prompt > 0 || answer.Usage.Completion > 0) {
		return Response{Text: text, Usage: Usage{InputTokens: answer.Usage.Prompt, OutputTokens: answer.Usage.Completion}}, nil
	}
	return Response{Text: text, Usage: Estimate(req.System+req.User, text)}, nil
}

// Translate is chat's translation over chat completions: chat's own prompt and answer schema, and
// chat's own parsing of the answer.
func (o *OpenAI) Translate(ctx context.Context, model string, req translate.Request) (map[string]string, Usage, error) {
	resp, err := o.Complete(ctx, Request{
		Model:           model,
		System:          translate.SystemInstruction(req.Languages, req.Instructions),
		User:            translate.UserText(req),
		MaxOutputTokens: req.MaxOutputTokens,
		Schema:          translate.AnthropicSchema(req.Languages),
	})
	if err != nil {
		return nil, Usage{}, err
	}
	texts, err := translate.ParseTexts(resp.Text, req.Languages)
	if err != nil {
		return nil, resp.Usage, err
	}
	return texts, resp.Usage, nil
}
