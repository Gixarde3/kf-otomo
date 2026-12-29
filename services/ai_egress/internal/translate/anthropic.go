package translate

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// Anthropic is Claude through the Messages API, by way of the official Go SDK.
//
// The request asks for structured output (output_config.format, a JSON schema whose properties
// are exactly the target languages), low effort (chat translation is short and latency is what a
// player feels), and the server-side refusal fallback. It sends no temperature, top_p or top_k,
// no thinking block, no prefill and no forced tool choice: the models this engine is meant for
// answer a 400 to the first three.
//
// The SDK's own retries are off (see newAnthropicClient): the worker's policy — one attempt
// bounded by the translation timeout, one retry on a 429, a 5xx or a transport error, honouring
// Retry-After — is the only one, so a failing engine costs what the operator configured and not
// a multiple of it.
type Anthropic struct {
	Client anthropic.Client
	Model  string
}

// MinMaxTokens is the least max_tokens this engine sends, whatever CHAT_TRANSLATION_MAX_OUTPUT_TOKENS
// says.
const MinMaxTokens = 4096

func (a *Anthropic) Name() string { return "anthropic" }

// newAnthropicClient builds the SDK client. baseURL "" is the API's own; a test points it at a
// stub.
func newAnthropicClient(baseURL, key string, httpClient *http.Client) anthropic.Client {
	opts := []option.RequestOption{
		option.WithAPIKey(key),
		option.WithMaxRetries(0),
		option.WithHTTPClient(httpClient),
	}
	if baseURL != "" {
		opts = append(opts, option.WithBaseURL(baseURL))
	}
	return anthropic.NewClient(opts...)
}

func (a *Anthropic) Translate(ctx context.Context, req Request) (map[string]string, error) {
	// Thinking tokens count toward max_tokens on this model even at low effort, so a bound sized
	// for the visible JSON alone can end the answer as max_tokens before it is written. The
	// engine never works with less than MinMaxTokens.
	maxTokens := max(int64(req.MaxOutputTokens), MinMaxTokens)
	params := anthropic.BetaMessageNewParams{
		Model:     anthropic.Model(a.Model),
		MaxTokens: maxTokens,
		// The stable part of the prompt comes first and alone in System, so it is the cacheable
		// prefix; the per-message text is the one user turn. The top-level cache_control lets the
		// API place the breakpoint; it only takes effect once the prefix is long enough.
		System: []anthropic.BetaTextBlockParam{{Text: SystemInstruction(req.Languages, req.Instructions)}},
		Messages: []anthropic.BetaMessageParam{
			anthropic.NewBetaUserMessage(anthropic.NewBetaTextBlock(UserText(req))),
		},
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(),
		OutputConfig: anthropic.BetaOutputConfigParam{
			Effort: anthropic.BetaOutputConfigEffortLow,
			Format: anthropic.BetaJSONOutputFormatParam{Schema: AnthropicSchema(req.Languages)},
		},
		Fallbacks: anthropic.BetaFallbacksParamOfDefault(),
		Betas:     []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01},
	}
	msg, err := a.Client.Beta.Messages.New(ctx, params)
	if err != nil {
		return nil, a.classify(err)
	}
	// stop_reason first: a refusal or a truncated answer carries no usable JSON, and a retry
	// with the same limit would end the same way.
	switch msg.StopReason {
	case anthropic.BetaStopReasonRefusal:
		return nil, &Error{Outcome: Permanent, Status: 200, Reason: "the model declined to translate this message"}
	case anthropic.BetaStopReasonMaxTokens:
		return nil, &Error{Outcome: Permanent, Status: 200, Reason: "the answer is incomplete (output token limit)"}
	case anthropic.BetaStopReasonEndTurn, anthropic.BetaStopReasonStopSequence, "":
	default:
		return nil, &Error{Outcome: Permanent, Status: 200, Reason: "the answer stopped for an unexpected reason: " + string(msg.StopReason)}
	}
	for _, block := range msg.Content {
		if tb, ok := block.AsAny().(anthropic.BetaTextBlock); ok && strings.TrimSpace(tb.Text) != "" {
			return ParseTexts(tb.Text, req.Languages)
		}
	}
	return nil, &Error{Outcome: Permanent, Status: 200, Reason: "the answer has no text"}
}

// AnthropicSchema is the answer's JSON schema for structured output: an object whose properties
// are exactly the target languages, all required, nothing else allowed.
func AnthropicSchema(languages []string) map[string]any {
	schema := ResponseSchema(languages)
	schema["additionalProperties"] = false
	return schema
}

// classify maps an SDK error onto the worker's contract by status: 429 and 5xx (529 included)
// may succeed on a second attempt, any other refusal will not, and anything that is not an API
// error is the transport's and is tried again.
func (a *Anthropic) classify(err error) error {
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		e := &Error{Outcome: Permanent, Status: apiErr.StatusCode, Reason: "the engine refused the request"}
		if apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode >= 500 {
			e.Outcome = Retryable
			e.Reason = "the engine is busy or failing"
		}
		if apiErr.Response != nil {
			if s := apiErr.Response.Header.Get("Retry-After"); s != "" {
				if secs, perr := strconv.Atoi(s); perr == nil && secs > 0 {
					e.RetryAfter = time.Duration(secs) * time.Second
				}
			}
		}
		return e
	}
	return &Error{Outcome: Retryable, Reason: "transport: " + err.Error()}
}
