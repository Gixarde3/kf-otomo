package matchhandoff

import (
	"errors"
	"net/http"
	"testing"
)

func TestNextTable(t *testing.T) {
	cases := []struct {
		from State
		ev   Event
		want State
		code Code // "" for no error
	}{
		{StatePlacing, EventPlaced, StateReady, ""},
		{StatePlacing, EventPlaceFailed, StateFailed, ""},
		{StatePlacing, EventCancelled, StateCancelled, ""},
		{StateReady, EventJoined, StateLive, ""},
		{StateReady, EventExpired, StateEnded, ""},
		{StateReady, EventEnded, StateEnded, ""},
		{StateReady, EventCancelled, StateCancelled, ""},
		{StateLive, EventJoined, StateLive, ""},
		{StateLive, EventEnded, StateEnded, ""},
		{StateLive, EventCancelled, StateCancelled, ""},

		// Repeats of what put a match in a terminal state are harmless.
		{StateEnded, EventEnded, StateEnded, ""},
		{StateEnded, EventExpired, StateEnded, ""},
		{StateCancelled, EventCancelled, StateCancelled, ""},
		{StateFailed, EventPlaceFailed, StateFailed, ""},

		// Anything else after the end is refused, and says why.
		{StateEnded, EventJoined, StateEnded, CodeMatchEnded},
		{StateEnded, EventCancelled, StateEnded, CodeMatchEnded},
		{StateCancelled, EventJoined, StateCancelled, CodeMatchCancelled},
		{StateCancelled, EventEnded, StateCancelled, CodeMatchCancelled},
		{StateFailed, EventJoined, StateFailed, CodeMatchEnded},

		// Nonsense in a live state is an invalid request.
		{StatePlacing, EventJoined, StatePlacing, CodeInvalidRequest},
		{StateReady, EventPlaced, StateReady, CodeInvalidRequest},
		{StateLive, EventPlaced, StateLive, CodeInvalidRequest},
		{StateLive, EventExpired, StateLive, CodeInvalidRequest},
	}
	for _, c := range cases {
		got, err := Next(c.from, c.ev)
		if got != c.want {
			t.Errorf("Next(%s, %s) = %s, want %s", c.from, c.ev, got, c.want)
		}
		if CodeOf(err) != c.code {
			t.Errorf("Next(%s, %s) error code = %q, want %q", c.from, c.ev, CodeOf(err), c.code)
		}
	}
}

// Every state and event is covered by the table or is refused, so a new state cannot be
// added without deciding what it does.
func TestNextNeverMovesOutOfATerminalState(t *testing.T) {
	events := []Event{EventPlaced, EventPlaceFailed, EventJoined, EventExpired, EventEnded, EventCancelled}
	for _, s := range []State{StateEnded, StateCancelled, StateFailed} {
		if !s.Terminal() {
			t.Errorf("%s should be terminal", s)
		}
		for _, e := range events {
			if got, _ := Next(s, e); got != s {
				t.Errorf("Next(%s, %s) = %s: a terminal state moved", s, e, got)
			}
		}
	}
	for _, s := range []State{StatePlacing, StateReady, StateLive} {
		if s.Terminal() {
			t.Errorf("%s should not be terminal", s)
		}
	}
}

func TestCanReissue(t *testing.T) {
	for _, s := range []State{StateReady, StateLive} {
		if err := CanReissue(s); err != nil {
			t.Errorf("CanReissue(%s) = %v, want nil", s, err)
		}
	}
	want := map[State]Code{
		StatePlacing:   CodeUnknownMatch,
		StateCancelled: CodeMatchCancelled,
		StateEnded:     CodeMatchEnded,
		StateFailed:    CodeMatchEnded,
	}
	for s, code := range want {
		if got := CodeOf(CanReissue(s)); got != code {
			t.Errorf("CanReissue(%s) = %q, want %q", s, got, code)
		}
	}
}

func TestErrorsCompareByCode(t *testing.T) {
	err := newError(CodeNoCapacity, "all 8 slots are taken")
	if !errors.Is(err, ErrNoCapacity) {
		t.Error("an error with the code is not the sentinel")
	}
	if errors.Is(err, ErrTransportUnavailable) {
		t.Error("an error matched a sentinel with another code")
	}
	wrapped := errors.Join(errors.New("context"), err)
	if CodeOf(wrapped) != CodeNoCapacity {
		t.Errorf("CodeOf through a wrapper = %q", CodeOf(wrapped))
	}
	if CodeOf(errors.New("plain")) != "" {
		t.Error("a plain error has no code")
	}
}

func TestCodeMappings(t *testing.T) {
	status := map[Code]int{
		CodeInvalidRequest:       http.StatusBadRequest,
		CodeUnknownMatch:         http.StatusNotFound,
		CodeConflict:             http.StatusConflict,
		CodeMatchCancelled:       http.StatusGone,
		CodeMatchEnded:           http.StatusGone,
		CodeNoCapacity:           http.StatusServiceUnavailable,
		CodeTransportUnavailable: http.StatusServiceUnavailable,
		CodeClaimInvalid:         http.StatusUnauthorized,
		CodeClaimExpired:         http.StatusUnauthorized,
		CodeClaimReused:          http.StatusUnauthorized,
		CodeClaimRefused:         http.StatusUnauthorized,
	}
	for c, want := range status {
		if got := c.HTTPStatus(); got != want {
			t.Errorf("%s: HTTP status %d, want %d", c, got, want)
		}
	}
	if Code("nonsense").HTTPStatus() != http.StatusInternalServerError {
		t.Error("an unknown code is a 500")
	}

	reasons := map[Code]string{CodeNoCapacity: "no_capacity", CodeTransportUnavailable: "allocator_unavailable"}
	for c, want := range reasons {
		if got, ok := c.LaunchFailReason(); !ok || got != want {
			t.Errorf("%s: launch reason %q (%v), want %q", c, got, ok, want)
		}
	}
	if _, ok := CodeClaimExpired.LaunchFailReason(); ok {
		t.Error("a claim failure is not a launch failure")
	}

	states := map[Code]State{
		CodeNoCapacity: StateFailed, CodeTransportUnavailable: StateFailed,
		CodeMatchCancelled: StateCancelled, CodeMatchEnded: StateEnded,
	}
	for c, want := range states {
		if got, ok := c.MatchState(); !ok || got != want {
			t.Errorf("%s: match state %q (%v), want %q", c, got, ok, want)
		}
	}
	for _, c := range []Code{CodeClaimInvalid, CodeClaimExpired, CodeClaimReused, CodeClaimRefused, CodeConflict, CodeInvalidRequest} {
		if s, ok := c.MatchState(); ok {
			t.Errorf("%s changes the match to %s; a refusal like this must leave it as it was", c, s)
		}
	}
}
