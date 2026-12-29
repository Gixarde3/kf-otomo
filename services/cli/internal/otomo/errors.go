package otomo

import (
	"errors"
	"fmt"
	"sort"
)

// Exit codes. They are part of the CLI's contract: scripts and agents branch on them,
// so a code never changes meaning.
const (
	ExitOK          = 0
	ExitInternal    = 1
	ExitUsage       = 2
	ExitAuth        = 3
	ExitForbidden   = 4
	ExitNotFound    = 5
	ExitConflict    = 6
	ExitUnavailable = 7
	ExitPolicy      = 8
)

// Error is every failure the CLI reports. Code is a stable identifier from the
// catalogue below (`otomo explain <code>`), Hint says what to do next, and Upstream
// carries the server's own answer when there was one.
type Error struct {
	Code     string    `json:"code"`
	Message  string    `json:"message"`
	Hint     string    `json:"hint"`
	ExitCode int       `json:"exit_code"`
	Upstream *Upstream `json:"upstream,omitempty"`
}

// Upstream is the server's error envelope, as received.
type Upstream struct {
	Status    int            `json:"status"`
	Code      string         `json:"code,omitempty"`
	Message   string         `json:"message,omitempty"`
	RequestID string         `json:"request_id,omitempty"`
	Details   map[string]any `json:"details,omitempty"`
}

func (e *Error) Error() string { return e.Message }

// ErrorCode describes one catalogue entry.
type ErrorCode struct {
	Code     string `json:"code"`
	ExitCode int    `json:"exit_code"`
	Title    string `json:"title"`
	Explain  string `json:"explain"`
	Hint     string `json:"hint"`
}

// Catalogue is every error code the CLI emits. `otomo explain` prints these, `otomo
// schema` lists them, and the MCP server maps each to a tool error with the same hint.
var Catalogue = map[string]ErrorCode{
	"usage": {Code: "usage", ExitCode: ExitUsage, Title: "The command was not understood",
		Explain: "An unknown command, a missing required argument, or a value of the wrong type.",
		Hint:    "Run the command with --help, or `otomo schema <command>` for the exact inputs."},
	"invalid_input": {Code: "invalid_input", ExitCode: ExitUsage, Title: "The server refused the input",
		Explain: "The request reached the server and it rejected a value (validation_failed). The upstream message says which field and why.",
		Hint:    "Fix the field named in error.upstream.details and run it again; `--dry-run` shows what would be sent."},
	"no_environment": {Code: "no_environment", ExitCode: ExitUsage, Title: "No environment selected",
		Explain: "Every request goes to exactly one environment, and none was chosen.",
		Hint:    "Pass --env <name> (see `otomo envs`), or add one with `otomo envs add <name> --url <admin url> --kind staging`."},
	"unknown_environment": {Code: "unknown_environment", ExitCode: ExitUsage, Title: "No such environment",
		Explain: "The name given with --env or OTOMO_ENV is not in environments.json.",
		Hint:    "Run `otomo envs` to list environments, or `otomo envs add`."},
	"auth_required": {Code: "auth_required", ExitCode: ExitAuth, Title: "No credentials for this environment",
		Explain: "No OTOMO_TOKEN, --token-file or stored login was found for the environment.",
		Hint:    "A person mints an agent token in the admin UI (account menu, Connect an agent) and sets OTOMO_TOKEN; or a person runs `otomo login --env <name>` in their own terminal."},
	"token_expired": {Code: "token_expired", ExitCode: ExitAuth, Title: "The token has expired",
		Explain: "Agent tokens last 1 to 8 hours and cannot be refreshed. A stored login refreshes itself until its session ends.",
		Hint:    "Ask the person to mint a new agent token in the admin UI (Connect an agent), or run `otomo login --env <name>` again. Agents must never ask for a password or a code."},
	"token_revoked": {Code: "token_revoked", ExitCode: ExitAuth, Title: "The agent token was revoked",
		Explain: "Someone revoked this token in the admin UI or with `otomo auth tokens revoke`, or it ran out.",
		Hint:    "Ask the person who owns it to mint a new one, if the work should continue."},
	"role_changed": {Code: "role_changed", ExitCode: ExitAuth, Title: "The owner's role was lowered",
		Explain: "The token was minted at a role its owner no longer holds, so it stopped working.",
		Hint:    "Mint a new token at the owner's current role."},
	"auth_failed": {Code: "auth_failed", ExitCode: ExitAuth, Title: "The token was not accepted",
		Explain: "The server could not verify the token (wrong environment, malformed, or the account is disabled).",
		Hint:    "Check that the token was minted on this environment's admin UI; `otomo auth status` shows what is in use."},
	"forbidden": {Code: "forbidden", ExitCode: ExitForbidden, Title: "Your role does not allow this",
		Explain: "The token's role (viewer < live_ops < admin) is below what this action needs. The CLI never escalates.",
		Hint:    "Ask someone with the required role to do it, or to approve a proposal (`otomo config proposals create`)."},
	"not_found": {Code: "not_found", ExitCode: ExitNotFound, Title: "Not found",
		Explain: "The namespace, release, proposal, player or route does not exist on this environment.",
		Hint:    "List what exists first (for example `otomo config namespaces list`)."},
	"conflict": {Code: "conflict", ExitCode: ExitConflict, Title: "Someone changed it first, or nothing changed",
		Explain: "The server refused because the thing moved since it was read (stale_revision, stale_release, conflicts) or the request would change nothing (no_changes).",
		Hint:    "Re-read the current state and run the command again; it re-reads the base automatically."},
	"upstream_unavailable": {Code: "upstream_unavailable", ExitCode: ExitUnavailable, Title: "The environment did not answer",
		Explain: "A network error, a timeout, a rate limit or a 5xx from the gateway or a service.",
		Hint:    "Run `otomo doctor --env <name>`; retry after a short wait."},
	"refused_by_policy": {Code: "refused_by_policy", ExitCode: ExitPolicy, Title: "Refused by a safety rule",
		Explain: "A rule stopped the action before or at the server: a production write without an explicit --env, a destructive action without confirmation, writes disabled in the MCP server, or a server policy such as preview_required.",
		Hint:    "Read error.message: pass --env <production name> explicitly, add --yes after a person agreed, or start `otomo mcp --allow-writes`."},
	"confirmation_required": {Code: "confirmation_required", ExitCode: ExitPolicy, Title: "Confirmation required",
		Explain: "The action is destructive or targets production, and no confirmation was given.",
		Hint:    "Show the person what will change (run with --dry-run), then repeat with --yes (CLI) or confirm=<environment name> (MCP)."},
	"internal": {Code: "internal", ExitCode: ExitInternal, Title: "Unexpected error in the CLI",
		Explain: "Something the CLI did not expect, such as an unreadable answer.",
		Hint:    "Re-run with --json and report the output (it never contains tokens)."},
}

