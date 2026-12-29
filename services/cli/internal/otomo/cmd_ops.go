package otomo

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

const opsBase = "/api/admin/ops"

type opsStatus struct {
	SnapshotRevision     int64  `json:"snapshot_revision"`
	Applied              bool   `json:"applied"`
	AppliedReason        string `json:"applied_reason"`
	ExpectedApplySeconds int64  `json:"expected_apply_seconds"`
	Snapshot             struct {
		Revision int64 `json:"revision"`
	} `json:"snapshot"`
	Maintenance map[string]any `json:"maintenance"`
	Enforcers   []any          `json:"enforcers"`
}

func (s opsStatus) revision() int64 {
	if s.SnapshotRevision != 0 {
		return s.SnapshotRevision
	}
	return s.Snapshot.Revision
}

func getOpsStatus(ctx context.Context, x *Exec) (opsStatus, map[string]any, error) {
	var raw map[string]any
	if err := x.Get(ctx, opsBase+"/status", nil, &raw); err != nil {
		return opsStatus{}, nil, err
	}
	var s opsStatus
	_ = remarshal(raw, &s)
	return s, raw, nil
}

// waitApplied polls ops status until every enforcer holds a snapshot newer than
// before (or, against an ops that reports no revision, until it says applied after a
// short settle), reporting progress, until timeout.
func waitApplied(ctx context.Context, x *Exec, before int64, timeout time.Duration) (map[string]any, error) {
	start := time.Now()
	deadline := start.Add(timeout)
	interval := 3 * time.Second
	for {
		s, raw, err := getOpsStatus(ctx, x)
		if err != nil {
			return nil, err
		}
		elapsed := time.Since(start)
		expected := float64(s.ExpectedApplySeconds)
		if expected <= 0 {
			expected = 65
		}
		x.progress(minf(elapsed.Seconds(), expected), expected,
			fmt.Sprintf("waiting for enforcers: %s (snapshot %d)", s.AppliedReason, s.revision()))
		fresh := s.revision() > before || (s.revision() == 0 && elapsed >= 10*time.Second)
		if s.Applied && fresh {
			raw["waited_seconds"] = int(elapsed.Seconds())
			return raw, nil
		}
		if time.Now().After(deadline) {
			return nil, Fail("upstream_unavailable", "not applied after %s (%s)", timeout, s.AppliedReason).
				WithHint("Some enforcers have not picked the change up. Check `otomo ops status` and `otomo services status`; the saved state stands either way.")
		}
		select {
		case <-ctx.Done():
			return nil, Fail("upstream_unavailable", "stopped waiting: %v", ctx.Err())
		case <-time.After(interval):
		}
	}
}

