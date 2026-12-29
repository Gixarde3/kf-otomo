package translate

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/otomo-live/otomo/services/chat/internal/rules"
	"github.com/otomo-live/otomo/services/chat/internal/store"
)

// Store is what the worker needs from the message store: the queue (claim, settle, release, and
// the stale sweep) and the channel context a job is translated with.
type Store interface {
	ClaimPending(ctx context.Context, lease, staleAfter time.Duration, limit int) ([]store.Claimed, error)
	FailStale(ctx context.Context, lease, staleAfter time.Duration, limit int) ([]store.Message, error)
	SetTranslation(ctx context.Context, channelID string, seq int64, claim, state string, texts map[string]string) (store.Message, bool, error)
	ReleaseClaim(ctx context.Context, channelID string, seq int64, claim string) error
	Before(ctx context.Context, channelID string, before int64, limit int) ([]store.Message, error)
}

// Worker translates stored messages in the background: a fixed number of engine calls in
// flight, one retry for a failure that may be transient, and the answer written onto the
// message row.
//
// The queue is Postgres, not the process (design/38-replica-audit.md, risk 1). A message stored
// pending is a job any chat copy may claim; a claim is a lease, so a job whose copy was killed
// or hung is claimed again by another copy once the lease runs out, and the result is written
// only by the copy holding the current claim, so it is written exactly once. The engine may be
// called twice for one message only when a lease ran out. The worker claims only as many jobs as
// it has free engine slots, so a slow engine leaves the backlog in the table for any copy, and
// messages that wait longer than StaleAfter are settled as failed.
//
// The worker looks for jobs every PollInterval, and at once when a send on this copy calls
// Enqueue or one of its own jobs finishes, so a live send is translated as quickly as when the
// queue was a channel. It does nothing until this copy's chat.rules has loaded: a copy that does
// not know the languages yet leaves the queue alone rather than failing other copies' jobs.
type Worker struct {
	Engine Engine
	Store  Store
	// Rules returns the chat.rules document in force. A job is translated with the translation
	// block in force on the copy that claims it.
	Rules func() *rules.Rules
	// OnSettled is called once a message's state has changed from pending, with the updated
	// row: chat publishes it again so subscribers see the translation.
	OnSettled func(ctx context.Context, m store.Message)

	Concurrency     int
	Timeout         time.Duration // one engine attempt
	RetryDelay      time.Duration // before the single retry
	MaxOutputTokens int
	// StaleAfter is how old a pending message may be and still be translated; older ones are
	// settled as failed, because no reader is still waiting for them.
	StaleAfter time.Duration
	// Lease is how long a claim lasts. A job that has not finished by then is abandoned by this
	// copy, and another may claim it. It must outlast one job.
	Lease time.Duration
	// PollInterval is how often the worker looks for jobs without being woken.
	PollInterval time.Duration

	Now func() time.Time
	Log *slog.Logger

	once    sync.Once
	wake    chan struct{}
	results *prometheus.CounterVec
	latency prometheus.Histogram
}

// staleBatch bounds one stale sweep; a larger backlog is swept over the following polls.
const staleBatch = 100

func (w *Worker) init() {
	w.once.Do(func() {
		if w.Concurrency < 1 {
			w.Concurrency = 1
		}
		if w.Lease <= 0 {
			w.Lease = 30 * time.Second
		}
		if w.PollInterval <= 0 {
			w.PollInterval = 2 * time.Second
		}
		w.wake = make(chan struct{}, 1)
		w.results = prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "chat_translations_total",
			Help: "Messages settled by the translation worker, by result: done, failed, or stale (pending longer than CHAT_TRANSLATION_STALE_AFTER).",
		}, []string{"result"})
		w.latency = prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "chat_translation_seconds",
			Help:    "Time from a message being stored to its translation being stored.",
			Buckets: []float64{0.25, 0.5, 1, 2, 4, 8, 16, 32},
		})
	})
}

// Collectors are the worker's metrics.
func (w *Worker) Collectors() []prometheus.Collector {
	w.init()
	return []prometheus.Collector{w.results, w.latency}
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Worker) log() *slog.Logger {
	if w.Log != nil {
		return w.Log
	}
	return slog.Default()
}

// Enqueue tells the worker a message was stored pending. The message is already in the queue -
// the row is the job - so this only wakes the worker to claim it now rather than at the next
// poll. It never blocks a send. The rule argument is the block the send stored the message
// under; the claimer uses its own, which is the same document once the copies agree.
func (w *Worker) Enqueue(store.Message, rules.Translation) {
	w.init()
	w.nudge()
}

func (w *Worker) nudge() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// Run serves the queue until ctx ends, then waits for its jobs to stop. A job interrupted by
// the shutdown gives its claim back, so another copy takes it on its next poll.
func (w *Worker) Run(ctx context.Context) {
	w.init()
	slots := make(chan struct{}, w.Concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()
	tick := time.NewTicker(w.PollInterval)
	defer tick.Stop()
	for {
		w.poll(ctx, slots, &wg)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-w.wake:
		}
	}
}

