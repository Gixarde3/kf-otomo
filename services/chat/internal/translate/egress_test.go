package translate_test

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/otomo-live/otomo/services/chat/internal/translate"
)

func TestEgressEngine(t *testing.T) {
	var got map[string]any
	var auth string
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&got)
		if r.URL.Path != "/internal/ai/v1/translate" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = w.Write([]byte(`{"translations":{"ja":"こんにちは"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"error":{"code":"ai_budget_exhausted","message":"x"}}`))
	}))
	defer srv.Close()
	e := &translate.Egress{HTTP: srv.Client(), URL: srv.URL, Key: "k-not-real"}
	req := translate.Request{Languages: []string{"ja"}, Author: "p1", Text: "hello", Context: []translate.Line{{Author: "p2", Text: "hi"}}}
	out, err := e.Translate(t.Context(), req)
	if err != nil || out["ja"] != "こんにちは" || auth != "Bearer k-not-real" || got["text"] != "hello" {
		t.Fatalf("Translate = %v, %v (auth %q, body %v)", out, err, auth, got)
	}
	// The daily cap, the kill switch, a policy refusal, a provider that refused: not worth a retry.
	for _, s := range []int{http.StatusTooManyRequests, http.StatusForbidden, http.StatusBadGateway} {
		status = s
		if _, err := e.Translate(t.Context(), req); err == nil || translate.IsRetryable(err) {
			t.Errorf("status %d: err = %v, want a permanent failure", s, err)
		}
	}
	// A provider that is busy is.
	status = http.StatusServiceUnavailable
	_, err = e.Translate(t.Context(), req)
	var te *translate.Error
	if !errors.As(err, &te) || !translate.IsRetryable(err) || te.RetryAfter != 3*time.Second {
		t.Fatalf("503: err = %v, want retryable after 3s", err)
	}
}
