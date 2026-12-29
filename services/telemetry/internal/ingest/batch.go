// Package ingest turns hostile client JSON into small, validated, scrubbed values.
//
// Nothing here touches a database, a file or the network, which is what makes it testable against the
// inputs that matter: the oversized body, the deeply nested one, the control character, the type that is
// almost right. Every function returns either a value that is safe to store or an error the handler maps
// to a 4xx; nothing a client sent reaches the store except through one of these.
//
// Two levels of failure, deliberately. A body that is not one JSON object, is too deep, claims the wrong
// version or holds too many events is refused whole (400): it is not a well-behaved client. A single
// event that fails validation is dropped and counted while the rest of the batch is kept: a newer SDK
// that sends a field this version does not know must not lose the whole batch to it.
package ingest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"uuid"

	"github.com/otomo-live/otomo/services/telemetry/internal/schema"
	"github.com/otomo-live/otomo/services/telemetry/internal/scrub"
)

// Drop reasons, the closed label set of telemetry_events_dropped_total.
const (
	DropInvalid      = "invalid"       // a field is missing, malformed, out of range or has a control character
	DropUnknownEvent = "unknown_event" // a gameplay event whose name is not in the allow-list
	DropUnknownKind  = "unknown_kind"  // an event kind this version does not know
	DropDuplicate    = "duplicate"     // a second session_start or session_end in one batch
	DropOrphan       = "orphan_end"    // a session_end for a session the service has no start for
)

// Error is a refusal of a whole request. Code is the COM-5 code.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func bad(code, format string, args ...any) *Error {
	return &Error{Status: 400, Code: code, Message: fmt.Sprintf(format, args...)}
}

// Bounds shared by the batch and crash parsers.
const (
	MaxBatchDepth  = 6
	MaxVersionLen  = 32
	MaxLabelRunes  = 96
	maxRawPropKeys = 16
)

