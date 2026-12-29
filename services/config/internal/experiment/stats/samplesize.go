package stats

import (
	"math"
)

// SampleSizeProportions is the number of players each of two variants needs for a two-sided
// test at level alpha to detect a change from rate p1 to rate p2 with probability power:
//
//	n = (z_{1−α/2} + z_{power})² · [p1(1−p1) + p2(1−p2)] / (p1 − p2)²
//
// rounded up to a whole player. It is the usual normal-approximation formula with the unpooled
// variance on both sides. ErrInput when a rate is outside (0, 1), the rates are equal, or alpha
// or power is outside (0, 1).
//
// For p1 = 0.30, p2 = 0.35, alpha = 0.05 and power = 0.80 the unrounded value is 1373.55, so
// the answer is 1374 per variant.
func SampleSizeProportions(p1, p2, alpha, power float64) (int64, error) {
	n, err := sampleSizeProportions(p1, p2, alpha, power)
	if err != nil {
		return 0, err
	}
	return ceilCount(n), nil
}

func sampleSizeProportions(p1, p2, alpha, power float64) (float64, error) {
	if !openUnit(p1) || !openUnit(p2) || p1 == p2 || !openUnit(alpha) || !openUnit(power) {
		return 0, ErrInput
	}
	k := zSum(alpha, power)
	d := p1 - p2
	return k * k * (p1*(1-p1) + p2*(1-p2)) / (d * d), nil
}

// MinimumDetectableEffectProportions is the inverse of SampleSizeProportions: the smallest
// absolute increase δ over the baseline rate p1 that n players per variant detect at level
// alpha with probability power, i.e. the δ at which the unrounded sample size for p1 against
// p1 + δ equals n.
//
// The sample size falls as δ grows (for every p1 in (0, 1)), so the root is found by bisection
// to well below a millionth of a rate. ok is false when even p1 → 1 cannot be told from p1 with
// n players, which happens only for very small n.
func MinimumDetectableEffectProportions(p1 float64, n int64, alpha, power float64) (delta float64, ok bool, err error) {
	if !openUnit(p1) || n < 1 || !openUnit(alpha) || !openUnit(power) {
		return 0, false, ErrInput
	}
	need := func(d float64) float64 {
		v, _ := sampleSizeProportions(p1, p1+d, alpha, power)
		return v
	}
	hi := (1 - p1) * (1 - 1e-12)
	if need(hi) > float64(n) {
		return 0, false, nil
	}
	lo := 0.0
	for range 200 {
		mid := lo + (hi-lo)/2
		if mid == lo || mid == hi {
			break
		}
		if need(mid) > float64(n) {
			lo = mid
		} else {
			hi = mid
		}
	}
	return hi, true, nil
}

// SampleSizeMeans is the number of players each of two variants needs to detect a difference
// delta in a mean metric whose per-player standard deviation is sd, two-sided at level alpha
// with probability power: n = 2 (z_{1−α/2} + z_{power})² sd² / delta², rounded up. It assumes the
// two variants share the standard deviation, which is what a plan can know before any data.
func SampleSizeMeans(sd, delta, alpha, power float64) (int64, error) {
	if !(sd > 0) || delta == 0 || math.IsNaN(delta) || math.IsInf(delta, 0) || math.IsInf(sd, 0) || !openUnit(alpha) || !openUnit(power) {
		return 0, ErrInput
	}
	k := zSum(alpha, power)
	return ceilCount(2 * k * k * sd * sd / (delta * delta)), nil
}

// MinimumDetectableEffectMeans is the inverse of SampleSizeMeans: the smallest difference in
// the mean that n players per variant detect, (z_{1−α/2} + z_{power}) · sd · √(2/n).
func MinimumDetectableEffectMeans(sd float64, n int64, alpha, power float64) (float64, error) {
	if !(sd > 0) || math.IsInf(sd, 0) || n < 1 || !openUnit(alpha) || !openUnit(power) {
		return 0, ErrInput
	}
	return zSum(alpha, power) * sd * math.Sqrt(2/float64(n)), nil
}

func zSum(alpha, power float64) float64 {
	return NormalQuantile(1-alpha/2) + NormalQuantile(power)
}

func openUnit(v float64) bool { return v > 0 && v < 1 }

// ceilCount rounds a player count up. The quotient of a formula can land a rounding error above
// a whole number (1374.0000000000002 for a computation that is exactly 1374), which would ask
// for one player too many; a value within 1e-9 of an integer is taken as that integer.
// A count too large for an int64 (a tiny effect asks for one) is returned as math.MaxInt64.
func ceilCount(n float64) int64 {
	if n >= math.MaxInt64/2 {
		return math.MaxInt64
	}
	if r := math.Round(n); math.Abs(n-r) < 1e-9 {
		return int64(r)
	}
	return int64(math.Ceil(n))
}
