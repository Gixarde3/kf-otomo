package provider_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/otomo-live/otomo/services/ai_egress/internal/provider"
	"github.com/otomo-live/otomo/services/ai_egress/internal/translate"
)

// fake serves one canned answer and keeps the last request.
func fake(t *testing.T, status int, answer any) (*httptest.Server, *http.Request, *map[string]any) {
	t.Helper()
	var last http.Request
	body := map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		last = *r
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(answer)
	}))
	t.Cleanup(srv.Close)
	return srv, &last, &body
}

func TestOpenAICompatibleComplete(t *testing.T) {
	srv, last, body := fake(t, 200, map[string]any{
		"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": `{"a":1}`}}},
		"usage":   map[string]any{"prompt_tokens": 12, "completion_tokens": 3},
	})
	c, err := provider.New(provider.Config{Kind: "openai", BaseURL: srv.URL, Key: "test-key-not-real"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Complete(t.Context(), provider.Request{Model: "m", System: "sys", User: "u", MaxOutputTokens: 50, Schema: map[string]any{"type": "object"}})
	if err != nil || resp.Text != `{"a":1}` || resp.Usage.InputTokens != 12 || resp.Usage.OutputTokens != 3 || resp.Usage.Estimated {
		t.Fatalf("Complete = %+v, %v", resp, err)
	}
	if last.URL.Path != "/v1/chat/completions" || last.Header.Get("Authorization") != "Bearer test-key-not-real" {
		t.Fatalf("request = %s %q", last.URL.Path, last.Header.Get("Authorization"))
	}
	rf, _ := (*body)["response_format"].(map[string]any)
	if (*body)["model"] != "m" || (*body)["max_tokens"].(float64) != 50 || rf["type"] != "json_schema" {
		t.Fatalf("body = %v", *body)
	}
}

func TestOpenAICompatibleWithoutKeyOrSchemaSupport(t *testing.T) {
	srv, last, body := fake(t, 200, map[string]any{
		"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"content": "{\"ja\":\"やあ\"}"}}},
	})
	c, _ := provider.New(provider.Config{Kind: "openai", BaseURL: srv.URL, ResponseFormat: "json_object"})
	texts, usage, err := c.Translate(t.Context(), "local", translate.Request{Languages: []string{"ja"}, Author: "p1", Text: "hi"})
	if err != nil || texts["ja"] != "やあ" || !usage.Estimated {
		t.Fatalf("Translate = %v %+v %v", texts, usage, err)
	}
	if last.Header.Get("Authorization") != "" {
		t.Fatal("a key was sent although none is configured")
	}
	if rf, _ := (*body)["response_format"].(map[string]any); rf["type"] != "json_object" {
		t.Fatalf("response_format = %v", (*body)["response_format"])
	}
}

func TestOpenAICompatibleFailures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		answer    any
		retryable bool
	}{
		{"rate limited", 429, map[string]any{}, true},
		{"server error", 503, map[string]any{}, true},
		{"bad request", 400, map[string]any{}, false},
		{"truncated", 200, map[string]any{"choices": []any{map[string]any{"finish_reason": "length", "message": map[string]any{"content": "{"}}}}, false},
		{"refusal", 200, map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"refusal": "no"}}}}, false},
		{"not a completion", 200, map[string]any{"hello": 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, _ := fake(t, tc.status, tc.answer)
			c, _ := provider.New(provider.Config{Kind: "openai", BaseURL: srv.URL})
			_, err := c.Complete(t.Context(), provider.Request{Model: "m", System: "s", User: "u"})
			if err == nil || translate.IsRetryable(err) != tc.retryable {
				t.Fatalf("err = %v, retryable %v; want retryable %v", err, translate.IsRetryable(err), tc.retryable)
			}
		})
	}
}

