package experiment

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/google/cel-go/checker"
	"github.com/google/cel-go/common/types"
)

// Eligibility: the CEL expression that decides who may be enrolled (design/37 §4, design/44 §2.4).
//
// It is compiled when a draft is saved (Validate) and evaluated when a player is assigned. The
// environment is fixed and typed, so a misspelt field or a comparison of a number with a string is a
// save-time error, not an experiment that silently enrols nobody:
//
//	player.id                 string   the player's id, as stored
//	player.days_since_signup  int      whole days since the account was created
//	player.country            string   ISO 3166-1 alpha-2, upper case; "" when unknown
//	player.platform           string   the client platform the player last signed in from; "" when unknown
//	player.channel            string   the release channel the client runs (dev, staging, live)
//	player.client_version     string   the client's version string; "" when unknown
//	player.ext                map      the instance-declared player fields (design/28), values dyn
//	now                       timestamp the time of the assignment
//
// The expression must answer a bool. It is costed at compile time and refused over
// MaxEligibilityCost; at evaluation the same number is a hard runtime limit, and
// EligibilityTimeout bounds the wall-clock time. An evaluation error (a missing ext key, an
// overflow) is "not eligible": an experiment must never enrol a player it could not decide about.
//
// This file, like the rest of the package, imports nothing from the config service, so a service
// that assigns players copies it as it is.

// Eligibility budgets.
const (
	MaxEligibilityCost = 10_000
	EligibilityTimeout = 5 * time.Millisecond
	// eligibilityStringSize is the size the cost estimate assumes for a string field or an ext map.
	eligibilityStringSize = 256
)

// Player is what an eligibility expression can see about one player.
type Player struct {
	ID              string
	DaysSinceSignup int64
	Country         string
	Platform        string
	Channel         string
	ClientVersion   string
	Ext             map[string]any
}

// Eligibility is a compiled eligibility expression. The zero value (and a nil pointer) admits every
// player, which is what an empty expression means.
type Eligibility struct {
	source string
	prg    cel.Program
}

func eligibilityEnv() (*cel.Env, error) {
	return cel.NewEnv(
		cel.Variable("player.id", cel.StringType),
		cel.Variable("player.days_since_signup", cel.IntType),
		cel.Variable("player.country", cel.StringType),
		cel.Variable("player.platform", cel.StringType),
		cel.Variable("player.channel", cel.StringType),
		cel.Variable("player.client_version", cel.StringType),
		cel.Variable("player.ext", cel.MapType(cel.StringType, cel.DynType)),
		cel.Variable("now", cel.TimestampType),
	)
}

type eligibilitySizes struct{}

func (eligibilitySizes) EstimateSize(element checker.AstNode) *checker.SizeEstimate {
	if t := element.Type(); t != nil && (t.Kind() == types.StringKind || t.Kind() == types.MapKind) {
		return &checker.SizeEstimate{Min: 0, Max: eligibilityStringSize}
	}
	return nil
}

func (eligibilitySizes) EstimateCallCost(string, string, *checker.AstNode, []checker.AstNode) *checker.CallEstimate {
	return nil
}

// CompileEligibility compiles an eligibility expression. An empty (or blank) source admits every
// player. The error is a sentence a person editing the definition can act on.
func CompileEligibility(source string) (*Eligibility, error) {
	if strings.TrimSpace(source) == "" {
		return &Eligibility{}, nil
	}
	if n := len([]rune(source)); n > MaxEligibilityLength {
		return nil, fmt.Errorf("the eligibility expression is %d characters; at most %d", n, MaxEligibilityLength)
	}
	env, err := eligibilityEnv()
	if err != nil {
		return nil, err
	}
	ast, iss := env.Compile(source)
	if iss != nil && iss.Err() != nil {
		return nil, fmt.Errorf("the eligibility expression does not compile: %s (it can name player.id, player.days_since_signup, player.country, player.platform, player.channel, player.client_version, player.ext and now)", foldCELError(iss.Err().Error()))
	}
	if !ast.OutputType().IsExactType(cel.BoolType) {
		return nil, fmt.Errorf("the eligibility expression answers %s; it must answer bool", ast.OutputType())
	}
	est, err := env.EstimateCost(ast, eligibilitySizes{})
	if err != nil {
		return nil, fmt.Errorf("the eligibility expression cannot be costed: %v", err)
	}
	if est.Max > MaxEligibilityCost {
		return nil, fmt.Errorf("the eligibility expression may cost up to %d units; the budget is %d", est.Max, MaxEligibilityCost)
	}
	prg, err := env.Program(ast, cel.CostLimit(MaxEligibilityCost), cel.InterruptCheckFrequency(64))
	if err != nil {
		return nil, err
	}
	return &Eligibility{source: source, prg: prg}, nil
}

// foldCELError folds cel-go's multi-line error (a caret drawn under the source) into one line.
func foldCELError(s string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "|") || strings.Trim(l, "|.^ ") == "" {
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "; ")
}

// ErrEligibility is an eligibility expression that failed when it ran.
var ErrEligibility = errors.New("eligibility expression failed")

// Eligible reports whether p may be enrolled at now. An error answers false as well, and says why.
func (e *Eligibility) Eligible(p Player, now time.Time) (bool, error) {
	if e == nil || e.prg == nil {
		return true, nil
	}
	ext := p.Ext
	if ext == nil {
		ext = map[string]any{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), EligibilityTimeout)
	defer cancel()
	out, _, err := e.prg.ContextEval(ctx, map[string]any{
		"player.id":                p.ID,
		"player.days_since_signup": p.DaysSinceSignup,
		"player.country":           p.Country,
		"player.platform":          p.Platform,
		"player.channel":           p.Channel,
		"player.client_version":    p.ClientVersion,
		"player.ext":               ext,
		"now":                      now,
	})
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrEligibility, err)
	}
	b, ok := out.Value().(bool)
	return ok && b, nil
}

// Source is the expression the Eligibility was compiled from.
func (e *Eligibility) Source() string {
	if e == nil {
		return ""
	}
	return e.source
}
