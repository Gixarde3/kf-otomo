// Package clientgate is the update gate's contract and decision
// (design/25-ops-gates.md; design/23-update-gate.md): the client_update
// block a release carries, its validation with field paths, the minimum-version decision,
// and the 426 body.
//
// Config validates and previews with it, and every enforcer reaches it through
// gatepolicy.Evaluate. One copy of the code is what makes the preview equal what a blocked
// client receives.
//
// The package is pure: no clock reads, no logging, no globals written.
package clientgate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Request headers a client sends on every call (02-ops-gates §7).
const (
	HeaderVersion  = "X-Otomo-Client-Version"
	HeaderPlatform = "X-Otomo-Platform"
	HeaderLauncher = "X-Otomo-Launcher"
)

// Platforms is the closed platform vocabulary: operating systems, not products. A client
// that sends anything else resolves to "default".
var Platforms = []string{"default", "windows", "linux", "macos", "ios", "android", "web", "other"}

// Launchers is the closed launcher vocabulary.
var Launchers = []string{"standalone", "steam", "epic", "custom", "none"}

// ActionTypes are the button kinds: url opens action.url, store opens
// store_links[platform], steam runs steam://run/<appid>, none shows the message alone.
var ActionTypes = []string{"url", "store", "steam", "none"}

// Limits from 02-ops-gates §7.
const (
	maxURL      = 2048
	maxLocales  = 10
	maxMessage  = 500
	maxStoreLnk = 10
	maxSteamID  = 2147483647
)

var (
	versionRE = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	localeRE  = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
)

// Action is the button a gate offers.
type Action struct {
	Type string `json:"type"`
	URL  string `json:"url,omitempty"`
}

// ClientUpdate is the block a release carries. Every member is always written, with
// null or {} for an absent optional, so a client reads one shape.
type ClientUpdate struct {
	LatestVersion string            `json:"latest_version"`
	MinVersion    map[string]string `json:"min_version"`
	Launcher      string            `json:"launcher"`
	Action        Action            `json:"action"`
	Message       map[string]string `json:"message"`
	SupportURL    *string           `json:"support_url"`
	StoreLinks    map[string]string `json:"store_links"`
	SteamAppID    *int64            `json:"steam_appid"`
}

// FieldError names the JSON path that failed (02-ops-gates R9).
type FieldError struct {
	Field   string
	Message string
}

func (e *FieldError) Error() string { return e.Message }

func fieldErr(field, format string, args ...any) *FieldError {
	return &FieldError{Field: field, Message: fmt.Sprintf(format, args...)}
}

// Validate parses and checks a client_update block as a publish receives it. Unknown
// members are refused here (a typo must not publish silently), while Decode, the
// enforcers' reader, ignores them. The first failing field is reported.
func Validate(raw json.RawMessage) (*ClientUpdate, *FieldError) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var cu ClientUpdate
	if err := dec.Decode(&cu); err != nil {
		return nil, fieldErr("client_update", "client_update is not a valid block: %v", err)
	}
	if dec.More() {
		return nil, fieldErr("client_update", "client_update has trailing data")
	}
	if fe := cu.check(); fe != nil {
		return nil, fe
	}
	cu.normalise()
	return &cu, nil
}

