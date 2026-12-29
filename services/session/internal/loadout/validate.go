package loadout

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// MaxDocumentBytes is the largest loadout Session accepts, whatever a game's schema allows.
// Otomo owns this limit, not the game: a schema cannot be trusted to bound a document that
// ends up in every player's row, in the cache and in the game server's memory.
const MaxDocumentBytes = 64 << 10

// ErrTooLarge: the document is larger than MaxDocumentBytes.
var ErrTooLarge = fmt.Errorf("loadout: the document is larger than %d bytes", MaxDocumentBytes)

// Issue is one thing wrong with a document: where, as an RFC 6901 JSON pointer ("" is the
// whole document, "/slots/primary" one slot), and what. The pointer lets a client put the
// message next to the field. It is the same shape as Config's schema issues.
type Issue struct {
	Pointer string `json:"pointer"`
	Message string `json:"message"`
}

// InvalidError is a document that does not follow the schema for its version. Issues lists
// every failure found, ordered by pointer.
type InvalidError struct {
	Issues []Issue
}

func (e *InvalidError) Error() string {
	first := e.Issues[0]
	where := first.Pointer
	if where == "" {
		where = "(document)"
	}
	return fmt.Sprintf("loadout: invalid document, %d problem(s); first: %s %s", len(e.Issues), where, first.Message)
}

// UnknownVersionError is a document whose schema_version the rules do not define. Known
// lists the versions that are accepted, so a client can see what to move to.
type UnknownVersionError struct {
	Version int
	Known   []int
}

func (e *UnknownVersionError) Error() string {
	return fmt.Sprintf("loadout: schema version %d is not known; known versions: %v", e.Version, e.Known)
}

// invalid builds an InvalidError with a single issue.
func invalid(at, msg string) error {
	return &InvalidError{Issues: []Issue{{Pointer: at, Message: msg}}}
}

// parseDocument checks everything that can be checked without the rules: the size, that it
// is one JSON object, and that it names its schema version as a whole number. It returns
// the decoded document, in the form the schema library validates, and the version.
func parseDocument(doc []byte) (any, int, error) {
	if len(doc) > MaxDocumentBytes {
		return nil, 0, ErrTooLarge
	}
	// IsValid rejects duplicate member names and invalid UTF-8; either could make two
	// readers of the same bytes disagree about what the document says.
	if !jsontext.Value(doc).IsValid() {
		return nil, 0, invalid("", "the document is not valid JSON (duplicate member names and invalid UTF-8 are refused)")
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(doc))
	if err != nil {
		return nil, 0, invalid("", "the document is not valid JSON")
	}
	obj, ok := inst.(map[string]any)
	if !ok {
		return nil, 0, invalid("", "the document must be a JSON object")
	}
	// Session owns "revision": the store writes it into every stored document and never
	// trusts the one a caller sends, so validation does not see it. A game's schema
	// therefore need not declare the member or leave a hole for it, and a document read
	// back from GET and saved again still passes a schema that closes itself.
	delete(obj, "revision")
	raw, ok := obj["schema_version"]
	if !ok {
		return nil, 0, invalid("/schema_version", "is required")
	}
	n, ok := raw.(json.Number)
	if !ok {
		return nil, 0, invalid("/schema_version", "must be a whole number")
	}
	v, err := strconv.Atoi(n.String())
	if err != nil {
		return nil, 0, invalid("/schema_version", "must be a whole number")
	}
	return inst, v, nil
}

// Validate checks doc against the schema for the version it names and returns nil when it
// follows it. Otherwise the error is one of:
//
//   - ErrTooLarge;
//   - *InvalidError, with every failure and where it is, for a document that is not JSON,
//     not an object, has no whole-number schema_version, or breaks its version's schema;
//   - *UnknownVersionError, when the rules do not define the version.
func (r *Rules) Validate(doc []byte) error {
	inst, version, err := parseDocument(doc)
	if err != nil {
		return err
	}
	return r.check(inst, version)
}

// check validates an already decoded document against its version's schema.
func (r *Rules) check(inst any, version int) error {
	s, ok := r.schemas[version]
	if !ok {
		return &UnknownVersionError{Version: version, Known: r.Versions()}
	}
	err := s.Validate(inst)
	if err == nil {
		return nil
	}
	issues := issuesOf(err)
	if len(issues) == 0 {
		// Not a verdict on the document: something went wrong inside the validator.
		return fmt.Errorf("loadout: validate: %w", err)
	}
	return &InvalidError{Issues: issues}
}

var printer = message.NewPrinter(language.English)

// issuesOf flattens a validation error into its leaf failures. The library nests every
// cause under a generic headline, so the leaves are where the location is. The result is
// ordered by pointer and has no repeats, so the same document always gets the same answer.
func issuesOf(err error) []Issue {
	var ve *jsonschema.ValidationError
	if !errors.As(err, &ve) {
		return nil
	}
	var out []Issue
	var walk func(*jsonschema.ValidationError)
	walk = func(e *jsonschema.ValidationError) {
		if len(e.Causes) == 0 {
			out = append(out, Issue{
				Pointer: jsonPointer(e.InstanceLocation),
				Message: e.ErrorKind.LocalizedString(printer),
			})
			return
		}
		for _, c := range e.Causes {
			walk(c)
		}
	}
	walk(ve)

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Pointer != out[j].Pointer {
			return out[i].Pointer < out[j].Pointer
		}
		return out[i].Message < out[j].Message
	})
	deduped := make([]Issue, 0, len(out))
	for _, is := range out {
		if n := len(deduped); n > 0 && deduped[n-1] == is {
			continue
		}
		deduped = append(deduped, is)
	}
	return deduped
}

// jsonPointer renders an instance location as an RFC 6901 JSON pointer: "" for the document,
// with "~" written "~0" and "/" written "~1" inside each token.
func jsonPointer(tokens []string) string {
	var sb strings.Builder
	for _, t := range tokens {
		sb.WriteByte('/')
		sb.WriteString(strings.NewReplacer("~", "~0", "/", "~1").Replace(t))
	}
	return sb.String()
}
