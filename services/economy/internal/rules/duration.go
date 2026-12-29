package rules

import (
	"fmt"
	"time"
)

// Duration is a duration a document writes as a Go duration string ("168h", "30m") and that
// round-trips as one.
//
// The plain time.Duration type cannot be used in a document field: its JSON form is a number of
// nanoseconds, which is neither what an operator types nor what the config editor should show. This
// type exists so "168h" is the only spelling a document may use and a publish that writes 604800
// nanoseconds is refused rather than silently accepted.
type Duration time.Duration

// UnmarshalJSON accepts the string form only.
func (d *Duration) UnmarshalJSON(body []byte) error {
	var text string
	if err := strictUnmarshal(body, &text); err != nil {
		return fmt.Errorf("a duration must be a string like \"168h\"")
	}
	parsed, err := time.ParseDuration(text)
	if err != nil {
		return fmt.Errorf("%q is not a Go duration (\"168h\", \"30m\")", text)
	}
	*d = Duration(parsed)
	return nil
}

// MarshalJSON writes the string form back.
func (d Duration) MarshalJSON() ([]byte, error) {
	return marshalNoEscape(time.Duration(d).String())
}

// Std returns the value as a time.Duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }
