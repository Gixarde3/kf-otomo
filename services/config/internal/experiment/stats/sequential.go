package stats

import (
	"math"
)

// Sequential testing (design/37 §6.4): staff look at a running experiment every day, and a
// fixed-sample test read at every look is wrong far more often than its alpha says — with a
// hundred looks, an A/A test "wins" about a third of the time. The mixture sequential
// probability ratio test (mSPRT) is a test whose p-value may be read at any time, as often as
// anyone likes, and stopped on: the chance it ever falls below alpha when the variants do not
// differ is at most alpha.
//
// The construction, for the difference θ = rateB − rateA of two proportions (Johari, Pekelis
// and Walsh, "Always valid inference", 2017, with the normal approximation to each rate):
//
//   - d is the observed difference and V its estimated variance, rA(1−rA)/nA + rB(1−rB)/nB.
//   - The mixing distribution is N(0, τ²) over the true difference. Averaging the likelihood
//     ratio of θ against 0 over it gives
//     Λ = √(V/(V+τ²)) · exp(τ² d² / (2V(V+τ²))).
//   - Under θ = 0, Λ is a non-negative martingale with mean 1, so by Ville's inequality
//     P(Λ ever reaches 1/α) ≤ α. The always-valid p-value after a look is the running minimum
//     of 1/Λ, capped at 1, and the test rejects once it is at most α.
//
// τ is the effect the experiment is planned to detect (its minimum detectable effect): the test
// is most powerful against effects near τ and still valid for every τ. The validity is exact for
// normal data with known variance; with proportions and a plug-in variance it is approximate,
// which is why the property is checked by simulation rather than assumed (sequential_test.go).

// Look is the state of a sequential test after one look at the cumulative counts.
type Look struct {
	// Difference is rateB − rateA at this look.
	Difference float64 `json:"difference"`
	// Lambda is the mixture likelihood ratio at this look.
	Lambda float64 `json:"lambda"`
	// PValue is the always-valid p-value: the smallest 1/Λ over every look so far, at most 1.
	PValue float64 `json:"p_value"`
	// Interval is the always-valid confidence interval at this look: every θ0 the test would not
	// yet reject. It is not intersected with earlier looks' intervals, so it can widen.
	Interval Interval `json:"interval"`
	// Reject is PValue ≤ alpha: the difference is real at level alpha, and the experiment may be
	// stopped and read.
	Reject bool `json:"reject"`
}

// SequentialProportions is an mSPRT on two proportions. Create one per experiment comparison
// with NewSequentialProportions and call Observe with the cumulative counts at each look. It is
// not safe for concurrent use.
type SequentialProportions struct {
	alpha float64
	tau2  float64
	p     float64
	looks int
}

// NewSequentialProportions returns a test at level alpha whose mixing standard deviation is tau
// (the planned effect, an absolute difference in rate). ErrInput when alpha is outside (0, 1) or
// tau is not positive.
func NewSequentialProportions(alpha, tau float64) (*SequentialProportions, error) {
	if !openUnit(alpha) || !(tau > 0) || math.IsInf(tau, 0) {
		return nil, ErrInput
	}
	return &SequentialProportions{alpha: alpha, tau2: tau * tau, p: 1}, nil
}

// Observe takes the cumulative counts so far — xA successes out of nA in the control, xB out of
// nB in the treatment — and returns the test's state. Counts must not go down between looks;
// that is the caller's to keep, since this type does not store them.
//
// A look with no variance (no players yet, or every rate exactly 0 or 1) is no evidence: Λ is 1
// and the p-value stays where it was.
func (s *SequentialProportions) Observe(xA, nA, xB, nB int64) (Look, error) {
	if nA < 0 || nB < 0 || xA < 0 || xB < 0 || xA > nA || xB > nB {
		return Look{}, ErrInput
	}
	s.looks++
	look := Look{Lambda: 1, Interval: Interval{math.Inf(-1), math.Inf(1)}}
	if nA > 0 && nB > 0 {
		rA := float64(xA) / float64(nA)
		rB := float64(xB) / float64(nB)
		d := rB - rA
		look.Difference = d
		v := rA*(1-rA)/float64(nA) + rB*(1-rB)/float64(nB)
		if v > 0 {
			ratio := v / (v + s.tau2)
			logLambda := 0.5*math.Log(ratio) + s.tau2*d*d/(2*v*(v+s.tau2))
			look.Lambda = math.Exp(logLambda)
			if logLambda > 0 {
				s.p = math.Min(s.p, math.Exp(-logLambda))
			}
			// Λ(θ0) < 1/α  ⇔  (d − θ0)² < 2V(V+τ²)/τ² · (ln(1/α) − ½ ln(V/(V+τ²))).
			half := math.Sqrt(2 * v * (v + s.tau2) / s.tau2 * (math.Log(1/s.alpha) - 0.5*math.Log(ratio)))
			look.Interval = Interval{d - half, d + half}
		}
	}
	look.PValue = s.p
	look.Reject = s.p <= s.alpha
	return look, nil
}

// Looks is how many times Observe has been called.
func (s *SequentialProportions) Looks() int { return s.looks }
