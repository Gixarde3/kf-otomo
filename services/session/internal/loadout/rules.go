package loadout

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Namespace is the Config namespace that holds the loadout rules. Session reads it the way
// it reads session.rules: Patch serves the live release's Config documents on its
// internal listener, and Session never talks to Config itself.
const Namespace = "session.loadout"

// maxRulesBytes caps a rules document. Rules are a few schemas; anything near this is not
// one.
const maxRulesBytes = 1 << 20

// rulesDoc is the shape of the Namespace document:
//
//	{
//	  "active_version": 2,
//	  "lifetime_seconds": 7200,
//	  "ready_policy": "lock",
//	  "versions": { "1": { ...JSON Schema... }, "2": { ...JSON Schema... } }
//	}
//
// lifetime_seconds is optional. When it is set, a loadout that has not been saved for that
// long reads as empty and the next save starts again from revision 1; leave it out (or
// 0) and a loadout is kept until the player changes it. Each game chooses: a game where a
// loadout is a standing build leaves it out, one where players pick afresh for each
// session sets it to a little longer than a quick disconnect.
//
// ready_policy is also optional and says what a player's Ready means for their loadout:
// "free" (the default) lets them keep saving, and whatever is saved when the leader
// launches is what the match uses, so an edit that comes too late is simply not in the
// match; "lock" refuses a save from a player who is ready until they un-ready. A game
// picks the one that fits how its players choose.
//
// Each entry in versions is a JSON Schema (draft 2020-12) for a whole loadout document of
// that schema_version. Adding a version is adding an entry; dropping an old version once a
// release has passed is removing one. Neither touches Session's code.
type rulesDoc struct {
	ActiveVersion   int                        `json:"active_version"`
	LifetimeSeconds int                        `json:"lifetime_seconds"`
	ReadyPolicy     string                     `json:"ready_policy"`
	Versions        map[string]json.RawMessage `json:"versions"`
}

// The values of ready_policy.
const (
	// ReadyFree: a player's Ready does not stop them saving a loadout. The default.
	ReadyFree = "free"
	// ReadyLock: a player who is ready cannot save a loadout until they un-ready.
	ReadyLock = "lock"
)

// maxLifetimeSeconds bounds lifetime_seconds at a year: past that a game wants "never",
// and a typo such as an extra digit should fail loudly instead of quietly never expiring.
const maxLifetimeSeconds = 366 * 24 * 60 * 60

// Rules is the loadout rules in force: one compiled schema per schema version the game
// still accepts, and which of them new documents should use. A Rules never changes after
// ParseRules returns it, so it is safe to share between requests.
type Rules struct {
	active      int
	lifetime    time.Duration
	readyPolicy string
	schemas     map[int]*jsonschema.Schema
}

// Active is the schema version new loadouts should be written in.
func (r *Rules) Active() int { return r.active }

// Lifetime is how long a loadout survives without being saved. Zero means it never
// expires.
func (r *Rules) Lifetime() time.Duration { return r.lifetime }

// ReadyPolicy is ReadyFree or ReadyLock.
func (r *Rules) ReadyPolicy() string { return r.readyPolicy }

// Versions lists every schema version the rules accept, lowest first. A version that is
// not listed is unknown.
func (r *Rules) Versions() []int {
	out := make([]int, 0, len(r.schemas))
	for v := range r.schemas {
		out = append(out, v)
	}
	sort.Ints(out)
	return out
}

// ParseRules turns the Namespace document into Rules. It refuses a document that is not
// the shape above, names a version badly, has an active_version it does not define, or
// holds a schema that does not compile, so a rules document either works as a whole or is
// not used at all.
func ParseRules(raw []byte) (*Rules, error) {
	if len(raw) > maxRulesBytes {
		return nil, fmt.Errorf("the loadout rules are larger than %d bytes", maxRulesBytes)
	}
	// IsValid rejects duplicate member names and invalid UTF-8, both of which a plain
	// Unmarshal lets through.
	if !jsontext.Value(raw).IsValid() {
		return nil, errors.New("the loadout rules are not valid JSON")
	}
	var doc rulesDoc
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // a misspelt member should fail loudly, not be ignored
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("the loadout rules do not have the expected shape: %w", err)
	}
	if len(doc.Versions) == 0 {
		return nil, errors.New("the loadout rules define no versions")
	}
	readyPolicy := doc.ReadyPolicy
	switch readyPolicy {
	case "":
		readyPolicy = ReadyFree
	case ReadyFree, ReadyLock:
	default:
		return nil, fmt.Errorf("ready_policy %q is not one of %q or %q", readyPolicy, ReadyFree, ReadyLock)
	}
	if doc.LifetimeSeconds < 0 || doc.LifetimeSeconds > maxLifetimeSeconds {
		return nil, fmt.Errorf("lifetime_seconds %d is outside 0 to %d (0 means a loadout never expires)",
			doc.LifetimeSeconds, maxLifetimeSeconds)
	}

	keys := make([]string, 0, len(doc.Versions))
	for k := range doc.Versions {
		keys = append(keys, k)
	}
	sort.Strings(keys) // so the first error reported is always the same one

	schemas := make(map[int]*jsonschema.Schema, len(keys))
	for _, k := range keys {
		v, err := strconv.Atoi(k)
		if err != nil || v < 1 || strconv.Itoa(v) != k {
			return nil, fmt.Errorf("version %q: a version is a whole number from 1, written without leading zeros", k)
		}
		s, err := compileVersion(v, doc.Versions[k])
		if err != nil {
			return nil, fmt.Errorf("version %d: %w", v, err)
		}
		schemas[v] = s
	}
	if _, ok := schemas[doc.ActiveVersion]; !ok {
		return nil, fmt.Errorf("active_version %d is not one of the defined versions", doc.ActiveVersion)
	}
	return &Rules{
		active:      doc.ActiveVersion,
		lifetime:    time.Duration(doc.LifetimeSeconds) * time.Second,
		readyPolicy: readyPolicy,
		schemas:     schemas,
	}, nil
}

// denyLoader is the compiler's URLLoader. Every external reference is an error, so a rules
// document cannot make Session read a local file or fetch a URL while compiling; only the
// library's built-in meta-schemas resolve. Config's schema compiler does the same.
type denyLoader struct{}

func (denyLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("reference to %q is not allowed", url)
}

// compileVersion compiles one version's JSON Schema.
func compileVersion(version int, raw json.RawMessage) (*jsonschema.Schema, error) {
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("the schema is not valid JSON: %w", err)
	}
	if _, ok := doc.(map[string]any); !ok {
		return nil, errors.New("a schema must be a JSON object")
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	c.UseLoader(denyLoader{})
	url := fmt.Sprintf("urn:session:loadout:v%d", version)
	if err := c.AddResource(url, doc); err != nil {
		return nil, fmt.Errorf("add schema: %w", err)
	}
	s, err := c.Compile(url)
	if err != nil {
		return nil, fmt.Errorf("the schema does not compile: %w", err)
	}
	return s, nil
}