var (
	versionPattern    = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,31}$`)
	releasePattern    = regexp.MustCompile(`^[0-9A-Za-z._:+/-]{1,64}$`)
	resolutionPattern = regexp.MustCompile(`^[0-9]{3,5}x[0-9]{3,5}$`)
	localePattern     = regexp.MustCompile(`^[A-Za-z]{2,3}(?:[-_][A-Za-z0-9]{2,8}){0,2}$`)
)

// SessionStart is a validated session_start event.
type SessionStart struct {
	ClientVersion string
	ReleaseID     string
	OS            string // scrubbed, as the client wrote it
	CPU           string
	GPU           string
	VRAMMB        int
	RAMMB         int
	Resolution    string
	Locale        string
}

// DeviceHash identifies a hardware profile for deduplication. It covers exactly the fields a profile
// holds, so two sessions on one machine share a row.
func (s SessionStart) DeviceHash() string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%d\x00%d\x00%s", s.OS, s.CPU, s.GPU, s.VRAMMB, s.RAMMB, s.Resolution)
	return hex.EncodeToString(h.Sum(nil))
}

// OSBucket and GPUVendor are the low-cardinality labels the daily rollup is keyed on.
func (s SessionStart) OSBucket() string  { return OSBucket(s.OS) }
func (s SessionStart) GPUVendor() string { return GPUVendor(s.GPU) }

// Pct holds latency or frame-time percentiles. A nil pointer is "not reported".
type Pct struct{ P50, P95, P99 float64 }

// SessionEnd is a validated session_end event.
type SessionEnd struct {
	LengthS    int
	Frame      *Pct
	HitchCount int
	BootMS     *int
	PatchMS    *int
	MatchMS    *int
	RTT        *Pct // P99 unused
	LossPct    *float64
}

// Event is a validated gameplay event: a declared name and the props that passed their declaration.
type Event struct {
	Name  string
	Props map[string]schema.Value
}

// Batch is the validated content of one POST. It carries the session id and only what passed.
type Batch struct {
	SessionID string
	Start     *SessionStart
	End       *SessionEnd
	Events    []Event
	Accepted  int
	Dropped   map[string]int // by reason
}

// DroppedTotal sums Dropped.
func (b *Batch) DroppedTotal() int {
	n := 0
	for _, v := range b.Dropped {
		n += v
	}
	return n
}

func (b *Batch) drop(reason string) {
	if b.Dropped == nil {
		b.Dropped = map[string]int{}
	}
	b.Dropped[reason]++
}

// ParseBatch validates one batch body. maxEvents bounds the events array.
func ParseBatch(body []byte, sch *schema.Schema, maxEvents int) (*Batch, error) {
	if err := CheckJSONObject(body, MaxBatchDepth); err != nil {
		return nil, err
	}
	var env struct {
		V         int               `json:"v"`
		SessionID string            `json:"session_id"`
		Events    []json.RawMessage `json:"events"`
	}
	if err := decodeLoose(body, &env); err != nil {
		return nil, bad("invalid_json", "the body is not a valid batch: %s", shortErr(err))
	}
	if env.V != 1 {
		return nil, bad("unsupported_version", "v must be 1")
	}
	sid, ok := canonicalUUID(env.SessionID)
	if !ok {
		return nil, bad("invalid_session_id", "session_id must be a UUID")
	}
	if len(env.Events) > maxEvents {
		return nil, bad("too_many_events", "a batch holds at most %d events, got %d", maxEvents, len(env.Events))
	}

	b := &Batch{SessionID: sid}
	for _, raw := range env.Events {
		var head struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			b.drop(DropInvalid)
			continue
		}
		switch head.Kind {
		case "session_start":
			if b.Start != nil {
				b.drop(DropDuplicate)
				continue
			}
			s, ok := parseStart(raw)
			if !ok {
				b.drop(DropInvalid)
				continue
			}
			b.Start = s
			b.Accepted++
		case "session_end":
			if b.End != nil {
				b.drop(DropDuplicate)
				continue
			}
			e, ok := parseEnd(raw)
			if !ok {
				b.drop(DropInvalid)
				continue
			}
			b.End = e
			b.Accepted++
		case "event":
			ev, reason := parseEvent(raw, sch)
			if reason != "" {
				b.drop(reason)
				continue
			}
			b.Events = append(b.Events, ev)
			b.Accepted++
		default:
			b.drop(DropUnknownKind)
		}
	}
	return b, nil
}

func parseStart(raw json.RawMessage) (*SessionStart, bool) {
	var in struct {
		ClientVersion string `json:"client_version"`
		ReleaseID     string `json:"release_id"`
		OS            string `json:"os"`
		CPU           string `json:"cpu"`
		GPU           string `json:"gpu"`
		VRAMMB        *int   `json:"vram_mb"`
		RAMMB         *int   `json:"ram_mb"`
		Resolution    string `json:"resolution"`
		Locale        string `json:"locale"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, false
	}
	if !versionPattern.MatchString(in.ClientVersion) {
		return nil, false
	}
	if in.ReleaseID != "" && !releasePattern.MatchString(in.ReleaseID) {
		in.ReleaseID = "" // a cosmetic field: an odd spelling must not cost the whole event
	}
	if in.Resolution != "" && !resolutionPattern.MatchString(in.Resolution) {
		return nil, false
	}
	if in.Locale != "" && (len(in.Locale) > 16 || !localePattern.MatchString(in.Locale)) {
		return nil, false
	}
	out := &SessionStart{ClientVersion: in.ClientVersion, ReleaseID: in.ReleaseID, Resolution: in.Resolution, Locale: in.Locale}
	var ok bool
	if out.OS, ok = label(in.OS); !ok {
		return nil, false
	}
	if out.CPU, ok = label(in.CPU); !ok {
		return nil, false
	}
	if out.GPU, ok = label(in.GPU); !ok {
		return nil, false
	}
	if in.VRAMMB != nil {
		if *in.VRAMMB < 0 || *in.VRAMMB > 1<<20 {
			return nil, false
		}
		out.VRAMMB = *in.VRAMMB
	}
	if in.RAMMB != nil {
		if *in.RAMMB < 0 || *in.RAMMB > 1<<20 {
			return nil, false
		}
		out.RAMMB = *in.RAMMB
	}
	return out, true
}

