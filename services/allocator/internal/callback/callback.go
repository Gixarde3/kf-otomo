// Package callback delivers end-of-allocation events to the allocation's owner.
//
// When an allocation ends — the game server reported it, the reaper found the server
// dead, the server re-registered, or a reservation expired — the Allocator flags the
// row callback_pending in the allocation outbox. Its owner has to be told, and this
// package is the drain: it claims the due rows, POSTs each one to its owner's ended
// endpoint, and either clears the flag or schedules a retry. The outbox drains by
// origin (03-matchmaker §7.4): a party allocation's end goes to Session so it can end
// the party, and a match allocation's end goes to the Matchmaker (§7.5) so it can free
// the match's parties.
//
// The outbox, not the HTTP call, is the source of truth. A failed delivery leaves the
// row pending with a backoff, so an Allocator restart or an owner's outage does not lose
// the event. A party end is given up after five attempts and left for Session's repair
// poll (GET /internal/allocations?party_id=), its recovery path of last resort. A match
// end is never given up: the Matchmaker has no such poll for a match already running,
// so its retries back off to a minute apart and continue until one is answered.
//
// Claiming uses FOR UPDATE SKIP LOCKED with a lease, so two Allocator instances sharing
// the database never deliver the same row at once. A drain claims one row at a time,
// immediately before sending it, so the lease only has to outlast one request
// (design/38-replica-audit.md, risk 5: a lease taken on a whole batch could expire
// before the drain reached the batch's last rows, and a second copy would send them
// too). The lease's expiry doubles as its token: the outcome is written only while the
// row still carries the lease this drain took, so a drain whose lease ran out cannot
// overwrite the new claimer's state or count an attempt twice.
//
// Delivery stays at least once: a copy that dies after its POST but before recording
// the outcome leaves the row leased, and another copy sends it again once the lease
// runs out. Both owners treat a repeat as a no-op, keyed on the allocation (Session's
// ReturnFromGame and the Matchmaker's EndPlaced are both conditional updates).
package callback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/otomo-live/otomo/services/allocator/internal/metrics"
)

const (
	// claimLimit bounds how many rows one Drain delivers, so a large backlog does not
	// hold the loop for long. The next tick picks up where this one stopped. Rows are
	// claimed one at a time, so this is not the size of any lease.
	claimLimit = 50

	// requestTimeout bounds one POST to Session. It is the per-request deadline; the
	// client passed to New carries a wider one for the connection as a whole.
	requestTimeout = 5 * time.Second

	// leaseDuration is how long a claimed row stays out of every other drain's reach.
	// It covers one row only: its POST (at most requestTimeout) and the write of the
	// outcome, with a wide margin for a slow database. It must stay well above
	// requestTimeout, or a live claimer could lose its row to another copy mid-request.
	leaseDuration = 30 * time.Second

	// maxAttempts is how many failures a party allocation is allowed before the drain
	// gives up and leaves it to Session's repair poll. A match allocation has no limit.
	maxAttempts = 5

	// matchRetryCap is the longest wait between two attempts at a match end.
	matchRetryCap = time.Minute
)

// Notifier is the outbox drain. Build it once with New; it holds no mutable state and
// is safe for concurrent use, though Run drives it from a single goroutine.
type Notifier struct {
	db         *pgxpool.Pool
	sessionURL string
	key        string
	// matchmakerURL and matchmakerKey are where a match end goes and the key presented
	// there (matchmaker_allocator.key). Empty until WithMatchmaker, and then a match end
	// fails and stays pending rather than going anywhere else.
	matchmakerURL string
	matchmakerKey string
	client        *http.Client
	metrics       *metrics.Metrics
	log           *slog.Logger
	// lease and timeout are leaseDuration and requestTimeout. They are fields only so
	// a test can shorten them; New always sets the constants.
	lease   time.Duration
	timeout time.Duration
}

