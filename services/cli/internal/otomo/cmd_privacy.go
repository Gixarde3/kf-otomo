package otomo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"unicode/utf8"
)

// A player's export and erasure (design/41-player-data-rights.md), through Session's staff
// routes. Asking is admin; Session asks every service that holds the player's data in turn
// and records what each did, which the request's steps show.

const sessionStaff = "/api/admin/session"

func privacyCommands() []*Command {
	pPlayer := Param{Name: "player_id", Type: "string", Required: true, Positional: 1, Desc: "Player id"}
	pRequest := Param{Name: "request_id", Type: "string", Required: true, Positional: 1, Desc: "Data request id"}
	pReason := Param{Name: "reason", Type: "string", Required: true, Desc: "Why (8 to 500 characters); kept in the audit log"}

	ask := func(kind string) func(ctx context.Context, x *Exec, in Args) (any, error) {
		return func(ctx context.Context, x *Exec, in Args) (any, error) {
			reason := strings.TrimSpace(in.String("reason"))
			if n := utf8.RuneCountInString(reason); n < 8 || n > 500 {
				return nil, Fail("usage", "--reason must be 8 to 500 characters")
			}
			var out any
			sent, err := x.Send(ctx, Request{Method: http.MethodPost,
				Path: sessionStaff + "/players/" + url.PathEscape(in.String("player_id")) + "/data-requests",
				Body: map[string]any{"kind": kind, "reason": reason}}, &out)
			if err != nil || !sent {
				return out, err
			}
			return map[string]any{"request": out,
				"next": "Session works the request in the background. Follow it with `otomo players data-requests get <request_id>`."}, nil
		}
	}
	return []*Command{
		{
			Name: "players.export", Summary: "Export everything held about a player",
			Help:     "Asks every service that holds the player's data for its part and assembles one JSON bundle. Due at once; download it with `otomo players data-requests download` when the request is done. Audited with your reason.",
			Examples: []string{"otomo players export 2f1c... --reason 'subject access request by email' --env production --yes"},
			MinRole:  "admin", Write: true, Idempotent: true,
			Params: []Param{pPlayer, pReason},
			Run:    ask("export"),
		},
		{
			Name: "players.erase", Summary: "Erase a player from every service",
			Help:     "Deletes the player's data in every service that holds it, and anonymises what must stay (ledger amounts are kept under an id that leads nowhere). Cannot be undone: always confirmed. Due at once, with no cool-down. Audited with your reason. Kept out of the MCP server: an erasure is a person's decision.",
			Examples: []string{"otomo players erase 2f1c... --reason 'erasure requested by the player' --env production"},
			MinRole:  "admin", Write: true, Destructive: true, Idempotent: true, NoMCP: true,
			Params: []Param{pPlayer, pReason},
			Run:    ask("erase"),
		},
		readCmd("players.data-requests.list", "List export and erasure requests", "The queue, newest first: who asked, when it is due, and where it stands.",
			[]string{"otomo players data-requests list --state failed", "otomo players data-requests list --player-id 2f1c..."},
			[]Param{{Name: "state", Type: "string", Enum: []string{"queued", "running", "done", "failed", "cancelled"}, Desc: "Only requests in this state"},
				{Name: "player_id", Type: "string", Desc: "Only this player's"},
				{Name: "cursor", Type: "string", Desc: "Paging cursor from the previous answer's next_cursor"},
				{Name: "limit", Type: "integer", Default: int64(50), Desc: "How many"}},
			fixed(sessionStaff+"/data-requests"), "state", "player_id", "cursor", "limit"),
		readCmd("players.data-requests.get", "Show one request and what each service did", "Each step is one service: done, skipped (not run on this deployment) or failed, with what it deleted, anonymised or kept.",
			[]string{"otomo players data-requests get 7a0e..."}, []Param{pRequest},
			func(in Args) string {
				return sessionStaff + "/data-requests/" + url.PathEscape(in.String("request_id"))
			}),
		{
			Name: "players.data-requests.download", Summary: "Download a finished export",
			Help:     "Writes the export bundle to --out (a new file; an existing one is not overwritten). The file holds all of a player's data: keep it as you would the database. Kept out of the MCP server.",
			Examples: []string{"otomo players data-requests download 7a0e... --out player-7a0e.json"},
			MinRole:  "admin", Idempotent: true, NoMCP: true,
			Params: []Param{pRequest, {Name: "out", Type: "string", Required: true, Desc: "File to write the bundle to"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				var bundle json.RawMessage
				if err := x.Get(ctx, sessionStaff+"/data-requests/"+url.PathEscape(in.String("request_id"))+"/bundle", nil, &bundle); err != nil {
					return nil, err
				}
				path := in.String("out")
				f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
				if err != nil {
					return nil, Fail("usage", "cannot create %s: %v", path, err)
				}
				if _, err := f.Write(bundle); err != nil {
					_ = f.Close()
					return nil, Fail("usage", "write %s: %v", path, err)
				}
				if err := f.Close(); err != nil {
					return nil, Fail("usage", "write %s: %v", path, err)
				}
				return map[string]any{"path": path, "bytes": len(bundle)}, nil
			},
		},
		{
			Name: "players.data-requests.cancel", Summary: "Cancel a request no service has acted on",
			Help:     "Only a request that is still queued and untouched, such as a player's erasure inside its cool-down. Audited.",
			Examples: []string{"otomo players data-requests cancel 7a0e... --env production --yes"},
			MinRole:  "admin", Write: true, Idempotent: true,
			Params: []Param{pRequest},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				var out any
				_, err := x.Send(ctx, Request{Method: http.MethodPost, Path: sessionStaff + "/data-requests/" + url.PathEscape(in.String("request_id")) + "/cancel"}, &out)
				return out, err
			},
		},
		{
			Name: "players.data-requests.retry", Summary: "Run a failed request again",
			Help:     "Puts a failed request back in the queue, due now. Its failed steps run again; finished ones do not. Audited.",
			Examples: []string{"otomo players data-requests retry 7a0e... --env production --yes"},
			MinRole:  "admin", Write: true, Idempotent: true,
			Params: []Param{pRequest},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				var out any
				_, err := x.Send(ctx, Request{Method: http.MethodPost, Path: sessionStaff + "/data-requests/" + url.PathEscape(in.String("request_id")) + "/retry"}, &out)
				return out, err
			},
		},
	}
}
