package stats

import (
	"errors"
	"math"
)

// ErrInput is returned for a comparison whose inputs cannot describe two samples: a count
// below zero or above its total, a sample of fewer players than the method needs, a confidence
// level outside (0, 1).
var ErrInput = errors.New("stats: invalid input")

// Interval is a two-sided confidence interval [Low, High].
type Interval struct {
	Low  float64 `json:"low"`
	High float64 `json:"high"`
}

// Contains reports whether v lies inside the interval, ends included.
func (i Interval) Contains(v float64) bool { return i.Low <= v && v <= i.High }

// ProportionResult compares the rate of a treatment variant B with that of the control A.
type ProportionResult struct {
	RateA float64 `json:"rate_a"`
	RateB float64 `json:"rate_b"`
	// Difference is RateB − RateA, in absolute rate (0.05 is five percentage points).
	Difference float64 `json:"difference"`
	// Interval is Newcombe's hybrid score interval for Difference at the requested level.
	Interval Interval `json:"interval"`
	// Z is the pooled two-proportion z statistic and PValue its two-sided p-value, testing the
	// hypothesis that the two rates are equal.
	Z      float64 `json:"z"`
	PValue float64 `json:"p_value"`
}

// TwoProportions compares xB successes out of nB (the treatment) with xA out of nA (the
// control), for a proportion metric such as day-1 retention. alpha is the interval's error
// rate: 0.05 gives a 95% interval.
//
// The interval is Newcombe's hybrid score interval (Newcombe 1998, method 10), built from the
// Wilson score interval of each rate. The Wald interval, d ± z·SE, is the textbook one and is not
// used: its coverage falls well below the nominal level when a rate is near 0 or 1 or a sample is
// small — exactly the early days of an experiment and the rare metrics (a 2% conversion) games
// care about — and it can reach outside [−1, 1]. Newcombe's interval keeps close to nominal
// coverage in those cases, never leaves [−1, 1], and needs no iteration.
//
// The p-value is from the pooled z test (the score test for equal rates), the standard test for
// this question. A test and an interval from different constructions can disagree at the edge
// (an interval that just touches 0 beside a p-value of 0.049); design/37 §6.1 says to read the
// interval, which is what the decision rule uses.
func TwoProportions(xA, nA, xB, nB int64, alpha float64) (ProportionResult, error) {
	if nA <= 0 || nB <= 0 || xA < 0 || xB < 0 || xA > nA || xB > nB || !(alpha > 0 && alpha < 1) {
		return ProportionResult{}, ErrInput
	}
	z := NormalQuantile(1 - alpha/2)
	pA := float64(xA) / float64(nA)
	pB := float64(xB) / float64(nB)
	lA, uA := wilson(xA, nA, z)
	lB, uB := wilson(xB, nB, z)
	d := pB - pA
	res := ProportionResult{
		RateA:      pA,
		RateB:      pB,
		Difference: d,
		Interval: Interval{
			Low:  d - math.Sqrt((pB-lB)*(pB-lB)+(uA-pA)*(uA-pA)),
			High: d + math.Sqrt((uB-pB)*(uB-pB)+(pA-lA)*(pA-lA)),
		},
	}

	pooled := float64(xA+xB) / float64(nA+nB)
	se := math.Sqrt(pooled * (1 - pooled) * (1/float64(nA) + 1/float64(nB)))
	if se == 0 {
		// Both samples are all successes or all failures: the rates are identical and there is no
		// evidence of a difference.
		res.Z, res.PValue = 0, 1
		return res, nil
	}
	res.Z = d / se
	res.PValue = math.Min(1, 2*NormalSF(math.Abs(res.Z)))
	return res, nil
}

// wilson is the Wilson score interval for x successes out of n at critical value z.
func wilson(x, n int64, z float64) (low, high float64) {
	p := float64(x) / float64(n)
	nf := float64(n)
	z2 := z * z
	denom := 1 + z2/nf
	centre := (p + z2/(2*nf)) / denom
	half := z / denom * math.Sqrt(p*(1-p)/nf+z2/(4*nf*nf))
	return math.Max(0, centre-half), math.Min(1, centre+half)
}

// Sample summarises one variant's values of a mean metric: how many players, their mean, and
// the unbiased sample variance (divisor n − 1).
type Sample struct {
	N        int64   `json:"n"`
	Mean     float64 `json:"mean"`
	Variance float64 `json:"variance"`
}

// Summarize returns the Sample of values, computed with Welford's update so a long run of large
// values keeps its precision.
func Summarize(values []float64) Sample {
	var s Sample
	var m2 float64
	for _, v := range values {
		s.N++
		delta := v - s.Mean
		s.Mean += delta / float64(s.N)
		m2 += delta * (v - s.Mean)
	}
	if s.N > 1 {
		s.Variance = m2 / float64(s.N-1)
	}
	return s
}

