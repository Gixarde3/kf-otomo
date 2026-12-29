package api

import (
	"time"

	"uuid"
)

// nowFunc is the clock the read-only routes use to decide whether an offer or a pool is on the
// shelf. It is a package variable so a test can stand at a window boundary; the write paths take
// their clock from the store, where it has to agree with the transaction.
var nowFunc = time.Now

// stamp renders a time for a response body, empty for the zero time (which reads as "open-ended").
func stamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// keyOrNew returns the caller's idempotency key, or a fresh one when it sent none.
//
// A fresh key makes the call safe against a network retry of *that request* (the transport retries
// with the same body, and the adapter that produced it can resend its key). It does not make a
// caller's second decision a replay — which is the correct meaning: a player who presses "buy"
// again means to buy again. Omitting the key is therefore supported and named in the README rather
// than silently discouraged.
func keyOrNew(key string) string {
	if key != "" {
		return key
	}
	return uuid.New().String()
}
