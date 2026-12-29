// GET /internal/patch/client/{channel} (02-ops-gates R42): the update policy of a
// channel's current release, for the ops reconciler.
//
// It is mounted only on the internal listener, behind the D4 key role `ops`. The body is
// derived from the loaded Entry and never from the database, so ops cannot cache a policy
// Patch has not loaded. That is what makes "Patch first, then enforcement" structural.
//
// With ?wait=<seconds> and an If-None-Match that still matches, the request is held until
// Patch loads a different policy for the channel or the wait runs out. That long poll is
// how Config's release notification reaches ops: the notification is on Config's
// database, which ops may not connect to (R43, COM-6), and Patch already listens to it.

package api

import (
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/otomo-live/otomo/services/patch/internal/manifest"
)

const (
	// maxPolicyWait keeps a held request inside any deadline between ops and Patch.
	maxPolicyWait = 25 * time.Second
	// policyWriteGrace is the time a held request has to answer once its wait ends.
	policyWriteGrace = 5 * time.Second
)

// ClientPolicy returns the handler. It answers 200 with the policy and its ETag, 304 when
// If-None-Match still matches, 404 no_release for a channel with no release yet, and 503
// not_ready before Patch has loaded anything. A nil holder fails closed.
func ClientPolicy(holder *manifest.Holder) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		channel := r.PathValue("channel")
		if !manifestChannels[channel] {
			WriteError(w, r, http.StatusNotFound, "not_found", "no such channel")
			return
		}
		wait, err := policyWait(r)
		if err != nil {
			WriteError(w, r, http.StatusBadRequest, "validation_failed", err.Error())
			return
		}
		if holder == nil || holder.Load() == nil {
			WriteError(w, r, http.StatusServiceUnavailable, "not_ready", "manifests are not loaded")
			return
		}
		if wait > 0 {
			// The listener's read and write timeouts are for a request that answers at
			// once. An expired read deadline would cancel this one mid-wait. These
			// return an error on a writer that has no deadlines, which is fine.
			rc := http.NewResponseController(w)
			_ = rc.SetReadDeadline(time.Time{})
			_ = rc.SetWriteDeadline(time.Now().Add(wait + policyWriteGrace))
		}

		timer := time.NewTimer(wait)
		defer timer.Stop()
		for expired := wait == 0; ; {
			// Taken before the read, so a publish between the two still wakes the select.
			changed := holder.Changed()
			e, ok := holder.Load().Get(channel)
			if ok && !ifNoneMatch(r, e.Policy.ETag) {
				h := w.Header()
				h.Set("ETag", e.Policy.ETag)
				h.Set("Cache-Control", "no-cache")
				h.Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(e.Policy.Body)
				return
			}
			if expired {
				if !ok {
					WriteError(w, r, http.StatusNotFound, "no_release", fmt.Sprintf("%s has no release", channel))
					return
				}
				w.Header().Set("ETag", e.Policy.ETag)
				w.Header().Set("Cache-Control", "no-cache")
				w.WriteHeader(http.StatusNotModified)
				return
			}
			select {
			case <-changed:
			case <-timer.C:
				expired = true
			case <-r.Context().Done():
				return
			}
		}
	}
}

// policyWait reads ?wait=, whole seconds from 0 to maxPolicyWait.
func policyWait(r *http.Request) (time.Duration, error) {
	raw := r.URL.Query().Get("wait")
	if raw == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 || time.Duration(n)*time.Second > maxPolicyWait {
		return 0, fmt.Errorf("wait must be whole seconds from 0 to %d", int(maxPolicyWait/time.Second))
	}
	return time.Duration(n) * time.Second, nil
}