// MeanResult compares the mean of a treatment variant B with that of the control A.
type MeanResult struct {
	// Difference is MeanB − MeanA.
	Difference float64 `json:"difference"`
	// StdError is the standard error of Difference, √(varA/nA + varB/nB).
	StdError float64 `json:"std_error"`
	// DF is the Welch–Satterthwaite degrees of freedom.
	DF float64 `json:"df"`
	// T is Welch's t statistic and PValue its two-sided p-value.
	T      float64 `json:"t"`
	PValue float64 `json:"p_value"`
	// Interval is Difference ± t_{1−α/2, DF} · StdError.
	Interval Interval `json:"interval"`
}

// Welch compares the mean of b (the treatment) with that of a (the control) by Welch's t test,
// which does not assume the two variances are equal: a treatment that changes how much players
// play usually changes the spread too. alpha is the interval's error rate.
//
// Each sample needs at least two players. Two samples with no variance at all have no
// sampling error to test against; the result then has a zero StdError and a p-value of 1 when
// the means are equal and 0 when they differ.
func Welch(a, b Sample, alpha float64) (MeanResult, error) {
	if a.N < 2 || b.N < 2 || a.Variance < 0 || b.Variance < 0 || !(alpha > 0 && alpha < 1) {
		return MeanResult{}, ErrInput
	}
	va := a.Variance / float64(a.N)
	vb := b.Variance / float64(b.N)
	d := b.Mean - a.Mean
	se := math.Sqrt(va + vb)
	res := MeanResult{Difference: d, StdError: se}
	if se == 0 {
		res.Interval = Interval{d, d}
		res.DF = float64(a.N + b.N - 2)
		if d == 0 {
			res.PValue = 1
		} else {
			res.T = math.Copysign(math.Inf(1), d)
		}
		return res, nil
	}
	res.DF = (va + vb) * (va + vb) / (va*va/float64(a.N-1) + vb*vb/float64(b.N-1))
	res.T = d / se
	res.PValue = math.Min(1, 2*StudentTSF(math.Abs(res.T), res.DF))
	q := StudentTQuantile(1-alpha/2, res.DF)
	res.Interval = Interval{d - q*se, d + q*se}
	return res, nil
}

// SRMThreshold is the p-value below which assignment counts are flagged as a sample-ratio
// mismatch. It is deliberately strict: the check runs on every experiment every time it is
// looked at, and a flag means "do not read the results", so a false alarm is expensive.
const SRMThreshold = 0.001

// SRMResult is the chi-square goodness-of-fit test of the observed assignment counts against
// the counts the variant weights predict.
type SRMResult struct {
	ChiSquare float64 `json:"chi_square"`
	DF        int     `json:"df"`
	PValue    float64 `json:"p_value"`
	// Mismatch is PValue < SRMThreshold: the split is not the one the definition asked for, and
	// the comparison between the variants is not to be trusted until the cause is found.
	Mismatch bool `json:"mismatch"`
}

// SampleRatioMismatch tests counts (players enrolled in each variant, in declaration order)
// against weights (the same variants' weights). A variant with weight 0 must have a count of 0
// and adds no degree of freedom; a non-zero count there is a mismatch outright.
func SampleRatioMismatch(counts, weights []int64) (SRMResult, error) {
	if len(counts) != len(weights) || len(counts) < 2 {
		return SRMResult{}, ErrInput
	}
	var total, wsum int64
	for i := range counts {
		if counts[i] < 0 || weights[i] < 0 {
			return SRMResult{}, ErrInput
		}
		total += counts[i]
		wsum += weights[i]
	}
	if wsum == 0 {
		return SRMResult{}, ErrInput
	}
	var res SRMResult
	live := 0
	for i := range counts {
		if weights[i] == 0 {
			if counts[i] != 0 {
				return SRMResult{ChiSquare: math.Inf(1), PValue: 0, Mismatch: true}, nil
			}
			continue
		}
		live++
		expected := float64(total) * float64(weights[i]) / float64(wsum)
		if expected > 0 {
			diff := float64(counts[i]) - expected
			res.ChiSquare += diff * diff / expected
		}
	}
	res.DF = live - 1
	if res.DF < 1 || total == 0 {
		res.PValue = 1
		return res, nil
	}
	res.PValue = ChiSquareSF(res.ChiSquare, float64(res.DF))
	res.Mismatch = res.PValue < SRMThreshold
	return res, nil
}