// pendingCallback is one claimed outbox row: the event to deliver, the attempt count it
// had when it was claimed, and the lease this drain holds on it. Exactly one of partyID
// and matchID is set, which is the allocation's origin.
type pendingCallback struct {
	allocationID string
	partyID      string
	matchID      string
	reason       string
	attempts     int16
	// leaseUntil is the callback_next_at the claim wrote. It is the lease token: every
	// write of the outcome requires the row to still hold exactly this value, which no
	// other drain can have written while this lease was live (a claim needs the row due,
	// and the lease keeps it from being due).
	leaseUntil time.Time
}

// matchEndedRequest is the Matchmaker's callback body (03-matchmaker §7.5).
type matchEndedRequest struct {
	MatchID      string `json:"match_id"`
	AllocationID string `json:"allocation_id"`
	Reason       string `json:"reason"`
}

// endedRequest is the callback body. Session treats the callback as a hint that its
// party should end, so it carries the party and the reason the Allocator ended the
// allocation and nothing else.
type endedRequest struct {
	PartyID string `json:"party_id"`
	Reason  string `json:"reason"`
}

// New returns a drain that talks to Session at sessionURL with key as its bearer token.
// The URL's trailing slash is trimmed so the per-row path is unambiguous. A nil client
// or logger falls back to the process defaults, matching the other packages. m records
// each delivery's delivered/retry/gave-up outcome and may be nil.
func New(db *pgxpool.Pool, sessionURL string, key string, client *http.Client, m *metrics.Metrics, log *slog.Logger) *Notifier {
	if client == nil {
		client = http.DefaultClient
	}
	if log == nil {
		log = slog.Default()
	}
	return &Notifier{
		db:         db,
		sessionURL: strings.TrimRight(sessionURL, "/"),
		key:        key,
		client:     client,
		metrics:    m,
		log:        log,
		lease:      leaseDuration,
		timeout:    requestTimeout,
	}
}

// WithMatchmaker returns a copy of n that sends match ends to the Matchmaker's internal
// listener at url, presenting key. The URL's trailing slash is trimmed like Session's.
func (n *Notifier) WithMatchmaker(url, key string) *Notifier {
	c := *n
	c.matchmakerURL = strings.TrimRight(url, "/")
	c.matchmakerKey = key
	return &c
}

// Run drains the outbox every interval until ctx is done.
//
// Like the reaper, a drain error does not stop the loop: the likely cause is a brief
// database outage and the next tick is the retry. The final drain's context
// cancellation is the normal shutdown path, not an error to report.
func (n *Notifier) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sent, failed, err := n.Drain(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				n.log.Error("draining the allocation callback outbox failed", slog.Any("error", err))
				continue
			}
			if sent > 0 || failed > 0 {
				n.log.Info("drained the allocation callback outbox",
					slog.Int("sent", sent),
					slog.Int("failed", failed),
				)
			}
		}
	}
}

