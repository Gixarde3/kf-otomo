package ingest

import (
	"encoding/json"
	"strings"
	"unicode/utf8"

	"github.com/otomo-live/otomo/services/telemetry/internal/fingerprint"
	"github.com/otomo-live/otomo/services/telemetry/internal/scrub"
)

// Bounds on a crash report. The frame and breadcrumb counts are truncated, not refused: a stack
// overflow has thousands of frames and the top few are the useful ones.
const (
	MaxCrashDepth   = 4
	MaxTypeRunes    = 200
	MaxMessageRunes = 1000
	MaxFrames       = 64
	MaxFrameRunes   = 300
	MaxBreadcrumbs  = 50
	MaxCrumbRunes   = 200
)

// Crash kinds.
const (
	KindException = "exception"
	KindCrash     = "crash"
	KindError     = "error"
)

// CrashReport is a validated, scrubbed crash report. Its JSON form is what is stored (at most
// MaxStoredBytes), so every field here is a client string that has been through scrub.
type CrashReport struct {
	Kind          string   `json:"kind"`
	Type          string   `json:"type"`
	Message       string   `json:"message"`
	Frames        []string `json:"frames"`
	ClientVersion string   `json:"client_version"`
	ReleaseID     string   `json:"release_id,omitempty"`
	OS            string   `json:"os,omitempty"`
	GPU           string   `json:"gpu,omitempty"`
	SessionID     string   `json:"session_id,omitempty"`
	DirtyShutdown bool     `json:"dirty_shutdown,omitempty"`
	Breadcrumbs   []string `json:"breadcrumbs,omitempty"`
}

// MaxStoredBytes is the cap on one stored event's JSON.
const MaxStoredBytes = 20 << 10

// Fingerprint groups the report.
func (c *CrashReport) Fingerprint() fingerprint.Result {
	return fingerprint.Of(c.Type, c.Frames)
}

// ParseCrash validates the report part of a crash upload.
func ParseCrash(body []byte) (*CrashReport, error) {
	if err := CheckJSONObject(body, MaxCrashDepth); err != nil {
		return nil, err
	}
	var in struct {
		V             int      `json:"v"`
		Kind          string   `json:"kind"`
		Type          string   `json:"type"`
		Message       string   `json:"message"`
		Frames        []string `json:"frames"`
		ClientVersion string   `json:"client_version"`
		ReleaseID     string   `json:"release_id"`
		OS            string   `json:"os"`
		GPU           string   `json:"gpu"`
		SessionID     string   `json:"session_id"`
		DirtyShutdown bool     `json:"dirty_shutdown"`
		Breadcrumbs   []string `json:"breadcrumbs"`
	}
	if err := decodeLoose(body, &in); err != nil {
		return nil, bad("invalid_json", "the report is not valid: %s", shortErr(err))
	}
	if in.V != 1 {
		return nil, bad("unsupported_version", "v must be 1")
	}
	switch in.Kind {
	case KindException, KindCrash, KindError:
	default:
		return nil, bad("invalid_kind", "kind must be exception, crash or error")
	}
	if !versionPattern.MatchString(in.ClientVersion) {
		return nil, bad("invalid_client_version", "client_version is required and must be a version string")
	}
	if in.ReleaseID != "" && !releasePattern.MatchString(in.ReleaseID) {
		in.ReleaseID = "" // a cosmetic field: an odd spelling must not cost the report
	}
	out := &CrashReport{Kind: in.Kind, ClientVersion: in.ClientVersion, ReleaseID: in.ReleaseID, DirtyShutdown: in.DirtyShutdown}

	if in.Type == "" {
		return nil, bad("invalid_type", "type is required")
	}
	t, ok := bounded(in.Type, MaxTypeRunes, true)
	if !ok {
		return nil, bad("invalid_type", "type has a control character or is not text")
	}
	out.Type = t

	msg, ok := bounded(in.Message, MaxMessageRunes, false)
	if !ok {
		return nil, bad("invalid_message", "message has a control character or is not text")
	}
	out.Message = msg

	var good bool
	if out.OS, good = label(in.OS); !good {
		return nil, bad("invalid_os", "os is not short single-line text")
	}
	if out.GPU, good = label(in.GPU); !good {
		return nil, bad("invalid_gpu", "gpu is not short single-line text")
	}
	if in.SessionID != "" {
		sid, ok := canonicalUUID(in.SessionID)
		if !ok {
			return nil, bad("invalid_session_id", "session_id must be a UUID")
		}
		out.SessionID = sid
	}

	frames := in.Frames
	if len(frames) > MaxFrames {
		frames = frames[:MaxFrames]
	}
	for _, f := range frames {
		s, ok := bounded(f, MaxFrameRunes, true)
		if !ok {
			return nil, bad("invalid_frame", "a frame has a control character or is not text")
		}
		out.Frames = append(out.Frames, s)
	}
	if out.Frames == nil {
		out.Frames = []string{}
	}

	crumbs := in.Breadcrumbs
	if len(crumbs) > MaxBreadcrumbs {
		crumbs = crumbs[len(crumbs)-MaxBreadcrumbs:] // the newest are the ones nearest the crash
	}
	for _, c := range crumbs {
		s, ok := bounded(c, MaxCrumbRunes, true)
		if !ok {
			return nil, bad("invalid_breadcrumb", "a breadcrumb has a control character or is not text")
		}
		out.Breadcrumbs = append(out.Breadcrumbs, s)
	}
	return out, nil
}

// bounded validates s, scrubs it and only then truncates it to max runes. The order matters: cut first and
// a token or a path that straddles the boundary leaves a fragment too short for any rule to recognise,
// and the fragment is what is stored. single forbids newlines and tabs as well as the other control
// characters.
func bounded(s string, max int, single bool) (string, bool) {
	if !utf8.ValidString(s) {
		return "", false
	}
	if single {
		if !scrub.Strict(s) {
			return "", false
		}
	} else if !scrub.ControlFree(s) {
		return "", false
	}
	s = scrub.Text(s)
	if utf8.RuneCountInString(s) > max {
		r := []rune(s)
		s = string(r[:max])
	}
	return strings.TrimSpace(s), true
}

// Marshal returns the report's stored JSON, shrunk to fit MaxStoredBytes. The order of what goes
// first is the order of how little a staff member loses: breadcrumbs, then deep frames, then the
// message tail.
func (c *CrashReport) Marshal() ([]byte, error) {
	cp := *c
	steps := []func(*CrashReport){
		func(*CrashReport) {},
		func(r *CrashReport) { r.Breadcrumbs = tail(r.Breadcrumbs, 10) },
		func(r *CrashReport) { r.Frames = head(r.Frames, 24) },
		func(r *CrashReport) { r.Message = truncRunes(r.Message, 300) },
		func(r *CrashReport) { r.Breadcrumbs = nil; r.Frames = head(r.Frames, 8) },
		func(r *CrashReport) { r.Message = truncRunes(r.Message, 100); r.Frames = head(r.Frames, 3) },
	}
	var last []byte
	for _, step := range steps {
		step(&cp)
		b, err := json.Marshal(&cp)
		if err != nil {
			return nil, err
		}
		last = b
		if len(b) <= MaxStoredBytes {
			return b, nil
		}
	}
	return last[:0], errTooBig
}

var errTooBig = &Error{Status: 400, Code: "report_too_large", Message: "the report cannot be reduced to the stored size"}

func head(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func tail(s []string, n int) []string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func truncRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