func TestWebhookComplete(t *testing.T) {
	srv, last, body := fake(t, 200, map[string]any{"text": "draft", "usage": map[string]any{"input_tokens": 7, "output_tokens": 2}})
	c, _ := provider.New(provider.Config{Kind: "http", BaseURL: srv.URL, Key: "tok-not-real"})
	resp, err := c.Complete(t.Context(), provider.Request{Model: "m", System: "s", User: "u"})
	if err != nil || resp.Text != "draft" || resp.Usage.InputTokens != 7 {
		t.Fatalf("Complete = %+v, %v", resp, err)
	}
	if (*body)["task"] != "complete" || last.Header.Get("Authorization") != "Bearer tok-not-real" {
		t.Fatalf("request = %v %q", *body, last.Header.Get("Authorization"))
	}
}

// The http provider's translation is chat's webhook engine, unchanged.
func TestWebhookTranslateIsChatsEngine(t *testing.T) {
	srv, _, body := fake(t, 200, map[string]any{"translations": map[string]string{"de": "hallo"}})
	c, _ := provider.New(provider.Config{Kind: "http", BaseURL: srv.URL})
	texts, usage, err := c.Translate(t.Context(), "", translate.Request{Languages: []string{"de"}, Author: "p1", Text: "hello"})
	if err != nil || texts["de"] != "hallo" || !usage.Estimated || usage.InputTokens < 1 {
		t.Fatalf("Translate = %v %+v %v", texts, usage, err)
	}
	if _, ok := (*body)["system_instruction"]; !ok {
		t.Fatalf("the webhook did not get chat's request shape: %v", *body)
	}
}

func TestGeminiComplete(t *testing.T) {
	srv, last, body := fake(t, 200, map[string]any{
		"status": "completed",
		"steps":  []any{map[string]any{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "ok"}}}},
	})
	c, _ := provider.New(provider.Config{Kind: "gemini", BaseURL: srv.URL, Key: "g-not-real"})
	resp, err := c.Complete(t.Context(), provider.Request{Model: "gm", System: "s", User: "u"})
	if err != nil || resp.Text != "ok" || !resp.Usage.Estimated {
		t.Fatalf("Complete = %+v, %v", resp, err)
	}
	if last.URL.Path != "/v1beta/interactions" || last.Header.Get("x-goog-api-key") != "g-not-real" || (*body)["store"] != false {
		t.Fatalf("request = %s %v %v", last.URL.Path, last.Header, *body)
	}
}

func TestAnthropicComplete(t *testing.T) {
	srv, last, body := fake(t, 200, map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "am",
		"content":     []any{map[string]any{"type": "text", "text": "answer"}},
		"stop_reason": "end_turn",
		"usage":       map[string]any{"input_tokens": 20, "output_tokens": 4},
	})
	c, _ := provider.New(provider.Config{Kind: "anthropic", BaseURL: srv.URL, Key: "a-not-real"})
	resp, err := c.Complete(t.Context(), provider.Request{Model: "am", System: "s", User: "u"})
	if err != nil || resp.Text != "answer" || resp.Usage.InputTokens != 20 || resp.Usage.OutputTokens != 4 {
		t.Fatalf("Complete = %+v, %v", resp, err)
	}
	if !strings.HasSuffix(last.URL.Path, "/v1/messages") || !strings.Contains(last.Header.Get("Authorization")+last.Header.Get("X-Api-Key"), "a-not-real") || (*body)["model"] != "am" {
		t.Fatalf("request = %s %v %v", last.URL.Path, last.Header, *body)
	}
}

func TestNewRefusesIncompleteConfigs(t *testing.T) {
	for _, cfg := range []provider.Config{
		{Kind: "anthropic"}, {Kind: "gemini"}, {Kind: "http"}, {Kind: "openai"},
		{Kind: "openai", BaseURL: "http://x", ResponseFormat: "yaml"}, {Kind: "mystery"},
	} {
		if _, err := provider.New(cfg); err == nil {
			t.Errorf("New(%+v) accepted", cfg)
		}
	}
	if c, err := provider.New(provider.Config{Kind: "none"}); c != nil || err != nil {
		t.Errorf("none = %v, %v", c, err)
	}
}