// Drain delivers up to claimLimit due rows, claiming each one just before it is sent.
//
// A claim is a single statement: it selects the oldest due row FOR UPDATE SKIP LOCKED
// and immediately pushes its callback_next_at one lease into the future. That update is
// the lease: while it is set, no other drain (in this process or another Allocator)
// sees the row as due. Because the lease covers one row and is taken right before its
// POST, a live drain always finishes the row well inside it, however slow the owner is
// on the rows before it. The lease is not cleared on failure; the failure path
// replaces it with the backoff.
//
// sent counts 2xx responses, failed counts everything else (a non-2xx status or a
// network error). A database error while claiming or recording the outcome is returned;
// the per-row delivery failures are not errors, because they are exactly what the
// outbox and the retry schedule exist to absorb.
func (n *Notifier) Drain(ctx context.Context) (sent, failed int, err error) {
	for range claimLimit {
		c, ok, err := n.claim(ctx)
		if err != nil {
			return sent, failed, err
		}
		if !ok {
			return sent, failed, nil
		}

		if err := n.post(ctx, c); err != nil {
			failed++
			attempts := c.attempts
			if attempts < math.MaxInt16 {
				attempts++
			}
			held, uerr := n.recordFailure(ctx, c, attempts)
			if uerr != nil {
				return sent, failed, fmt.Errorf("record failed callback for allocation %s: %w", c.allocationID, uerr)
			}
			if !held {
				// The lease ran out and another drain owns the row now; its attempt is
				// the one that counts, so this one records nothing.
				n.leaseLost(c)
				continue
			}
			if c.matchID != "" {
				n.metrics.RecordCallback(metrics.CallbackRetry)
				n.log.Warn("the Matchmaker did not take a match end; it stays in the outbox",
					slog.String("allocation_id", c.allocationID),
					slog.String("match_id", c.matchID),
					slog.Int("attempts", int(attempts)),
					slog.Any("error", err),
				)
			} else if attempts >= maxAttempts {
				n.metrics.RecordCallback(metrics.CallbackGaveUp)
				// The row is no longer pending, so this is the last chance to say so
				// in a log. Session's repair poll recovers the event from the
				// allocation row itself.
				n.log.Warn("giving up on a Session allocation callback; Session's repair poll will recover it",
					slog.String("allocation_id", c.allocationID),
					slog.String("party_id", c.partyID),
					slog.Int("attempts", int(attempts)),
					slog.Any("error", err),
				)
			} else {
				n.metrics.RecordCallback(metrics.CallbackRetry)
			}
			continue
		}

		held, uerr := n.markDelivered(ctx, c)
		if uerr != nil {
			return sent, failed, fmt.Errorf("clear callback for allocation %s: %w", c.allocationID, uerr)
		}
		sent++
		if !held {
			// The owner has the event, but another drain holds the row and will send
			// it again; the owner ignores the repeat.
			n.leaseLost(c)
			continue
		}
		n.metrics.RecordCallback(metrics.CallbackDelivered)
	}
	return sent, failed, nil
}

// leaseLost logs a row whose outcome was not written because its lease had already
// expired. With the lease far above one request's deadline this means the database or
// this process stalled; the row is not lost, since its new claimer delivers it.
func (n *Notifier) leaseLost(c pendingCallback) {
	n.log.Warn("an allocation callback's lease expired before its outcome was recorded; another drain has it",
		slog.String("allocation_id", c.allocationID),
	)
}

// claim takes the lease on the oldest due row and returns it, or ok false when nothing
// is due. The subquery's ORDER BY ended_at keeps the oldest ended allocation first, and
// SKIP LOCKED is what makes two concurrent drains take different rows instead of
// queueing on the same one. The returned callback_next_at is the lease token.
func (n *Notifier) claim(ctx context.Context) (c pendingCallback, ok bool, err error) {
	err = n.db.QueryRow(ctx, `
		UPDATE allocation
		SET callback_next_at = now() + make_interval(secs => $1)
		WHERE allocation_id = (
			SELECT allocation_id
			FROM allocation
			WHERE callback_pending
			  AND (callback_next_at IS NULL OR callback_next_at <= now())
			ORDER BY ended_at
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		RETURNING allocation_id::text, COALESCE(party_id::text, ''), COALESCE(match_id::text, ''),
		          end_reason, callback_attempts, callback_next_at`, n.lease.Seconds()).
		Scan(&c.allocationID, &c.partyID, &c.matchID, &c.reason, &c.attempts, &c.leaseUntil)
	if errors.Is(err, pgx.ErrNoRows) {
		return pendingCallback{}, false, nil
	}
	if err != nil {
		return pendingCallback{}, false, fmt.Errorf("claim a pending allocation callback: %w", err)
	}
	return c, true, nil
}

// post delivers one callback to the allocation's owner: the Matchmaker for a match
// allocation, Session for a party one. A nil error means the owner answered 2xx; every
// other outcome is an error the caller records and schedules a retry for.
func (n *Notifier) post(ctx context.Context, c pendingCallback) error {
	if c.matchID != "" {
		if n.matchmakerURL == "" {
			return fmt.Errorf("no Matchmaker is configured for the end of match allocation %s", c.allocationID)
		}
		body, err := json.Marshal(matchEndedRequest{MatchID: c.matchID, AllocationID: c.allocationID, Reason: c.reason})
		if err != nil {
			return fmt.Errorf("encode Matchmaker callback for allocation %s: %w", c.allocationID, err)
		}
		url := fmt.Sprintf("%s/internal/matchmaker/matches/%s/ended", n.matchmakerURL, c.matchID)
		return n.send(ctx, "the Matchmaker", url, n.matchmakerKey, body, c.allocationID)
	}

	body, err := json.Marshal(endedRequest{PartyID: c.partyID, Reason: c.reason})
	if err != nil {
		return fmt.Errorf("encode Session callback for allocation %s: %w", c.allocationID, err)
	}
	url := fmt.Sprintf("%s/internal/session/allocations/%s/ended", n.sessionURL, c.allocationID)
	return n.send(ctx, "Session", url, n.key, body, c.allocationID)
}