func minf(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

type maintenanceRecord struct {
	Revision        int64             `json:"revision"`
	Mode            string            `json:"mode"`
	BlockLogin      bool              `json:"block_login"`
	StartsAt        *string           `json:"starts_at"`
	EndsAt          *string           `json:"ends_at"`
	WarnLeadSeconds int64             `json:"warn_lead_seconds"`
	ExemptClasses   []string          `json:"exempt_classes"`
	Title           map[string]string `json:"title"`
	Message         map[string]string `json:"message"`
}

func (m maintenanceRecord) body() map[string]any {
	if m.ExemptClasses == nil {
		m.ExemptClasses = []string{}
	}
	if m.Title == nil {
		m.Title = map[string]string{}
	}
	if m.Message == nil {
		m.Message = map[string]string{}
	}
	return map[string]any{
		"mode": m.Mode, "block_login": m.BlockLogin, "starts_at": m.StartsAt, "ends_at": m.EndsAt,
		"warn_lead_seconds": m.WarnLeadSeconds, "exempt_classes": m.ExemptClasses,
		"title": m.Title, "message": m.Message,
	}
}

func getMaintenance(ctx context.Context, x *Exec) (maintenanceRecord, error) {
	var body struct {
		Maintenance maintenanceRecord `json:"maintenance"`
	}
	return body.Maintenance, x.Get(ctx, opsBase+"/maintenance", nil, &body)
}

// saveMaintenance previews the record (which the service requires for a save that
// closes more), then saves it against the revision it read, then optionally waits.
func saveMaintenance(ctx context.Context, x *Exec, rec maintenanceRecord, reason string, wait bool, timeout time.Duration) (any, error) {
	body := rec.body()
	body["reason"] = reason
	var preview map[string]any
	if err := x.SendRead(ctx, Request{Method: http.MethodPost, Path: opsBase + "/preview",
		Body: map[string]any{"kind": "maintenance", "staff": false, "maintenance": body}}, &preview); err != nil {
		return nil, err
	}
	if id, _ := preview["preview_id"].(string); id != "" {
		body["preview_id"] = id
	}
	before := int64(0)
	if wait && !x.DryRun {
		s, _, err := getOpsStatus(ctx, x)
		if err != nil {
			return nil, err
		}
		before = s.revision()
	}
	var saved any
	sent, err := x.Send(ctx, Request{Method: http.MethodPut, Path: opsBase + "/maintenance", Body: body,
		Headers: map[string]string{"If-Match": fmt.Sprintf(`"%d"`, rec.Revision)}}, &saved)
	if err != nil {
		return nil, err
	}
	if !sent {
		return map[string]any{"preview": preview, "record": body}, nil
	}
	out := map[string]any{"saved": saved, "preview": preview}
	if wait {
		st, err := waitApplied(ctx, x, before, timeout)
		if err != nil {
			return nil, err
		}
		out["status"] = st
	}
	return out, nil
}

var pWait = Param{Name: "wait", Type: "boolean", Desc: "Wait until every enforcer has applied the change (ops status 'applied')"}
var pTimeout = Param{Name: "timeout_seconds", Type: "integer", Default: int64(180), Desc: "How long --wait waits"}

func opsCommands() []*Command {
	return []*Command{
		{
			Name: "ops.maintenance.get", Summary: "Show the maintenance window as saved",
			Help:     "Shows the saved maintenance record: off, warning (players are told) or hard (players are blocked), its schedule and text.",
			Examples: []string{"otomo ops maintenance get --env production"},
			MinRole:  "viewer", Idempotent: true,
			Run: func(ctx context.Context, x *Exec, _ Args) (any, error) {
				return getMaintenance(ctx, x)
			},
		},
		{
			Name: "ops.maintenance.set", Summary: "Turn maintenance on, schedule it, or change its text",
			Help: "Saves a maintenance window. mode warning tells players, mode hard blocks them (destructive: always confirmed). Fields you do not give keep their saved value. The window is previewed first, exactly as the admin UI does, and saved against the revision it read. Add --wait to return only when every enforcer has applied it.",
			Examples: []string{
				"otomo ops maintenance set --mode warning --title 'Maintenance at 10:00 UTC' --message 'About 30 minutes' --env production --yes",
				"otomo ops maintenance set --mode hard --starts-at 2026-11-08T10:00:00Z --ends-at 2026-11-08T10:30:00Z --env production --dry-run",
				"otomo ops maintenance set --mode hard --env staging --yes --wait"},
			MinRole: "live_ops", Write: true, Idempotent: true,
			DestructiveIf: func(in Args) bool { return in.String("mode") == "hard" },
			Params: []Param{
				{Name: "mode", Type: "string", Required: true, Enum: []string{"off", "warning", "hard"}, Desc: "off opens the game, warning tells players, hard blocks them"},
				{Name: "starts_at", Type: "string", Format: "date-time", Desc: "RFC 3339 start, or 'none' to clear"},
				{Name: "ends_at", Type: "string", Format: "date-time", Desc: "RFC 3339 end, or 'none' to clear"},
				{Name: "block_login", Type: "boolean", Desc: "Refuse new logins while it is on"},
				{Name: "warn_lead_seconds", Type: "integer", Desc: "How long before the start players are warned"},
				{Name: "exempt_classes", Type: "array", Items: "string", Desc: "Route classes that keep working during hard maintenance (admin for write classes)"},
				{Name: "title", Type: "string", Desc: "Title shown to players (in --locale)"},
				{Name: "message", Type: "string", Desc: "Message shown to players (in --locale)"},
				{Name: "locale", Type: "string", Default: "en", Desc: "Language of title and message; other languages are kept"},
				{Name: "reason", Type: "string", Desc: "Audit note (default: set via otomo CLI)"},
				pWait, pTimeout},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				rec, err := getMaintenance(ctx, x)
				if err != nil {
					return nil, err
				}
				rec.Mode = in.String("mode")
				for _, k := range []string{"starts_at", "ends_at"} {
					if !in.Has(k) {
						continue
					}
					v := in.String(k)
					var p *string
					if v != "" && v != "none" {
						if _, perr := time.Parse(time.RFC3339, v); perr != nil {
							return nil, Fail("usage", "%s must be RFC 3339 like 2026-11-08T10:00:00Z", k)
						}
						p = &v
					}
					if k == "starts_at" {
						rec.StartsAt = p
					} else {
						rec.EndsAt = p
					}
				}
				if in.Has("block_login") {
					rec.BlockLogin = in.Bool("block_login", false)
				}
				if in.Has("warn_lead_seconds") {
					rec.WarnLeadSeconds = in.Int("warn_lead_seconds", 0)
				}
				if in.Has("exempt_classes") {
					rec.ExemptClasses = stringList(in["exempt_classes"])
				}
				loc := in.String("locale")
				if in.Has("title") {
					rec.Title = setLocale(rec.Title, loc, in.String("title"))
				}
				if in.Has("message") {
					rec.Message = setLocale(rec.Message, loc, in.String("message"))
				}
				reason := in.String("reason")
				if reason == "" {
					reason = "set via otomo CLI"
				}
				return saveMaintenance(ctx, x, rec, reason, in.Bool("wait", false), time.Duration(in.Int("timeout_seconds", 180))*time.Second)
			},
		},
		{
			Name: "ops.maintenance.clear", Summary: "Turn maintenance off (open the game)",
			Help:     "Sets the mode to off and keeps the text for next time. Add --wait to return when every enforcer has applied it.",
			Examples: []string{"otomo ops maintenance clear --env production --yes --wait"},
			MinRole:  "live_ops", Write: true, Idempotent: true,
			Params: []Param{{Name: "reason", Type: "string", Desc: "Audit note"}, pWait, pTimeout},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				rec, err := getMaintenance(ctx, x)
				if err != nil {
					return nil, err
				}
				rec.Mode = "off"
				reason := in.String("reason")
				if reason == "" {
					reason = "cleared via otomo CLI"
				}
				return saveMaintenance(ctx, x, rec, reason, in.Bool("wait", false), time.Duration(in.Int("timeout_seconds", 180))*time.Second)
			},
		},
		{
			Name: "ops.status", Summary: "Show what the enforcers apply now, and whether a change has landed",
			Help:     "Shows the effective maintenance mode and whether every enforcer holds the latest change ('applied'). With --wait it polls until applied.",
			Examples: []string{"otomo ops status --env production", "otomo ops status --wait --timeout-seconds 120 --json"},
			MinRole:  "viewer", Idempotent: true,
			Params: []Param{pWait, pTimeout},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				if in.Bool("wait", false) {
					return waitApplied(ctx, x, -1, time.Duration(in.Int("timeout_seconds", 180))*time.Second)
				}
				_, raw, err := getOpsStatus(ctx, x)
				return raw, err
			},
		},
		{
			Name: "ops.update-gate.get", Summary: "Show the client update gate",
			Help:     "Shows the minimum client version per channel and platform, and what each channel's release currently says.",
			Examples: []string{"otomo ops update-gate get --env production"},
			MinRole:  "viewer", Idempotent: true,
			Run: func(ctx context.Context, x *Exec, _ Args) (any, error) {
				return x.GetRaw(ctx, opsBase+"/update-gate", nil)
			},
		},
		{
			Name: "ops.update-gate.set", Summary: "Set the minimum client version for a channel and platform",
			Help: "Adds or replaces one gate (channel + platform), keeping the others; or replaces the whole list with gates. enforce=true refuses older builds (players must update), false only tells them.",
			Examples: []string{
				"otomo ops update-gate set --channel live --platform android --min-version 1.4.0 --enforce --env production --yes",
				`otomo ops update-gate set --gates '[]' --env staging --yes`},
			MinRole: "live_ops", Write: true, Idempotent: true,
			DestructiveIf: func(in Args) bool { return in.Bool("enforce", false) || in.Has("gates") },
			Params: []Param{
				pChannel(false), {Name: "platform", Type: "string", Desc: "Platform name, for example android, ios, windows"},
				{Name: "min_version", Type: "string", Desc: "Minimum client version, for example 1.4.0"},
				{Name: "enforce", Type: "boolean", Desc: "Refuse older builds instead of only telling them"},
				{Name: "store_url", Type: "string", Desc: "Where players update"},
				{Name: "message", Type: "string", Desc: "Text shown to players (in --locale)"},
				{Name: "locale", Type: "string", Default: "en", Desc: "Language of message"},
				{Name: "remove", Type: "boolean", Desc: "Remove the gate for channel + platform instead"},
				{Name: "gates", Type: "array", Items: "object", Desc: "Replace the whole list (advanced)"},
				{Name: "reason", Type: "string", Desc: "Audit note"}},
			Run: func(ctx context.Context, x *Exec, in Args) (any, error) {
				var page struct {
					UpdateGate struct {
						Gates []map[string]any `json:"gates"`
					} `json:"update_gate"`
				}
				if err := x.Get(ctx, opsBase+"/update-gate", nil, &page); err != nil {
					return nil, err
				}
				gates := page.UpdateGate.Gates
				if in.Has("gates") {
					gates = nil
					for _, g := range in["gates"].([]any) {
						m, ok := g.(map[string]any)
						if !ok {
							return nil, Fail("usage", "every gate must be an object")
						}
						gates = append(gates, m)
					}
				} else {
					ch, pf := in.String("channel"), in.String("platform")
					if ch == "" || pf == "" {
						return nil, Fail("usage", "give --channel and --platform (or --gates)")
					}
					var kept []map[string]any
					var existing map[string]any
					for _, g := range gates {
						if g["channel"] == ch && g["platform"] == pf {
							existing = g
							continue
						}
						kept = append(kept, g)
					}
					gates = kept
					if !in.Bool("remove", false) {
						g := map[string]any{"channel": ch, "platform": pf, "min_version": "", "store_url": nil, "message": map[string]any{}, "enforce": false}
						for k, v := range existing {
							g[k] = v
						}
						if in.Has("min_version") {
							g["min_version"] = in.String("min_version")
						}
						if in.Has("enforce") {
							g["enforce"] = in.Bool("enforce", false)
						}
						if in.Has("store_url") {
							g["store_url"] = in.String("store_url")
						}
						if in.Has("message") {
							msg, _ := g["message"].(map[string]any)
							if msg == nil {
								msg = map[string]any{}
							}
							msg[in.String("locale")] = in.String("message")
							g["message"] = msg
						}
						if g["min_version"] == "" {
							return nil, Fail("usage", "a gate needs --min-version")
						}
						gates = append(gates, g)
					}
				}
				if gates == nil {
					gates = []map[string]any{}
				}
				body := map[string]any{"gates": gates}
				if r := in.String("reason"); r != "" {
					body["reason"] = r
				}
				var out any
				_, err := x.Send(ctx, Request{Method: http.MethodPut, Path: opsBase + "/update-gate", Body: body}, &out)
				if x.DryRun {
					return body, err
				}
				return out, err
			},
		},
	}
}

func setLocale(m map[string]string, loc, text string) map[string]string {
	if m == nil {
		m = map[string]string{}
	}
	if strings.TrimSpace(text) == "" {
		delete(m, loc)
	} else {
		m[loc] = text
	}
	return m
}
