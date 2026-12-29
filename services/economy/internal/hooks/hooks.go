// Package hooks calls a studio's own HTTPS service at named points of the economy and applies its
// answer (design/44 §3).
//
// A hook is a binding in the economy.hooks namespace: a name, a point, an HTTPS URL, the name of a
// secret, a timeout and what to do when the call fails. At its point the economy sends a signed,
// time-limited request describing what is about to happen (a grant, a purchase, a spend, a match
// result being paid) and the studio answers allow, deny or modify. The answer never reaches the
// ledger directly:
//
//   - deny refuses the operation with code hook_denied before any row is written;
//   - modify may only lower what the operation pays (each amount between 0 and what the rules
//     said), never add a currency, an item or a reward line, and the lowered operation still goes
//     through every ledger guard: idempotency, reward ceilings, trust budgets, copy limits. A hook
//     can make a payout smaller; it cannot make one bigger or skip a cap;
//   - an error, a timeout, a malformed or out-of-bounds answer is resolved by the binding's
//     on_error: "allow" (fail open: proceed as if the hook had allowed) or "block" (fail closed:
//     refuse with hook_unavailable).
//
// A decision is recorded per (hook, point, player, idempotency key). A retry of the same operation
// reuses the recorded decision instead of calling the studio again, so a retried grant cannot get a
// second, different answer, and replay (design/44 §5) has the decision the live call got.
//
// Every run is audited (Run): the hook, the point, the player, the key, a SHA-256 of the request
// body (never the body itself), the decision, what was applied, the latency and the error. A hook
// can be switched off without a release (Switches): a switched-off hook is not called and the
// operation proceeds as if it had allowed.
package hooks

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"uuid"
)

// Point is a named place in the economy where hooks run.
type Point string

// The hook points. Each is called before the operation's transaction begins, so no database lock
// is held while a studio's service answers.
const (
	// BeforeGrant: a reward class is about to be paid (POST /internal/economy/grants, /loot, a
	// staff grant). Modify may lower the class's amounts.
	BeforeGrant Point = "before_grant"
	// BeforePurchase: a shop offer is about to be bought. Allow or deny only.
	BeforePurchase Point = "before_purchase"
	// BeforeSpend: a gacha roll is about to spend its cost. Allow or deny only.
	BeforeSpend Point = "before_spend"
	// AfterMatchResult: a dedicated match's result has been reported and is about to be paid,
	// one call per player. Modify may lower each line's count.
	AfterMatchResult Point = "after_match_result"
)

// Points lists every point, in the order documents and errors name them.
func Points() []Point {
	return []Point{BeforeGrant, BeforePurchase, BeforeSpend, AfterMatchResult}
}

// Modifies reports whether a point accepts a modify decision.
func (p Point) Modifies() bool { return p == BeforeGrant || p == AfterMatchResult }

// Decisions a studio may answer, and what the economy applied.
const (
	Allow  = "allow"
	Deny   = "deny"
	Modify = "modify"
)

// What a binding does when its call fails.
const (
	FailOpen   = "allow"
	FailClosed = "block"
)

// Run statuses, as audited.
const (
	StatusOK       = "ok"       // the studio answered a valid decision
	StatusReused   = "reused"   // a recorded decision for the same key was applied; no call
	StatusError    = "error"    // transport error, non-2xx, malformed or out-of-bounds answer
	StatusTimeout  = "timeout"  // the binding's timeout passed
	StatusDisabled = "disabled" // the kill switch is on; not called
	StatusNoSecret = "no_secret"
)

// Errors an operation is refused with. The API maps both to 409 with the code as the error code.
var (
	ErrDenied      = errors.New("hook_denied")
	ErrUnavailable = errors.New("hook_unavailable")
)

// Binding is one validated hook from the economy.hooks namespace.
type Binding struct {
	Name    string
	Point   Point
	URL     string
	Secret  string
	Timeout time.Duration
	OnError string
	// Match narrows the binding to some subjects: reward classes for before_grant and
	// after_match_result, offer ids (or "store:<product id>" for a store product) for
	// before_purchase, pool ids for before_spend. Empty matches
	// every subject.
	Match []string
}