func parseEnd(raw json.RawMessage) (*SessionEnd, bool) {
	var in struct {
		LengthS    *int `json:"length_s"`
		HitchCount *int `json:"hitch_count"`
		Frame      *struct {
			P50 *float64 `json:"p50"`
			P95 *float64 `json:"p95"`
			P99 *float64 `json:"p99"`
		} `json:"frame_ms"`
		Load *struct {
			Boot  *int `json:"boot"`
			Patch *int `json:"patch"`
			Match *int `json:"match"`
		} `json:"load_ms"`
		RTT *struct {
			P50 *float64 `json:"p50"`
			P95 *float64 `json:"p95"`
		} `json:"rtt_ms"`
		LossPct *float64 `json:"loss_pct"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return nil, false
	}
	if in.LengthS == nil || *in.LengthS < 0 || *in.LengthS > 604800 {
		return nil, false
	}
	out := &SessionEnd{LengthS: *in.LengthS}
	if in.HitchCount != nil {
		if *in.HitchCount < 0 || *in.HitchCount > 1_000_000 {
			return nil, false
		}
		out.HitchCount = *in.HitchCount
	}
	// A timing of exactly zero means "not measured" (the SDK sends integers and cannot say "absent"; no
	// frame, load or round trip takes zero time), so it is kept out of the averages rather than pulling them down.
	if f := in.Frame; f != nil {
		if f.P50 == nil || f.P95 == nil || f.P99 == nil || !inRange(0, 60000, *f.P50, *f.P95, *f.P99) {
			return nil, false
		}
		if *f.P50 != 0 || *f.P95 != 0 || *f.P99 != 0 {
			out.Frame = &Pct{P50: *f.P50, P95: *f.P95, P99: *f.P99}
		}
	}
	if l := in.Load; l != nil {
		for _, p := range []struct {
			in  *int
			out **int
		}{{l.Boot, &out.BootMS}, {l.Patch, &out.PatchMS}, {l.Match, &out.MatchMS}} {
			if p.in == nil {
				continue
			}
			if *p.in < 0 || *p.in > 3_600_000 {
				return nil, false
			}
			if *p.in == 0 {
				continue
			}
			v := *p.in
			*p.out = &v
		}
	}
	if r := in.RTT; r != nil {
		if r.P50 == nil || r.P95 == nil || !inRange(0, 60000, *r.P50, *r.P95) {
			return nil, false
		}
		if *r.P50 != 0 || *r.P95 != 0 {
			out.RTT = &Pct{P50: *r.P50, P95: *r.P95}
		}
	}
	if in.LossPct != nil {
		if !inRange(0, 100, *in.LossPct) {
			return nil, false
		}
		v := *in.LossPct
		out.LossPct = &v
	}
	return out, true
}

func parseEvent(raw json.RawMessage, sch *schema.Schema) (Event, string) {
	var in struct {
		Name  string                     `json:"name"`
		Props map[string]json.RawMessage `json:"props"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return Event{}, DropInvalid
	}
	if !schema.NamePattern.MatchString(in.Name) {
		return Event{}, DropInvalid
	}
	if !sch.Allowed(in.Name) {
		return Event{}, DropUnknownEvent
	}
	if len(in.Props) > maxRawPropKeys {
		return Event{}, DropInvalid
	}
	kept, _ := sch.Filter(in.Name, in.Props)
	return Event{Name: in.Name, Props: kept}, ""
}

// --- shared helpers ---------------------------------------------------------------------------