func (cu *ClientUpdate) check() *FieldError {
	if !versionRE.MatchString(cu.LatestVersion) {
		return fieldErr("client_update.latest_version", "client_update.latest_version must be MAJOR.MINOR.PATCH")
	}
	if _, ok := cu.MinVersion["default"]; !ok {
		return fieldErr("client_update.min_version.default", "client_update.min_version.default is required")
	}
	for _, p := range sortedKeys(cu.MinVersion) {
		field := "client_update.min_version." + p
		if !slices.Contains(Platforms, p) {
			return fieldErr(field, "%s is not a platform (%s)", field, strings.Join(Platforms, ", "))
		}
		if !versionRE.MatchString(cu.MinVersion[p]) {
			return fieldErr(field, "%s must be MAJOR.MINOR.PATCH", field)
		}
		if Compare(cu.MinVersion[p], cu.LatestVersion) > 0 {
			return fieldErr(field, "%s is above client_update.latest_version", field)
		}
	}
	if !slices.Contains(Launchers, cu.Launcher) {
		return fieldErr("client_update.launcher", "client_update.launcher must be one of %s", strings.Join(Launchers, ", "))
	}
	switch cu.Action.Type {
	case "url":
		if fe := checkHTTPS("client_update.action.url", cu.Action.URL); fe != nil {
			return fe
		}
	case "steam":
		if cu.SteamAppID == nil || *cu.SteamAppID < 1 || *cu.SteamAppID > maxSteamID {
			return fieldErr("client_update.steam_appid", "client_update.steam_appid must be 1 to %d for a steam action", maxSteamID)
		}
		fallthrough
	case "store", "none":
		if cu.Action.URL != "" {
			return fieldErr("client_update.action.url", "client_update.action.url is only for a url action")
		}
	default:
		return fieldErr("client_update.action.type", "client_update.action.type must be one of %s", strings.Join(ActionTypes, ", "))
	}
	if _, ok := cu.Message["default"]; !ok {
		return fieldErr("client_update.message.default", "client_update.message.default is required")
	}
	if len(cu.Message) > maxLocales+1 {
		return fieldErr("client_update.message", "client_update.message has more than %d locales", maxLocales)
	}
	for _, loc := range sortedKeys(cu.Message) {
		field := "client_update.message." + loc
		if loc != "default" && !localeRE.MatchString(loc) {
			return fieldErr(field, "%s is not a BCP 47 language tag", field)
		}
		text := cu.Message[loc]
		if strings.TrimSpace(text) == "" || utf8.RuneCountInString(text) > maxMessage {
			return fieldErr(field, "%s must be 1 to %d characters", field, maxMessage)
		}
	}
	if cu.SupportURL != nil {
		if fe := checkHTTPS("client_update.support_url", *cu.SupportURL); fe != nil {
			return fe
		}
	}
	if len(cu.StoreLinks) > maxStoreLnk {
		return fieldErr("client_update.store_links", "client_update.store_links has more than %d entries", maxStoreLnk)
	}
	for _, p := range sortedKeys(cu.StoreLinks) {
		field := "client_update.store_links." + p
		if !slices.Contains(Platforms, p) {
			return fieldErr(field, "%s is not a platform (%s)", field, strings.Join(Platforms, ", "))
		}
		if fe := checkHTTPS(field, cu.StoreLinks[p]); fe != nil {
			return fe
		}
	}
	if cu.Action.Type == "store" && len(cu.StoreLinks) == 0 {
		return fieldErr("client_update.store_links", "client_update.store_links needs an entry for a store action")
	}
	return nil
}

func checkHTTPS(field, raw string) *FieldError {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || len(raw) > maxURL {
		return fieldErr(field, "%s must be an https URL of at most %d characters", field, maxURL)
	}
	return nil
}

// normalise gives every optional member its written form.
func (cu *ClientUpdate) normalise() {
	if cu.StoreLinks == nil {
		cu.StoreLinks = map[string]string{}
	}
}

// Canonical is the block's stored form: every member present, map keys sorted.
func (cu *ClientUpdate) Canonical() json.RawMessage {
	raw, err := json.Marshal(cu)
	if err != nil {
		// Only strings, maps of strings and an int64 pointer: Marshal cannot fail.
		panic(err)
	}
	return raw
}

// PreviewID is the token an update preview hands back and a publish that raises a minimum
// must return (06-admin-webui §7.6): a hash of the canonical block, the release's minimum
// and the base release it was previewed against, so editing any of them invalidates it.
// Config's preview and ops's (02-ops-gates §14) both mint it, and Config's publish checks
// it, so a preview from either is accepted.
func PreviewID(cu *ClientUpdate, minClientVersion string, baseReleaseID int64) string {
	var canonical []byte
	if cu != nil {
		canonical = cu.Canonical()
	}
	sum := sha256.Sum256([]byte(string(canonical) + "\n" + minClientVersion + "\n" + strconv.FormatInt(baseReleaseID, 10)))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// Decode reads a stored block leniently, as an enforcer does: unknown members are
// ignored (02-ops-gates R5). A JSON null or an empty input is no block.
func Decode(raw json.RawMessage) (*ClientUpdate, error) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var cu ClientUpdate
	if err := json.Unmarshal(raw, &cu); err != nil {
		return nil, err
	}
	cu.normalise()
	return &cu, nil
}

// Compare orders two MAJOR.MINOR.PATCH versions numerically: -1, 0 or 1. It assumes
// both match the grammar; a component that does not parse counts as 0.
func Compare(a, b string) int {
	ap, bp := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		var x, y uint64
		if i < len(ap) {
			x, _ = strconv.ParseUint(ap[i], 10, 64)
		}
		if i < len(bp) {
			y, _ = strconv.ParseUint(bp[i], 10, 64)
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// Raises reports whether next asks more of some client than prev does: a platform's
// effective minimum goes up, which locks players out. prevMin and nextMin are the
// releases' min_client_version, the default minimum when a release has no block
// (02-ops-gates R11). Raising is an admin act with a preview (design/23 UG-5, R15).
func Raises(prev *ClientUpdate, prevMin string, next *ClientUpdate, nextMin string) bool {
	for _, p := range Platforms {
		if Compare(Minimum(next, nextMin, p), Minimum(prev, prevMin, p)) > 0 {
			return true
		}
	}
	return false
}

// ChangesVersions reports whether next's minimums or latest version differ from prev's,
// which only an admin may change (02-ops-gates R14).
func ChangesVersions(prev, next *ClientUpdate) bool {
	switch {
	case prev == nil && next == nil:
		return false
	case prev == nil || next == nil:
		return true
	}
	if prev.LatestVersion != next.LatestVersion || len(prev.MinVersion) != len(next.MinVersion) {
		return true
	}
	for p, v := range next.MinVersion {
		if prev.MinVersion[p] != v {
			return true
		}
	}
	return false
}

// NormalisePlatform maps a client's X-Otomo-Platform onto the vocabulary; anything
// unknown is "default".
func NormalisePlatform(raw string) string {
	p := strings.ToLower(strings.TrimSpace(raw))
	if slices.Contains(Platforms, p) {
		return p
	}
	return "default"
}

// NormaliseLauncher maps X-Otomo-Launcher onto the vocabulary, for a bounded metric
// label; anything else is "unknown".
func NormaliseLauncher(raw string) string {
	l := strings.ToLower(strings.TrimSpace(raw))
	if slices.Contains(Launchers, l) {
		return l
	}
	return "unknown"
}

// Minimum is the minimum version for platform: the block's entry for it, else its
// default, else the release's min_client_version (R11: a release with no block still
// gates its default). "" means no gate.
func Minimum(cu *ClientUpdate, minClientVersion, platform string) string {
	if cu != nil {
		if v, ok := cu.MinVersion[platform]; ok {
			return v
		}
		return cu.MinVersion["default"]
	}
	return minClientVersion
}

// Policy is one channel's gate as an enforcer holds it: Patch's launcher document
// (02-ops-gates R50) parsed.
type Policy struct {
	Channel          string        `json:"channel"`
	ReleaseID        int64         `json:"release_id"`
	PublishedAt      string        `json:"published_at"`
	MinClientVersion string        `json:"min_client_version"`
	ClientUpdate     *ClientUpdate `json:"client_update"`
}

// ParseDocument reads Patch's /patch/v1/{channel}/client document.
func ParseDocument(raw []byte) (*Policy, error) {
	var doc struct {
		Channel          string          `json:"channel"`
		ReleaseID        int64           `json:"release_id"`
		PublishedAt      string          `json:"published_at"`
		MinClientVersion string          `json:"min_client_version"`
		ClientUpdate     json.RawMessage `json:"client_update"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	if doc.ReleaseID < 1 {
		return nil, errors.New("client document has no release_id")
	}
	cu, err := Decode(doc.ClientUpdate)
	if err != nil {
		return nil, fmt.Errorf("client document client_update: %w", err)
	}
	return &Policy{Channel: doc.Channel, ReleaseID: doc.ReleaseID, PublishedAt: doc.PublishedAt,
		MinClientVersion: doc.MinClientVersion, ClientUpdate: cu}, nil
}

// Facts are what a request says about the client.
type Facts struct {
	Version  string // X-Otomo-Client-Version, "" when absent
	Platform string // X-Otomo-Platform, raw
	Launcher string // X-Otomo-Launcher, raw
	Locale   string // Accept-Language, raw
}

// FactsFrom reads Facts from request headers.
func FactsFrom(h interface{ Get(string) string }) Facts {
	return Facts{Version: strings.TrimSpace(h.Get(HeaderVersion)), Platform: h.Get(HeaderPlatform),
		Launcher: h.Get(HeaderLauncher), Locale: h.Get("Accept-Language")}
}

// Results of a check, the values of the *_client_version_checks_total{result} metrics
// (02-ops-gates R39).
const (
	ResultCurrent   = "current"
	ResultOutdated  = "outdated"
	ResultMissing   = "missing"
	ResultInvalid   = "invalid"
	ResultUnchecked = "unchecked"
)

// Reasons in the 426 body's details.reason.
const (
	ReasonBelowMinimum   = "below_minimum"
	ReasonMissingVersion = "missing_version"
)

// Decision is the outcome of Decide.
type Decision struct {
	Result   string // one of the Result* values
	Reason   string // set when Result is outdated, missing or invalid
	Platform string // normalised
	Have     string // the version the client sent
	Minimum  string // the minimum for the platform, "" when there is no gate
}

// Blocked reports whether the client is below the gate: outdated, an unparsable version
// (counted as outdated, never as current), or no version at all.
func (d Decision) Blocked() bool {
	return d.Result == ResultOutdated || d.Result == ResultInvalid || d.Result == ResultMissing
}

// Decide compares a client with the policy. A nil policy is an unarmed enforcer and a
// policy with no minimum is no gate: both are unchecked or current, never blocked.
func Decide(p *Policy, f Facts) Decision {
	d := Decision{Platform: NormalisePlatform(f.Platform), Have: f.Version}
	if p == nil {
		d.Result = ResultUnchecked
		return d
	}
	d.Minimum = Minimum(p.ClientUpdate, p.MinClientVersion, d.Platform)
	switch {
	case d.Minimum == "":
		d.Result = ResultCurrent
	case f.Version == "":
		d.Result, d.Reason = ResultMissing, ReasonMissingVersion
	case !versionRE.MatchString(f.Version):
		d.Result, d.Reason = ResultInvalid, ReasonBelowMinimum
	case Compare(f.Version, d.Minimum) < 0:
		d.Result, d.Reason = ResultOutdated, ReasonBelowMinimum
	default:
		d.Result = ResultCurrent
	}
	return d
}

// Mode is GATE_ENFORCE_CLIENT_VERSION (02-ops-gates R59, R60).
type Mode string

const (
	ModeOff     Mode = "off"     // no check at all
	ModeWarn    Mode = "warn"    // check, count and log the 426 that would be sent, let it through
	ModeEnforce Mode = "enforce" // check and refuse
)

// ParseMode reads a mode; "" is off.
func ParseMode(raw string) (Mode, error) {
	switch m := Mode(strings.ToLower(strings.TrimSpace(raw))); m {
	case "", ModeOff:
		return ModeOff, nil
	case ModeWarn, ModeEnforce:
		return m, nil
	}
	return "", fmt.Errorf("%q is not off, warn or enforce", raw)
}

// Details is the 426 body's error.details (02-ops-gates §11.1).
type Details struct {
	Reason       string        `json:"reason"`
	Platform     string        `json:"platform"`
	Have         string        `json:"have"`
	Minimum      string        `json:"minimum"`
	Latest       string        `json:"latest"`
	ReleaseID    int64         `json:"release_id"`
	ClientUpdate *ClientUpdate `json:"client_update"`
}

// Outdated is a rendered 426: the error message and details, and whether a store action
// had to fall back to none because the platform has no store link (R12), which the
// enforcer counts.
type Outdated struct {
	Message  string
	Details  Details
	Unmapped bool
}

// Code is the 426 error code.
const Code = "client_outdated"

// Render builds the 426 for a blocked decision. The block is served as stored except
// that a store action with no link for the platform becomes none: a gate with a dead
// button is worse than one with no button.
func Render(d Decision, p *Policy, f Facts) Outdated {
	out := Outdated{Details: Details{Reason: d.Reason, Platform: d.Platform, Have: d.Have,
		Minimum: d.Minimum, Latest: d.Minimum}}
	if p != nil {
		out.Details.ReleaseID = p.ReleaseID
	}
	if p == nil || p.ClientUpdate == nil {
		out.Message = fmt.Sprintf("This build is no longer supported. Update to %s or newer.", d.Minimum)
		return out
	}
	cu := *p.ClientUpdate
	cu.StoreLinks = maps(cu.StoreLinks)
	if cu.Action.Type == "store" && cu.StoreLinks[d.Platform] == "" {
		cu.Action = Action{Type: "none"}
		out.Unmapped = true
	}
	out.Details.Latest = cu.LatestVersion
	out.Details.ClientUpdate = &cu
	out.Message = Localise(cu.Message, f.Locale)
	return out
}

func maps(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Localise picks the message for an Accept-Language header: the highest-q tag present in
// the map, matched exactly and then by its primary language, else "default" (R33).
func Localise(messages map[string]string, acceptLanguage string) string {
	type tag struct {
		name string
		q    float64
	}
	var tags []tag
	for _, part := range strings.Split(acceptLanguage, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if name == "" || name == "*" {
			continue
		}
		q := 1.0
		if v, ok := strings.CutPrefix(strings.TrimSpace(params), "q="); ok {
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				q = f
			}
		}
		if q > 0 {
			tags = append(tags, tag{name, q})
		}
	}
	slices.SortStableFunc(tags, func(a, b tag) int {
		switch {
		case a.q > b.q:
			return -1
		case a.q < b.q:
			return 1
		}
		return 0
	})
	for _, t := range tags {
		for _, candidate := range []string{t.name, strings.SplitN(t.name, "-", 2)[0]} {
			for k, v := range messages {
				if k != "default" && strings.EqualFold(k, candidate) {
					return v
				}
			}
		}
	}
	return messages["default"]
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
