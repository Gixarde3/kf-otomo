package loadout

import (
	"context"
	"time"
)

// Policy is what the loadout routes need to know about the rules besides validation: the
// schema version to read and write, and how long a loadout lives. Asking for both at once
// means a request sees one consistent set of rules.
type Policy struct {
	ActiveVersion int
	// Lifetime is how long a loadout survives without a save; zero means forever.
	Lifetime time.Duration
	// ReadyPolicy is ReadyFree or ReadyLock: whether a player who is ready may still save.
	ReadyPolicy string
}

// Validator checks submitted loadouts against the rules in force. It holds no rules itself:
// it asks its source on every call, so a new schema version published through Config takes
// effect without a change to Session or a restart.
type Validator struct {
	src RulesSource
}

// NewValidator returns a Validator reading rules from src, normally a *PatchSource.
func NewValidator(src RulesSource) *Validator { return &Validator{src: src} }

// Validate checks doc and returns nil when it may be stored. The errors:
//
//   - ErrTooLarge, *InvalidError or *UnknownVersionError: the document is at fault and the
//     player has something to fix (the first two are decided without the rules, so they are
//     reported even when the rules cannot be read);
//   - ErrNotEnabled: the game has no loadout rules;
//   - an error wrapping ErrRulesUnavailable: Session could not read the rules; the player
//     should try again and the client keeps the edit.
func (v *Validator) Validate(ctx context.Context, doc []byte) error {
	inst, version, err := parseDocument(doc)
	if err != nil {
		return err
	}
	rules, err := v.src.Rules(ctx)
	if err != nil {
		return err
	}
	return rules.check(inst, version)
}

// Policy returns the schema version and lifetime in force, with the errors of Rules
// (ErrNotEnabled, or an error wrapping ErrRulesUnavailable).
func (v *Validator) Policy(ctx context.Context) (Policy, error) {
	rules, err := v.src.Rules(ctx)
	if err != nil {
		return Policy{}, err
	}
	return Policy{ActiveVersion: rules.Active(), Lifetime: rules.Lifetime(), ReadyPolicy: rules.ReadyPolicy()}, nil
}

// ActiveVersion is the schema version a client should write new loadouts in.
func (v *Validator) ActiveVersion(ctx context.Context) (int, error) {
	rules, err := v.src.Rules(ctx)
	if err != nil {
		return 0, err
	}
	return rules.Active(), nil
}