// Applies reports whether the binding runs for a subject name.
func (b Binding) Applies(subject string) bool {
	if len(b.Match) == 0 {
		return true
	}
	for _, m := range b.Match {
		if m == subject {
			return true
		}
	}
	return false
}

// Amount is one currency or item amount in a request or a modify answer.
type Amount struct {
	Currency string `json:"currency,omitempty"`
	Item     string `json:"item,omitempty"`
	Amount   int64  `json:"amount"`
}

// Line is one reward line of a match result.
type Line struct {
	Class string `json:"class"`
	Count int64  `json:"count"`
}

// Subject is what the operation is about. Only the members of its point are set.
type Subject struct {
	Class  string   `json:"class,omitempty"`
	Grants []Amount `json:"grants,omitempty"`
	Offer  string   `json:"offer,omitempty"`
	// Store is the app store or web payment driver of a store product's purchase (design/47),
	// whose Offer is "store:<product id>"; empty for a shop offer.
	Store    string   `json:"store,omitempty"`
	Pool     string   `json:"pool,omitempty"`
	Quantity int64    `json:"quantity,omitempty"`
	Cost     []Amount `json:"cost,omitempty"`
	MatchID  string   `json:"match_id,omitempty"`
	Lines    []Line   `json:"lines,omitempty"`
}

// Name is the subject's name a binding's match list is compared with.
func (s Subject) Name(p Point) string {
	switch p {
	case BeforePurchase:
		return s.Offer
	case BeforeSpend:
		return s.Pool
	default:
		return s.Class
	}
}

// Call is one operation reaching a hook point.
type Call struct {
	Point    Point
	PlayerID uuid.UUID
	Key      string
	Release  string
	Subject  Subject
}

// Request is the JSON body a studio receives.
type Request struct {
	Hook           string    `json:"hook"`
	Point          Point     `json:"point"`
	RunID          string    `json:"run_id"`
	SentAt         time.Time `json:"sent_at"`
	PlayerID       string    `json:"player_id"`
	IdempotencyKey string    `json:"idempotency_key"`
	Release        string    `json:"release,omitempty"`
	Subject        Subject   `json:"subject"`
}

// Response is the JSON body a studio answers.
type Response struct {
	Decision string   `json:"decision"`
	Reason   string   `json:"reason,omitempty"`
	Grants   []Amount `json:"grants,omitempty"`
	Lines    []Line   `json:"lines,omitempty"`
}

// Outcome is what the economy applies after every binding at a point has run.
type Outcome struct {
	// Decision is allow, deny or modify.
	Decision string
	// Reason is the denying or modifying hook's reason, for the refusal message.
	Reason string
	// Hook names the hook that denied or modified, "" for allow.
	Hook string
	// Unavailable is true when the deny came from a fail-closed error rather than a studio's deny.
	Unavailable bool
	// Grants and Lines are the modified subject (only on modify).
	Grants []Amount
	Lines  []Line
}

// Err is the refusal an outcome stands for, or nil when the operation proceeds.
func (o Outcome) Err() error {
	if o.Decision != Deny {
		return nil
	}
	base := ErrDenied
	if o.Unavailable {
		base = ErrUnavailable
	}
	if o.Reason != "" {
		return fmt.Errorf("%w: hook %q: %s", base, o.Hook, o.Reason)
	}
	return fmt.Errorf("%w: hook %q", base, o.Hook)
}

// Run is one audited hook run.
type Run struct {
	ID          uuid.UUID       `json:"id"`
	Hook        string          `json:"hook"`
	Point       Point           `json:"point"`
	PlayerID    uuid.UUID       `json:"player_id"`
	Key         string          `json:"idempotency_key"`
	InputSHA256 string          `json:"input_sha256"`
	Status      string          `json:"status"`
	Decision    string          `json:"decision"`
	Applied     string          `json:"applied"`
	Reason      string          `json:"reason,omitempty"`
	Modified    json.RawMessage `json:"modified,omitempty"`
	Error       string          `json:"error,omitempty"`
	LatencyMS   int64           `json:"latency_ms"`
	Release     string          `json:"release,omitempty"`
	CreatedAt   time.Time       `json:"created_at"`
}

