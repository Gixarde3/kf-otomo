package api

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"uuid"

	"github.com/otomo-live/otomo/services/economy/internal/auth"
	"github.com/otomo-live/otomo/services/economy/internal/store"
)

// P2PReporter stores a peer-hosted match's reports. *store.Ledger implements it.
type P2PReporter interface {
	RecordP2PReport(ctx context.Context, in store.P2PReportInput) (store.P2PReportResult, error)
}

// Limits of one report call: one batch of the client's fact outbox, or one outcome.
const (
	maxReportFacts   = 50
	maxReportKey     = 200
	maxFactFields    = 16
	maxFactFieldSize = 256
)

var reportName = regexp.MustCompile(`^[a-zA-Z0-9._:-]{1,64}$`)

type p2pFact struct {
	Name   string         `json:"name"`
	Key    string         `json:"key"`
	Fields map[string]any `json:"fields"`
}

type p2pReportBody struct {
	MatchID        string          `json:"match_id"`
	Role           string          `json:"role"`
	Facts          []p2pFact       `json:"facts"`
	Outcome        json.RawMessage `json:"outcome"`
	PeerOutcome    json.RawMessage `json:"peer_outcome"`
	IdempotencyKey string          `json:"idempotency_key"`
}

// PlayerMatchReports serves POST /api/player/economy/match-reports: a player's report of a
// peer-hosted match (docs/p2p-wire-contract.md §4.4). Every player reports its own facts; the
// host also reports the outcome. Nothing here pays: the report is stored, and the match is
// settled after it ends by the developer's policy (economy.trust p2p_host). The answer says which
// keys were stored, which were replays, and whether the match was already settled ("late").
func PlayerMatchReports(d Deps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := auth.IdentityFrom(r.Context())
		if id == nil || id.Subject == uuid.Nil() {
			WriteError(w, r, http.StatusUnauthorized, "unauthorized", "a player token is required")
			return
		}
		var body p2pReportBody
		if err := decode(r, &body); err != nil {
			WriteError(w, r, http.StatusBadRequest, "invalid_body", "the body is not a match report: "+err.Error())
			return
		}
		matchID, err := uuid.Parse(body.MatchID)
		if err != nil || matchID == uuid.Nil() {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "match_id must be a UUID")
			return
		}
		if body.Role != "host" && body.Role != "peer" {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "role must be host or peer")
			return
		}
		if len(body.Facts) > maxReportFacts {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "at most 50 facts per report")
			return
		}
		in := store.P2PReportInput{MatchID: matchID, Reporter: id.Subject, Role: body.Role}
		seen := map[string]bool{}
		addLine := func(key, kind string, raw json.RawMessage) bool {
			if key == "" || len(key) > maxReportKey || seen[key] {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "every line needs a distinct key of at most 200 characters")
				return false
			}
			seen[key] = true
			in.Lines = append(in.Lines, store.P2PReportLine{Key: key, Kind: kind, Body: raw})
			return true
		}
		for _, f := range body.Facts {
			if !reportName.MatchString(f.Name) || len(f.Fields) > maxFactFields {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "a fact needs a name (1-64 of a-z A-Z 0-9 . _ : -) and at most 16 fields")
				return
			}
			for k, v := range f.Fields {
				if !reportName.MatchString(k) {
					WriteError(w, r, http.StatusBadRequest, "invalid_request", "fact field names are 1-64 of a-z A-Z 0-9 . _ : -")
					return
				}
				switch x := v.(type) {
				case string:
					if len(x) > maxFactFieldSize {
						WriteError(w, r, http.StatusBadRequest, "invalid_request", "a fact field value is at most 256 characters")
						return
					}
				case float64, bool, nil:
				default:
					WriteError(w, r, http.StatusBadRequest, "invalid_request", "fact field values are strings, numbers or booleans")
					return
				}
			}
			raw, _ := json.Marshal(f)
			if !addLine(f.Key, "fact", raw) {
				return
			}
		}
		if len(body.Outcome) > 0 && string(body.Outcome) != "null" {
			if body.Role != "host" {
				WriteError(w, r, http.StatusBadRequest, "invalid_request", "only the host reports the outcome; a peer sends peer_outcome")
				return
			}
			key := strings.TrimSpace(body.IdempotencyKey)
			if key == "" {
				key = "outcome:" + runOf(body.Outcome)
			}
			if !addLine(key, "outcome", body.Outcome) {
				return
			}
		}
		if len(body.PeerOutcome) > 0 && string(body.PeerOutcome) != "null" {
			if !addLine("peer_outcome:"+runOf(body.PeerOutcome), "peer_outcome", body.PeerOutcome) {
				return
			}
		}
		if len(in.Lines) == 0 {
			WriteError(w, r, http.StatusBadRequest, "invalid_request", "the report has no facts and no outcome")
			return
		}
		rep, ok := d.Ledger.(P2PReporter)
		if !ok {
			WriteError(w, r, http.StatusInternalServerError, "internal_error", "match reports are not configured")
			return
		}
		res, err := rep.RecordP2PReport(r.Context(), in)
		if err != nil {
			d.refuse(w, r, err)
			return
		}
		writeJSON(w, res)
	}
}

// runOf reads run_id from an outcome object, "" when it has none.
func runOf(raw json.RawMessage) string {
	var o struct {
		RunID string `json:"run_id"`
	}
	_ = json.Unmarshal(raw, &o)
	if len(o.RunID) > 120 {
		return o.RunID[:120]
	}
	return o.RunID
}
