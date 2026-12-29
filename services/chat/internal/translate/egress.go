package translate

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Egress is translation through the AI egress service (design/45-ai-features.md), which holds the
// provider key, the daily cap, the allowed models and the kill switch: chat holds only the service
// key it presents (ai_chat.key). The engine is the service's choice, and so is the model.
//
// The request is the message, its context and chat.rules' languages and instructions; the answer is
// {"translations": {...}}. A refusal by policy (AI off, killed, the daily cap reached, a model not on
// the allowed list) is permanent for this message: retrying it would be refused again. Only a 503,
// which the service answers for a provider that is busy or failing, is worth the worker's one retry.
//
// This file is chat's own and is not one of the files shared with the egress service.
type Egress struct {
	HTTP *http.Client
	URL  string // the egress service's internal listener, e.g. http://ai-egress:8081
	Key  string // the ai_chat service key
}

func (e *Egress) Name() string { return "egress" }

func (e *Egress) Translate(ctx context.Context, req Request) (map[string]string, error) {
	type line struct {
		Author string `json:"author"`
		Text   string `json:"text"`
	}
	lines := make([]line, 0, len(req.Context))
	for _, l := range req.Context {
		lines = append(lines, line{l.Author, l.Text})
	}
	raw, err := json.Marshal(map[string]any{
		"languages": req.Languages, "instructions": req.Instructions, "author": req.Author,
		"text": req.Text, "context": lines, "max_output_tokens": req.MaxOutputTokens,
	})
	if err != nil {
		return nil, &Error{Outcome: Permanent, Reason: "cannot encode the request"}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(e.URL, "/")+"/internal/ai/v1/translate", bytes.NewReader(raw))
	if err != nil {
		return nil, &Error{Outcome: Permanent, Reason: "cannot build the request"}
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+e.Key)
	resp, err := e.HTTP.Do(httpReq)
	if err != nil {
		return nil, &Error{Outcome: Retryable, Reason: "transport: " + redact(err.Error(), e.Key)}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerBytes))
	if err != nil {
		return nil, &Error{Outcome: Retryable, Status: resp.StatusCode, Reason: "reading the answer failed"}
	}
	if resp.StatusCode != http.StatusOK {
		var body struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(data, &body)
		fail := &Error{Outcome: Permanent, Status: resp.StatusCode, Reason: "the AI egress service refused: " + body.Error.Code}
		if resp.StatusCode == http.StatusServiceUnavailable {
			fail.Outcome = Retryable
			if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
				fail.RetryAfter = time.Duration(secs) * time.Second
			}
		}
		return nil, fail
	}
	var answer struct {
		Translations json.RawMessage `json:"translations"`
	}
	if err := json.Unmarshal(data, &answer); err != nil || len(answer.Translations) == 0 {
		return nil, &Error{Outcome: Permanent, Status: resp.StatusCode, Reason: `the answer is not {"translations": {...}}`}
	}
	return ParseTexts(string(answer.Translations), req.Languages)
}