// Store keeps the audit and the recorded decisions, and answers the kill switch.
type Store interface {
	// Recorded returns the last applied run of hook for (point, player, key) whose status was ok,
	// if there is one.
	Recorded(ctx context.Context, hook string, point Point, player uuid.UUID, key string) (Run, bool, error)
	// Record appends one run.
	Record(ctx context.Context, r Run) error
	// Disabled reports whether hook is switched off.
	Disabled(ctx context.Context, hook string) (bool, error)
}

// Secrets resolves a binding's secret name to its key.
type Secrets func(name string) ([]byte, error)

// Recorder counts runs for metrics. Nil discards.
type Recorder interface {
	HookRun(hook, point, status, applied string, latency time.Duration)
}

// Runner calls the bindings at a point.
type Runner struct {
	Client  *http.Client
	Secrets Secrets
	Store   Store
	Rec     Recorder
	Now     func() time.Time
}

// MaxResponseBytes bounds a studio's answer.
const MaxResponseBytes = 64 << 10

// Header names of a hook request.
const (
	HeaderName      = "Otomo-Hook"
	HeaderRun       = "Otomo-Hook-Run"
	HeaderTimestamp = "Otomo-Hook-Timestamp"
	HeaderSignature = "Otomo-Hook-Signature"
)

// Sign returns the signature header value for a body sent at ts with key:
// "v1=" + hex(HMAC-SHA256(key, "<unix seconds>." + body)).
func Sign(key []byte, ts time.Time, body []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(strconv.FormatInt(ts.Unix(), 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

// Verify is what a studio's service does with a request: it recomputes the signature over the
// timestamp header and the raw body, compares in constant time, and refuses a timestamp further
// than tolerance from now (a replayed request). It is here so the tests prove the contract the
// documentation's Go snippet states.
func Verify(key []byte, timestampHeader, signatureHeader string, body []byte, now time.Time, tolerance time.Duration) error {
	secs, err := strconv.ParseInt(timestampHeader, 10, 64)
	if err != nil {
		return errors.New("bad timestamp")
	}
	ts := time.Unix(secs, 0)
	if d := now.Sub(ts); d > tolerance || d < -tolerance {
		return errors.New("timestamp outside tolerance")
	}
	want := Sign(key, ts, body)
	if !hmac.Equal([]byte(want), []byte(signatureHeader)) {
		return errors.New("bad signature")
	}
	return nil
}

// Do runs every binding that applies to the call, in document order. A deny stops the chain; a
// modify passes the lowered subject to the next binding, whose bounds are the lowered amounts.
func (r *Runner) Do(ctx context.Context, bindings []Binding, call Call) (Outcome, []Run) {
	out := Outcome{Decision: Allow}
	var runs []Run
	subject := call.Subject
	for _, b := range bindings {
		if b.Point != call.Point || !applies(b, call.Point, subject) {
			continue
		}
		c := call
		c.Subject = subject
		res, run := r.one(ctx, b, c)
		runs = append(runs, run)
		switch res.Decision {
		case Deny:
			return res, runs
		case Modify:
			out.Decision, out.Hook, out.Reason = Modify, b.Name, res.Reason
			if len(res.Grants) > 0 || call.Point == BeforeGrant {
				subject.Grants = res.Grants
				out.Grants = res.Grants
			}
			if len(res.Lines) > 0 || call.Point == AfterMatchResult {
				subject.Lines = res.Lines
				out.Lines = res.Lines
			}
		}
	}
	return out, runs
}

// applies reports whether b runs for subject. A match result binding applies when any line's
// reward class is in its match list.
func applies(b Binding, p Point, s Subject) bool {
	if p != AfterMatchResult || len(b.Match) == 0 {
		return b.Applies(s.Name(p))
	}
	for _, l := range s.Lines {
		if b.Applies(l.Class) {
			return true
		}
	}
	return false
}

// one runs one binding and audits it.
func (r *Runner) one(ctx context.Context, b Binding, call Call) (Outcome, Run) {
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	start := now()
	run := Run{ID: uuid.New(), Hook: b.Name, Point: call.Point, PlayerID: call.PlayerID, Key: call.Key,
		Release: call.Release, CreatedAt: start}

	finish := func(status, decision string, resp *Response, failure error) (Outcome, Run) {
		run.Status, run.Decision = status, decision
		run.LatencyMS = now().Sub(start).Milliseconds()
		if failure != nil {
			run.Error = truncate(failure.Error(), 500)
		}
		var o Outcome
		switch {
		case status == StatusOK || status == StatusReused:
			o = Outcome{Decision: decision, Hook: b.Name}
			if resp != nil {
				o.Reason, o.Grants, o.Lines = resp.Reason, resp.Grants, resp.Lines
			}
		case status == StatusDisabled:
			o = Outcome{Decision: Allow}
		case b.OnError == FailClosed:
			o = Outcome{Decision: Deny, Hook: b.Name, Unavailable: true, Reason: status}
		default:
			o = Outcome{Decision: Allow}
		}
		run.Applied = o.Decision
		if resp != nil {
			run.Reason = truncate(resp.Reason, 280)
			if decision == Modify {
				run.Modified, _ = json.Marshal(struct {
					Grants []Amount `json:"grants,omitempty"`
					Lines  []Line   `json:"lines,omitempty"`
				}{resp.Grants, resp.Lines})
			}
		}
		if r.Store != nil {
			// The audit is best effort for the operation: a failed audit write must not decide a
			// payout. It is counted, and the run's own metric still records the decision.
			if err := r.Store.Record(ctx, run); err != nil && r.Rec != nil {
				r.Rec.HookRun(b.Name, string(call.Point), "audit_failed", run.Applied, 0)
			}
		}
		if r.Rec != nil {
			r.Rec.HookRun(b.Name, string(call.Point), run.Status, run.Applied, now().Sub(start))
		}
		return o, run
	}

	body, err := json.Marshal(Request{Hook: b.Name, Point: call.Point, RunID: run.ID.String(), SentAt: start.UTC(),
		PlayerID: call.PlayerID.String(), IdempotencyKey: call.Key, Release: call.Release, Subject: call.Subject})
	if err != nil {
		return finish(StatusError, "", nil, err)
	}
	// The hash covers the subject and the key, not the run id or the time, so two runs of the same
	// operation hash alike and an auditor can match them without the body being stored.
	run.InputSHA256 = inputHash(b.Name, call)

	if r.Store != nil {
		off, err := r.Store.Disabled(ctx, b.Name)
		if err == nil && off {
			return finish(StatusDisabled, "", nil, nil)
		}
		if prev, ok, err := r.Store.Recorded(ctx, b.Name, call.Point, call.PlayerID, call.Key); err == nil && ok &&
			prev.InputSHA256 == run.InputSHA256 {
			resp := &Response{Decision: prev.Decision, Reason: prev.Reason}
			if len(prev.Modified) > 0 {
				var m struct {
					Grants []Amount `json:"grants"`
					Lines  []Line   `json:"lines"`
				}
				_ = json.Unmarshal(prev.Modified, &m)
				resp.Grants, resp.Lines = m.Grants, m.Lines
			}
			return finish(StatusReused, prev.Decision, resp, nil)
		}
	}

	key, err := r.secret(b.Secret)
	if err != nil {
		return finish(StatusNoSecret, "", nil, err)
	}

	cctx, cancel := context.WithTimeout(ctx, b.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, b.URL, bytes.NewReader(body))
	if err != nil {
		return finish(StatusError, "", nil, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "otomo-economy-hooks/1")
	req.Header.Set(HeaderName, b.Name)
	req.Header.Set(HeaderRun, run.ID.String())
	req.Header.Set(HeaderTimestamp, strconv.FormatInt(start.Unix(), 10))
	req.Header.Set(HeaderSignature, Sign(key, start, body))

	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		if cctx.Err() != nil {
			return finish(StatusTimeout, "", nil, fmt.Errorf("no answer within %s", b.Timeout))
		}
		return finish(StatusError, "", nil, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		if cctx.Err() != nil {
			return finish(StatusTimeout, "", nil, fmt.Errorf("no answer within %s", b.Timeout))
		}
		return finish(StatusError, "", nil, err)
	}
	if resp.StatusCode/100 != 2 {
		return finish(StatusError, "", nil, fmt.Errorf("answered HTTP %d", resp.StatusCode))
	}
	if len(raw) > MaxResponseBytes {
		return finish(StatusError, "", nil, fmt.Errorf("answer is over %d bytes", MaxResponseBytes))
	}
	var answer Response
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&answer); err != nil {
		return finish(StatusError, "", nil, fmt.Errorf("malformed answer: %v", err))
	}
	if err := checkAnswer(call, &answer); err != nil {
		return finish(StatusError, answer.Decision, nil, err)
	}
	return finish(StatusOK, answer.Decision, &answer, nil)
}

func (r *Runner) secret(name string) ([]byte, error) {
	if r.Secrets == nil {
		return nil, fmt.Errorf("no secret source for %q", name)
	}
	key, err := r.Secrets(name)
	if err != nil {
		return nil, err
	}
	if len(key) < MinSecretBytes {
		return nil, fmt.Errorf("secret %q is %d bytes; at least %d", name, len(key), MinSecretBytes)
	}
	return key, nil
}

// MinSecretBytes is the shortest key a hook may be signed with.
const MinSecretBytes = 32

// checkAnswer enforces the bounds of a decision: a known decision, a modify only where the point
// allows one, and a modified subject that only lowers what the call carried.
func checkAnswer(call Call, a *Response) error {
	switch a.Decision {
	case Allow, Deny:
		if len(a.Grants) > 0 || len(a.Lines) > 0 {
			return fmt.Errorf("decision %q carries a modified subject", a.Decision)
		}
		return nil
	case Modify:
		if !call.Point.Modifies() {
			return fmt.Errorf("decision modify is not allowed at %s", call.Point)
		}
	default:
		return fmt.Errorf("decision %q is not allow, deny or modify", a.Decision)
	}
	if call.Point == BeforeGrant {
		if len(a.Lines) > 0 {
			return errors.New("a before_grant modify carries lines")
		}
		limit := map[string]int64{}
		for _, g := range call.Subject.Grants {
			limit[amountKey(g)] = g.Amount
		}
		seen := map[string]bool{}
		for _, g := range a.Grants {
			k := amountKey(g)
			max, ok := limit[k]
			switch {
			case !ok:
				return fmt.Errorf("modify adds %s, which the grant does not pay", strings.TrimPrefix(k, "item:"))
			case seen[k]:
				return fmt.Errorf("modify names %s twice", strings.TrimPrefix(k, "item:"))
			case g.Amount < 0 || g.Amount > max:
				return fmt.Errorf("modify sets %s to %d; it must be between 0 and %d", strings.TrimPrefix(k, "item:"), g.Amount, max)
			}
			seen[k] = true
		}
		// A grant the answer leaves out is paid as zero: the answer is the whole new payout.
		return nil
	}
	if len(a.Grants) > 0 {
		return errors.New("an after_match_result modify carries grants")
	}
	limit := map[string]int64{}
	for _, l := range call.Subject.Lines {
		limit[l.Class] = l.Count
	}
	seen := map[string]bool{}
	for _, l := range a.Lines {
		max, ok := limit[l.Class]
		switch {
		case !ok:
			return fmt.Errorf("modify adds line %q, which the match result does not have", l.Class)
		case seen[l.Class]:
			return fmt.Errorf("modify names line %q twice", l.Class)
		case l.Count < 0 || l.Count > max:
			return fmt.Errorf("modify sets line %q to %d; it must be between 0 and %d", l.Class, l.Count, max)
		}
		seen[l.Class] = true
	}
	return nil
}

func amountKey(a Amount) string {
	if a.Item != "" {
		return "item:" + a.Item
	}
	return a.Currency
}

// inputHash is the audit's stand-in for the body: SHA-256 over the hook, the point, the player, the
// key and the subject.
func inputHash(hook string, call Call) string {
	subject, _ := json.Marshal(call.Subject)
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00", hook, call.Point, call.PlayerID, call.Key)
	h.Write(subject)
	return hex.EncodeToString(h.Sum(nil))
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