// CatalogueCodes returns the catalogue's codes in a stable order.
func CatalogueCodes() []string {
	out := make([]string, 0, len(Catalogue))
	for k := range Catalogue {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Fail builds an Error from a catalogue code with a specific message.
func Fail(code, format string, args ...any) *Error {
	c, ok := Catalogue[code]
	if !ok {
		c = Catalogue["internal"]
	}
	return &Error{Code: c.Code, Message: Redact(fmt.Sprintf(format, args...)), Hint: c.Hint, ExitCode: c.ExitCode}
}

// WithHint replaces the hint.
func (e *Error) WithHint(h string) *Error {
	e.Hint = h
	return e
}

// AsError converts any error into an *Error.
func AsError(err error) *Error {
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return Fail("internal", "%v", err)
}

// upstreamHints adds the most useful next step for a known server code.
var upstreamHints = map[string]string{
	"stale_release":     "The channel moved since its head was read. Run the command again (it reads the head fresh) after checking `otomo config releases history --channel <ch>`.",
	"stale_revision":    "The draft or record changed since it was read. Re-read it and apply the change again.",
	"conflicts":         "Some edited values changed under you; error.upstream.details lists them. Re-read the draft and re-apply.",
	"no_changes":        "Nothing to do: the target already holds this content.",
	"preview_required":  "This window closes more than before and must be previewed: run `otomo ops maintenance set ... --dry-run`, then run it again (the CLI previews automatically).",
	"insufficient_role": "Your token's role is too low for this. Ask someone with the role, or open a proposal for an admin to approve.",
	"mfa_required":      "Set up two-step sign-in on your account page in the admin UI first.",
	"budget_exceeded":   "The grant would pass the player's faucet ceiling, so nothing was paid. Check the wallet with `otomo economy player <player-id>` and the ceiling in the economy configuration.",
	"instance_limit":    "The grant would pass the limit on copies of an item, so nothing was paid. Check the inventory with `otomo economy player <player-id>`.",
	"unknown_item":      "The grant names an item the economy configuration does not declare, so nothing was paid. Fix the product's grants in the configuration, then try again.",

	"invalid_service_secret":      "The service account secret is wrong, revoked or expired. A person with the admin role rotates it in the admin UI (service accounts) and updates OTOMO_SERVICE_SECRET. Never ask for a password.",
	"propose_only":                "This service account may only propose changes. Use config_proposals_create; a person approves it in the admin UI.",
	"scope_denied":                "This service account is not allowed that channel, namespace or route. Ask an admin to widen its scopes if the task needs it; do not look for another way.",
	"agent_cannot_decide":         "A service account never approves or rejects proposals; a person decides in the admin UI.",
	"agent_cannot_withdraw":       "A service account may withdraw only proposals an agent wrote.",
	"service_account_not_allowed": "A service account cannot manage credentials or accounts; a person does that in the admin UI.",
}

// statusError maps an HTTP status and server envelope onto a catalogue error.
func statusError(up *Upstream) *Error {
	var code string
	switch {
	case up.Status == 401:
		switch up.Code {
		case "expired":
			code = "token_expired"
		case "token_revoked":
			code = "token_revoked"
		case "role_changed":
			code = "role_changed"
		case "missing_token":
			code = "auth_required"
		default:
			code = "auth_failed"
		}
	case up.Status == 403:
		code = "forbidden"
	case up.Status == 404:
		code = "not_found"
	case up.Status == 409 || up.Status == 412 || up.Status == 428:
		code = "conflict"
	case up.Status == 422 && up.Code == "preview_required":
		code = "refused_by_policy"
	case up.Status == 400 || up.Status == 413 || up.Status == 422:
		code = "invalid_input"
	case up.Status == 429 || up.Status >= 500 || up.Status == 0:
		code = "upstream_unavailable"
	default:
		code = "internal"
	}
	msg := up.Message
	if msg == "" {
		msg = fmt.Sprintf("the server answered HTTP %d", up.Status)
	}
	e := Fail(code, "%s", msg)
	if h, ok := upstreamHints[up.Code]; ok {
		e.Hint = h
	}
	e.Upstream = up
	return e
}
