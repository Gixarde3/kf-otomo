// Per-namespace cross-field rules (internal/nsrules) as the API applies them: a draft
// write or a version cut that breaks one is refused with 422 `validation_failed`, with
// every broken rule in details.errors as {pointer, message}.

package api

import (
	"errors"
	"net/http"

	"github.com/otomo-live/otomo/services/config/internal/nsrules"
	"github.com/otomo-live/otomo/services/config/internal/schema"
	"github.com/otomo-live/otomo/services/config/internal/store"
)

// rulesError carries the issues of a namespace rule out of the store's transaction.
type rulesError struct {
	issues []schema.Issue
}

func (e *rulesError) Error() string {
	return "namespace rules: " + e.issues[0].Pointer + ": " + e.issues[0].Message
}

// draftCheck returns the store check for ns, or nil when the namespace has no rules.
func draftCheck(ns string) store.DraftCheck {
	v := nsrules.For(ns)
	if v == nil {
		return nil
	}
	return func(body []byte) error {
		if issues := v(body); len(issues) > 0 {
			return &rulesError{issues: issues}
		}
		return nil
	}
}

// tableIssuesError carries a draft's key and reference problems (design/17 CFG-F2,
// CFG-F3) out of the version cut's transaction.
type tableIssuesError struct {
	issues []schema.Issue
}

func (e *tableIssuesError) Error() string {
	return "table keys or references: " + e.issues[0].Pointer + ": " + e.issues[0].Message
}

// writeTableIssues answers 422 when err is a tableIssuesError, with one issue per
// repeated key or dangling reference, and reports whether it was.
func writeTableIssues(w http.ResponseWriter, r *http.Request, err error) bool {
	var te *tableIssuesError
	if !errors.As(err, &te) {
		return false
	}
	WriteErrorDetails(w, r, http.StatusUnprocessableEntity, "validation_failed",
		"the draft has repeated keys or references that match no row: "+describeIssues(te.issues),
		map[string]any{"errors": te.issues})
	return true
}

// writeRulesError answers 422 when err is a rulesError, and reports whether it was.
func writeRulesError(w http.ResponseWriter, r *http.Request, err error) bool {
	var re *rulesError
	if !errors.As(err, &re) {
		return false
	}
	WriteErrorDetails(w, r, http.StatusUnprocessableEntity, "validation_failed",
		"the document breaks a rule for this namespace: "+re.issues[0].Message,
		map[string]any{"errors": re.issues})
	return true
}