// CheckJSONObject refuses a body that is not exactly one JSON object, or nests deeper than maxDepth.
// It runs before any decoding because encoding/json's own depth limit is 10000, which is a lot of
// stack for a body of 64 KiB of open brackets.
func CheckJSONObject(body []byte, maxDepth int) *Error {
	i := 0
	for i < len(body) && (body[i] == ' ' || body[i] == '\t' || body[i] == '\n' || body[i] == '\r') {
		i++
	}
	if i >= len(body) || body[i] != '{' {
		return bad("invalid_json", "the body must be one JSON object")
	}
	depth := 0
	inStr, esc := false, false
	for _, c := range body {
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{', '[':
			depth++
			if depth > maxDepth {
				return bad("too_deep", "the JSON nests deeper than %d levels", maxDepth)
			}
		case '}', ']':
			depth--
		}
	}
	return nil
}

// decodeLoose decodes one JSON value, ignoring fields v does not declare (so a newer client can add
// fields), and refuses trailing data.
func decodeLoose(body []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after the JSON object")
	}
	return nil
}

func shortErr(err error) string {
	s := err.Error()
	if len(s) > 120 {
		s = s[:120]
	}
	return scrub.SanitizeLog(s)
}

func canonicalUUID(s string) (string, bool) {
	if len(s) != 36 {
		return "", false
	}
	u, err := uuid.Parse(s)
	if err != nil {
		return "", false
	}
	return strings.ToLower(u.String()), true
}

// label validates and scrubs a short descriptive string. Empty is fine.
func label(s string) (string, bool) {
	if s == "" {
		return "", true
	}
	if utf8.RuneCountInString(s) > MaxLabelRunes || len(s) > 4*MaxLabelRunes || !scrub.Strict(s) {
		return "", false
	}
	return strings.TrimSpace(scrub.Label(s)), true
}

func inRange(lo, hi float64, vs ...float64) bool {
	for _, v := range vs {
		if !(v >= lo && v <= hi) { // also false for NaN
			return false
		}
	}
	return true
}

// OSBucket reduces an OS description to a family and a major version ("windows 11", "linux",
// "macos 14"): few enough values that a rollup keyed on it stays small.
func OSBucket(os string) string {
	f := strings.Fields(strings.ToLower(os))
	if len(f) == 0 {
		return "unknown"
	}
	family := f[0]
	switch {
	case strings.HasPrefix(family, "win"):
		family = "windows"
	case strings.HasPrefix(family, "mac"), family == "darwin", family == "osx":
		family = "macos"
	case family == "android", family == "ios", family == "ipados", family == "linux", family == "freebsd", family == "chromeos":
	default:
		if strings.Contains(strings.ToLower(os), "linux") {
			return "linux" // a distribution's own version number is not an OS major version
		} else {
			return "other"
		}
	}
	if len(f) > 1 && f[1] != "" && f[1][0] >= '0' && f[1][0] <= '9' {
		major := f[1]
		if i := strings.IndexByte(major, '.'); i > 0 {
			major = major[:i]
		}
		if isMajor(major) { // a number of up to three digits and nothing else: "9zzz" is not a version
			return family + " " + major
		}
	}
	return family
}

// GPUVendor maps a GPU description onto a small closed set.
func GPUVendor(gpu string) string {
	g := strings.ToLower(gpu)
	switch {
	case g == "":
		return "unknown"
	case containsAny(g, "nvidia", "geforce", "quadro", "rtx", "gtx"):
		return "nvidia"
	case containsAny(g, "radeon", "amd", "ati ", "firepro"):
		return "amd"
	case containsAny(g, "intel", "iris", "uhd graphics", "hd graphics", "arc "):
		return "intel"
	case containsAny(g, "apple", " m1", " m2", " m3", " m4"):
		return "apple"
	case containsAny(g, "adreno", "qualcomm"):
		return "qualcomm"
	case containsAny(g, "mali", "arm "):
		return "arm"
	case containsAny(g, "llvmpipe", "swiftshader", "basic render", "software", "microsoft basic"):
		return "software"
	}
	return "other"
}

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

func isMajor(s string) bool {
	if s == "" || len(s) > 3 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