// send POSTs one callback body to url with key as the bearer token. The key is set as a
// header and never appears in a log or an error.
func (n *Notifier) send(ctx context.Context, owner, url, key string, body []byte, allocationID string) error {
	reqCtx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build %s callback for allocation %s: %w", owner, allocationID, err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")

	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("post %s callback for allocation %s: %w", owner, allocationID, err)
	}
	defer resp.Body.Close()
	// Drain and discard the body so the connection can be reused; the payload is a
	// bare status and is not read.
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("%s answered %s for allocation %s", owner, resp.Status, allocationID)
	}
	return nil
}

// markDelivered clears the outbox flag after the owner acknowledged the callback. The
// attempt count is left as it was: the row is done, and the number only mattered while
// it was still being retried. held is false, and nothing is written, when the row no
// longer carries this drain's lease.
func (n *Notifier) markDelivered(ctx context.Context, c pendingCallback) (held bool, err error) {
	tag, err := n.db.Exec(ctx, `
		UPDATE allocation
		SET callback_pending = false, callback_next_at = NULL
		WHERE allocation_id = $1::text::uuid
		  AND callback_pending
		  AND callback_next_at = $2`, c.allocationID, c.leaseUntil)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// recordFailure advances the attempt count and either schedules the next try or, once
// the attempts are exhausted, clears the flag so the row leaves the outbox.
//
// For a party end, attempts 1..4 back off by 1, 2, 4 and 8 seconds: doubling, small
// enough to recover quickly from a blip and large enough not to hammer a Session that is
// restarting. At attempt 5 the drain gives up; Session's repair poll is the recovery
// path. A match end has no such path, so it is never given up and backs off on the same
// doubling to matchRetryCap.
//
// attempts is the count the row had at claim time plus one. The write requires the row
// to still hold this drain's lease, so the count it read cannot have moved since and
// each attempt is counted exactly once; held is false, and nothing is written, when
// another drain has taken the row since.
func (n *Notifier) recordFailure(ctx context.Context, c pendingCallback, attempts int16) (held bool, err error) {
	if c.matchID == "" && attempts >= maxAttempts {
		tag, err := n.db.Exec(ctx, `
			UPDATE allocation
			SET callback_attempts = $2, callback_pending = false, callback_next_at = NULL
			WHERE allocation_id = $1::text::uuid
			  AND callback_pending
			  AND callback_next_at = $3`, c.allocationID, attempts, c.leaseUntil)
		if err != nil {
			return false, err
		}
		return tag.RowsAffected() == 1, nil
	}

	backoff := retryBackoff(attempts)
	if c.matchID != "" {
		backoff = matchRetryBackoff(attempts)
	}
	tag, err := n.db.Exec(ctx, `
		UPDATE allocation
		SET callback_attempts = $2,
		    callback_next_at = now() + make_interval(secs => $3)
		WHERE allocation_id = $1::text::uuid
		  AND callback_pending
		  AND callback_next_at = $4`,
		c.allocationID, attempts, backoff.Seconds(), c.leaseUntil)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// retryBackoff is the delay before the next attempt for a failure that leaves the
// attempt count at attempts (1..4): 1, 2, 4, 8 seconds.
func retryBackoff(attempts int16) time.Duration {
	return time.Duration(1<<(attempts-1)) * time.Second
}

// matchRetryBackoff is retryBackoff without an end: it keeps doubling until it reaches
// matchRetryCap and stays there, however many attempts have failed.
func matchRetryBackoff(attempts int16) time.Duration {
	if attempts > 7 {
		return matchRetryCap
	}
	return min(retryBackoff(attempts), matchRetryCap)
}
