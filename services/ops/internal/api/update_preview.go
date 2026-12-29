package api

// POST /api/admin/ops/preview with kind update (02-ops-gates §14, R52, R53).
//
// It moved here from Config (#197) because Config's preview sees one release's block and
// nothing else, and an enforcer decides with more: the operator's gates for the platform
// (OG-9, the stricter of the two), and maintenance, which outranks the update gate in a
// hard window (R32). This one evaluates the snapshot the enforcers are served, through
// the same Evaluate, so its answer is theirs (R53). Config's preview stays as the
// composer's check of a block; both mint clientgate.PreviewID, so Config's publish takes
// the preview_id of either.

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/otomo-live/otomo/services/gatepolicy"
	"github.com/otomo-live/otomo/services/gatepolicy/clientgate"
)

// outdatedBody is the 426 the preview shows, in the enforcers' shape.
type outdatedBody struct {
	Error struct {
		Code    string             `json:"code"`
		Message string             `json:"message"`
		Details clientgate.Details `json:"details"`
	} `json:"error"`
}

func absentJSON(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == "" || s == "null"
}

// updatePreview answers kind update: the decision the sample client gets on a class (a
// session.boot by default, the first call a client makes) at a moment, from the served
// snapshot or from it with a candidate block in place of the channel's release.
func updatePreview(w http.ResponseWriter, r *http.Request, deps MaintenanceDeps, req previewRequest, at time.Time) {
	if deps.Current == nil {
		WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "no snapshot has been built yet")
		return
	}
	built, ok := deps.Current()
	if !ok {
		WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "no snapshot has been built yet")
		return
	}
	policy, err := Policy(built)
	if err != nil {
		writeMaintenanceStoreError(w, r, deps.Log, "read snapshot", err)
		return
	}

	channel := strings.TrimSpace(req.Channel)
	if channel == "" {
		channel = "live"
	}
	if !validChannel(channel) {
		WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "channel must be one of dev, staging or live", fieldDetails{"channel"})
		return
	}
	class := gatepolicy.ClassSessionBoot
	if req.Class != "" {
		class = gatepolicy.Class(req.Class)
	}

	current := policy.Update.Channels[channel]
	cu, minimum, base := current.ClientUpdate, current.MinClientVersion, current.ReleaseID
	if req.BaseReleaseID != nil || req.MinClientVersion != "" || !absentJSON(req.ClientUpdate) {
		// A candidate, in Config's publish shape: the block and the minimum it would
		// carry, against the release it would replace.
		if req.BaseReleaseID == nil || *req.BaseReleaseID < 1 {
			WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "base_release_id is required with a candidate", fieldDetails{"base_release_id"})
			return
		}
		base, minimum, cu = *req.BaseReleaseID, req.MinClientVersion, nil
		if !absentJSON(req.ClientUpdate) {
			candidate, fe := clientgate.Validate(req.ClientUpdate)
			if fe != nil {
				WriteErrorDetails(w, r, http.StatusBadRequest, "invalid_client_update", fe.Message, fieldDetails{fe.Field})
				return
			}
			cu = candidate
			if minimum == "" {
				minimum = cu.MinVersion["default"]
			}
		}
		if minimum != "" && !minVersionRE.MatchString(minimum) {
			WriteErrorDetails(w, r, http.StatusBadRequest, "validation_failed", "min_client_version must be MAJOR.MINOR.PATCH", fieldDetails{"min_client_version"})
			return
		}
		if policy.Update.Channels == nil {
			policy.Update.Channels = map[string]gatepolicy.Channel{}
		}
		policy.Update.Channels[channel] = gatepolicy.Channel{ReleaseID: base, MinClientVersion: minimum, ClientUpdate: cu}
	}

	facts := gatepolicy.Facts{Class: class, Staff: req.Staff, Channel: channel, Platform: req.Platform,
		ClientVersion: strings.TrimSpace(req.ClientVersion), Launcher: req.Launcher, Locale: req.Locale, Now: at}
	d := gatepolicy.Evaluate(policy, facts)

	resp := previewResponse{Kind: "update", At: at.Format(time.RFC3339), Class: string(class), Channel: channel,
		Decision: string(d.Kind), Rule: d.Rule, EffectiveMode: d.EffectiveMode, SnapshotRevision: policy.Revision,
		Status: http.StatusOK, Result: d.Check, ExemptClasses: policy.Maintenance.ExemptClasses,
		PreviewID: clientgate.PreviewID(cu, minimum, base)}
	if resp.ExemptClasses == nil {
		resp.ExemptClasses = []string{}
	}
	if d.Reason != "" {
		reason := string(d.Reason)
		resp.Reason = &reason
	}
	if d.Kind == gatepolicy.Block {
		if d.Reason == gatepolicy.ReasonClientOutdated {
			var body outdatedBody
			body.Error.Code, body.Error.Message, body.Error.Details = clientgate.Code, d.Outdated.Message, d.Outdated.Details
			resp.Status, resp.Body = http.StatusUpgradeRequired, body
		} else {
			resp.Status, resp.RetryAfter = http.StatusServiceUnavailable, d.RetryAfter
			resp.Body = gatepolicy.Blocked(policy.Maintenance, policy.Revision, req.Locale)
		}
	}
	writeJSON(w, r, http.StatusOK, resp)
}