// poll sweeps the stale messages and claims as many jobs as there are free engine slots.
func (w *Worker) poll(ctx context.Context, slots chan struct{}, wg *sync.WaitGroup) {
	doc := w.Rules()
	if doc == nil || ctx.Err() != nil {
		return // no chat.rules yet: leave the queue to copies that have one
	}
	stale, err := w.Store.FailStale(ctx, w.Lease, w.StaleAfter, staleBatch)
	if err != nil && ctx.Err() == nil {
		w.log().Warn("cannot settle stale translations; they stay pending", slog.Any("error", err))
	}
	for _, m := range stale {
		w.results.WithLabelValues("stale").Inc()
		if w.OnSettled != nil {
			w.OnSettled(ctx, m)
		}
	}
	if doc.Translation == nil {
		return // this release translates nothing; StaleAfter settles what is left
	}
	free := cap(slots) - len(slots)
	if free <= 0 {
		return
	}
	claims, err := w.Store.ClaimPending(ctx, w.Lease, w.StaleAfter, free)
	if err != nil {
		if ctx.Err() == nil {
			w.log().Warn("cannot claim pending translations", slog.Any("error", err))
		}
		return
	}
	rule := *doc.Translation
	for _, c := range claims {
		slots <- struct{}{}
		wg.Add(1)
		go func(c store.Claimed) {
			defer func() {
				<-slots
				wg.Done()
				w.nudge() // a slot is free: there may be more waiting
			}()
			w.process(ctx, c, rule)
		}(c)
	}
}

func (w *Worker) process(ctx context.Context, c store.Claimed, rule rules.Translation) {
	// The job must finish inside its lease: after that another copy may hold it, and this
	// copy's answer would be refused anyway.
	jctx, cancel := context.WithTimeout(ctx, w.Lease)
	defer cancel()

	req := Request{
		Languages:       rule.Languages,
		Instructions:    rule.Instructions,
		Text:            c.Body,
		MaxOutputTokens: w.MaxOutputTokens,
	}
	labels := map[string]string{}
	label := func(sender string) string {
		if l, ok := labels[sender]; ok {
			return l
		}
		l := "p" + itoa(len(labels)+1)
		labels[sender] = l
		return l
	}
	if rule.ContextMessages > 0 {
		earlier, err := w.Store.Before(jctx, c.ChannelID, c.Seq, rule.ContextMessages)
		if err != nil {
			// Context helps, it is not required: translate without it.
			w.log().Warn("cannot read translation context", slog.String("channel_id", c.ChannelID), slog.Any("error", err))
		}
		for _, e := range earlier {
			if e.Body == "" {
				continue
			}
			req.Context = append(req.Context, Line{Author: label(e.SenderID), Text: e.Body})
		}
	}
	req.Author = label(c.SenderID)

	texts, err := w.attempt(jctx, req)
	if err != nil && IsRetryable(err) && jctx.Err() == nil {
		delay := w.RetryDelay
		var e *Error
		if errors.As(err, &e) && e.RetryAfter > 0 && e.RetryAfter < 5*time.Second {
			delay = e.RetryAfter
		}
		select {
		case <-jctx.Done():
		case <-time.After(delay):
			texts, err = w.attempt(jctx, req)
		}
	}
	if err == nil {
		// An answer is written even if the lease or the process is ending: the claim token
		// decides whether it is still this copy's to write.
		if w.settle(ctx, c, store.TranslationDone, texts) {
			w.results.WithLabelValues("done").Inc()
			w.latency.Observe(w.now().Sub(c.SentAt).Seconds())
		}
		return
	}
	if ctx.Err() != nil {
		// Shutting down: give the job back so another copy need not wait for the lease.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := w.Store.ReleaseClaim(rctx, c.ChannelID, c.Seq, c.Claim); err != nil {
			w.log().Warn("cannot release a translation claim; another copy takes it when the lease runs out",
				slog.String("channel_id", c.ChannelID), slog.Int64("seq", c.Seq), slog.Any("error", err))
		}
		return
	}
	if jctx.Err() != nil {
		// The lease ran out: the job may be another copy's now, so this copy writes nothing.
		w.log().Warn("translation outlasted its lease; leaving it to the next claimer",
			slog.String("channel_id", c.ChannelID), slog.Int64("seq", c.Seq), slog.Duration("lease", w.Lease))
		return
	}
	w.log().Warn("translation failed; readers get the original",
		slog.String("engine", w.Engine.Name()), slog.String("channel_id", c.ChannelID),
		slog.Int64("seq", c.Seq), slog.Any("error", err))
	if w.settle(ctx, c, store.TranslationFailed, nil) {
		w.results.WithLabelValues("failed").Inc()
	}
}

func (w *Worker) attempt(ctx context.Context, req Request) (map[string]string, error) {
	actx, cancel := context.WithTimeout(ctx, w.Timeout)
	defer cancel()
	return w.Engine.Translate(actx, req)
}

// settle writes a claimed message's final state and, when this copy's claim was still the
// current one, hands the row to OnSettled. It reports whether the row changed.
func (w *Worker) settle(ctx context.Context, c store.Claimed, state string, texts map[string]string) bool {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	updated, changed, err := w.Store.SetTranslation(sctx, c.ChannelID, c.Seq, c.Claim, state, texts)
	if err != nil {
		w.log().Error("cannot record a translation", slog.String("channel_id", c.ChannelID), slog.Int64("seq", c.Seq), slog.Any("error", err))
		return false
	}
	if !changed {
		return false // settled by someone else, or re-claimed after this copy's lease ran out
	}
	if w.OnSettled != nil {
		w.OnSettled(sctx, updated)
	}
	return true
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
