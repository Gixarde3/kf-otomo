// Login and refresh outcomes (AU-6), counted as auth_logins_total and
// auth_refresh_total on the metrics listener.

package api

// The result label of both counters. Nothing about the caller is ever a label.
const (
	ResultOK      = "ok"      // tokens were issued
	ResultInvalid = "invalid" // a bad body, or a refresh token that is unknown or expired
	ResultError   = "error"   // the server failed; the client got a 500
	// Login only.
	ResultQuota = "quota" // the login would have created an account and the address's budget is spent
	// Refresh only.
	ResultRevoked       = "revoked"        // a logged-out token, or one of a revoked family
	ResultReuseDetected = "reuse_detected" // an exchanged token came back; its family is revoked
	ResultRaced         = "raced"          // an exchanged token came back inside the grace window; nothing changed
)

// Outcomes counts what each login and refresh ended in. The server's metrics implement
// it; nil counts nothing.
type Outcomes interface {
	Login(result string, newAccount bool)
	Refresh(result string)
	// AccountCreated counts one account a login created, by its first method (R27).
	AccountCreated(method string)
}

func countLogin(o Outcomes, result string, newAccount bool) {
	if o != nil {
		o.Login(result, newAccount)
	}
}

func countCreated(o Outcomes, method string) {
	if o != nil {
		o.AccountCreated(method)
	}
}

func countRefresh(o Outcomes, result string) {
	if o != nil {
		o.Refresh(result)
	}
}
