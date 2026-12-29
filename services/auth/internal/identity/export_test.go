package identity

import "time"

// SetOAuthClock makes a provider read time from now, for tests.
func SetOAuthClock(o *OAuth, now func() time.Time) {
	o.now = now
	if o.keys != nil {
		o.keys.now = now
	}
}

// SetAppleClock makes the Apple provider read time from now, for tests.
func SetAppleClock(a *Apple, now func() time.Time) {
	a.now = now
	a.keys.now = now
}
