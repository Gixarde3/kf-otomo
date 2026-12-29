package translate_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/ai_egress/internal/translate"
)

// claudeAnswer is a Messages API reply with one text block and the given stop_reason.
func claudeAnswer(stop, text string) string {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-sonnet-5-5",
		"stop_reason": stop, "stop_sequence": nil,
		"content": []any{map[string]any{"type": "text", "text": text}},
		"usage":   map[string]any{"input_tokens": 10, "output_tokens": 5},
	})
	return string(b)
}

func newClaude(t *testing.T, h http.HandlerFunc) translate.Engine {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	engine, err := translate.NewEngine("anthropic", srv.URL, "sk-test", "claude-sonnet-5-5", "", "", 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return engine
}

func TestAnthropicRequestAndAnswer(t *testing.T) {
	var seen map[string]any
	var header http.Header
	var path string
	engine := newClaude(t, func(w http.ResponseWriter, r *http.Request) {
		header, path = r.Header.Clone(), r.URL.Path
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &seen)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, claudeAnswer("end_turn", `{"en":"hello","ja":"こんにちは"}`))
	})
	got, err := engine.Translate(context.Background(), translate.Request{
		Languages: []string{"en", "ja"}, Text: "olá", Author: "p1", Instructions: "Keep Fire unchanged.", MaxOutputTokens: 256,
	})
	if err != nil {
		t.Fatalf("Translate: %v", err)
	}
	if got["en"] != "hello" || got["ja"] != "こんにちは" {
		t.Errorf("got %v", got)
	}
	if path != "/v1/messages" {
		t.Errorf("path %s", path)
	}
	// Exactly one credential header carries the key: the SDK's own, and no extra.
	carriers := 0
	for _, name := range []string{"Authorization", "X-Api-Key"} {
		for _, v := range header.Values(name) {
			if strings.Contains(v, "sk-test") {
				carriers++
			}
		}
	}
	if carriers != 1 {
		t.Errorf("%d headers carry the key: %v", carriers, header)
	}
	if !strings.Contains(header.Get("anthropic-beta"), "server-side-fallback-2026-07-01") {
		t.Errorf("anthropic-beta %q", header.Get("anthropic-beta"))
	}
	if seen["model"] != "claude-sonnet-5-5" || seen["max_tokens"].(float64) != translate.MinMaxTokens {
		t.Errorf("model/max_tokens in %v", seen)
	}
	for _, k := range []string{"temperature", "top_p", "top_k", "thinking", "tool_choice"} {
		if _, ok := seen[k]; ok {
			t.Errorf("the request carries %s", k)
		}
	}
	if seen["fallbacks"] != "default" {
		t.Errorf("fallbacks %v", seen["fallbacks"])
	}
	cfg, _ := seen["output_config"].(map[string]any)
	if cfg["effort"] != "low" {
		t.Errorf("effort %v", cfg["effort"])
	}
	format, _ := cfg["format"].(map[string]any)
	schema, _ := format["schema"].(map[string]any)
	props, _ := schema["properties"].(map[string]any)
	if format["type"] != "json_schema" || len(props) != 2 || props["en"] == nil || props["ja"] == nil || schema["additionalProperties"] != false {
		t.Errorf("format %v", format)
	}
	if req, _ := schema["required"].([]any); len(req) != 2 {
		t.Errorf("required %v", schema["required"])
	}
	system, _ := json.Marshal(seen["system"])
	if !strings.Contains(string(system), "Keep Fire unchanged.") {
		t.Errorf("system %s", system)
	}
	if seen["cache_control"] == nil {
		t.Errorf("no top-level cache_control")
	}
	msgs, _ := seen["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" {
		t.Errorf("messages %v", seen["messages"])
	}
}

func TestAnthropicRaisesAFloorMaxTokensButKeepsALargerOne(t *testing.T) {
	for _, c := range []struct {
		want  float64
		asked int
	}{{4096, 0}, {4096, 1024}, {8000, 8000}} {
		want, asked := c.want, c.asked
		var seen map[string]any
		engine := newClaude(t, func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &seen)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, claudeAnswer("end_turn", `{"en":"x"}`))
		})
		if _, err := engine.Translate(context.Background(), translate.Request{Languages: []string{"en"}, Text: "x", MaxOutputTokens: asked}); err != nil {
			t.Fatal(err)
		}
		if seen["max_tokens"].(float64) != want {
			t.Errorf("asked %d: max_tokens %v, want %v", asked, seen["max_tokens"], want)
		}
	}
}

func TestAnthropicStopReasons(t *testing.T) {
	for _, tc := range []struct{ stop, text string }{
		{"refusal", ""},
		{"max_tokens", `{"en":"hel`},
		{"end_turn", `{"en":"hel`}, // malformed JSON
		{"end_turn", `{"ja":"x"}`}, // no usable language
	} {
		engine := newClaude(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, claudeAnswer(tc.stop, tc.text))
		})
		got, err := engine.Translate(context.Background(), translate.Request{Languages: []string{"en"}, Text: "x"})
		if err == nil || got != nil {
			t.Errorf("%s %q: got %v, %v", tc.stop, tc.text, got, err)
			continue
		}
		if translate.IsRetryable(err) {
			t.Errorf("%s %q: retryable", tc.stop, tc.text)
		}
	}
}

func TestAnthropicStatusClassification(t *testing.T) {
	for status, retryable := range map[int]bool{429: true, 500: true, 529: true, 400: false, 401: false, 404: false} {
		engine := newClaude(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"no"}}`)
		})
		_, err := engine.Translate(context.Background(), translate.Request{Languages: []string{"en"}, Text: "x"})
		if err == nil || translate.IsRetryable(err) != retryable {
			t.Errorf("status %d: err %v, retryable %v", status, err, translate.IsRetryable(err))
		}
		var e *translate.Error
		if asErr(err, &e) {
			if e.Status != status {
				t.Errorf("status %d reported as %d", status, e.Status)
			}
			if status == 429 && e.RetryAfter != 2*time.Second {
				t.Errorf("Retry-After %v", e.RetryAfter)
			}
		} else {
			t.Errorf("status %d: not a translate.Error: %v", status, err)
		}
	}
}

// The SDK's own retries are off: a 500 is one request, the worker decides about the second.
func TestAnthropicMakesOneRequestPerAttempt(t *testing.T) {
	calls := 0
	engine := newClaude(t, func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	})
	_, _ = engine.Translate(context.Background(), translate.Request{Languages: []string{"en"}, Text: "x"})
	if calls != 1 {
		t.Errorf("%d requests for one attempt", calls)
	}
}

func TestAnthropicTransportErrorIsRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close()
	engine, _ := translate.NewEngine("anthropic", url, "sk-test", "claude-sonnet-5-5", "", "", time.Second)
	_, err := engine.Translate(context.Background(), translate.Request{Languages: []string{"en"}, Text: "x"})
	if err == nil || !translate.IsRetryable(err) {
		t.Errorf("err %v", err)
	}
}

func TestAnthropicNeedsKeyAndModel(t *testing.T) {
	if _, err := translate.NewEngine("anthropic", "", "", "m", "", "", time.Second); err == nil {
		t.Error("no key accepted")
	}
	if _, err := translate.NewEngine("anthropic", "", "k", "", "", "", time.Second); err == nil {
		t.Error("no model accepted")
	}
}

func asErr(err error, target **translate.Error) bool { return errors.As(err, target) }
