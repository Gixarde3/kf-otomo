// Package stats is the arithmetic an experiment is judged with (design/37-experiments.md §6):
// the normal, Student t and chi-square distributions, the two-proportion and Welch comparisons,
// the sample-ratio-mismatch check, an always-valid sequential test, and the sample-size
// calculator.
//
// It is pure Go on the math package and nothing else, so it can be copied into any service that
// needs it and so every number it returns can be checked by hand. The distribution functions are
// built on the regularized incomplete gamma and beta functions, evaluated with the classic series
// and continued-fraction expansions (Lentz's method); their tests compare them against reference
// values from a standard statistics package to a stated tolerance.
package stats

import (
	"math"
)

// The expansions below stop when a term changes the result by less than eps relative, or after
// maxIter terms. Both are generous: every argument this package passes converges in well under a
// hundred terms, and a result that has not converged by maxIter is still returned (it is accurate
// to far better than any p-value needs).
const (
	eps     = 1e-15
	maxIter = 1000
	// tiny stands in for zero in Lentz's method, so a denominator never divides by zero.
	tiny = 1e-300
)

// NormalCDF is the standard normal distribution function Φ(x).
func NormalCDF(x float64) float64 {
	return 0.5 * math.Erfc(-x/math.Sqrt2)
}

// NormalSF is the standard normal survival function 1 − Φ(x), computed without the
// cancellation 1 − NormalCDF(x) would suffer in the upper tail.
func NormalSF(x float64) float64 {
	return 0.5 * math.Erfc(x/math.Sqrt2)
}

// NormalQuantile is Φ⁻¹(p), the z with Φ(z) = p. It returns −Inf for 0, +Inf for 1 and NaN
// outside [0, 1].
func NormalQuantile(p float64) float64 {
	switch {
	case math.IsNaN(p) || p < 0 || p > 1:
		return math.NaN()
	case p == 0:
		return math.Inf(-1)
	case p == 1:
		return math.Inf(1)
	}
	// math.Erfcinv is a rational approximation good to about 1e-9 relative in the far tails;
	// two Newton steps on the distribution function, which math.Erfc computes to full precision
	// in either tail, bring it to the last few ulps.
	z := -math.Sqrt2 * math.Erfcinv(2*p)
	for range 2 {
		var f float64
		if z < 0 {
			f = NormalCDF(z) - p
		} else {
			f = (1 - p) - NormalSF(z)
		}
		pdf := math.Exp(-z*z/2) / math.Sqrt(2*math.Pi)
		if pdf == 0 {
			break
		}
		z -= f / pdf
	}
	return z
}

// RegularizedGammaP is the lower regularized incomplete gamma function
// P(a, x) = γ(a, x) / Γ(a), for a > 0 and x ≥ 0. NaN otherwise.
func RegularizedGammaP(a, x float64) float64 {
	switch {
	case math.IsNaN(a) || math.IsNaN(x) || a <= 0 || x < 0:
		return math.NaN()
	case x == 0:
		return 0
	case math.IsInf(x, 1):
		return 1
	case x < a+1:
		return gammaSeries(a, x)
	default:
		return 1 - gammaContinuedFraction(a, x)
	}
}

// RegularizedGammaQ is the upper regularized incomplete gamma function Q(a, x) = 1 − P(a, x),
// computed directly in the upper tail so a small Q keeps its precision.
func RegularizedGammaQ(a, x float64) float64 {
	switch {
	case math.IsNaN(a) || math.IsNaN(x) || a <= 0 || x < 0:
		return math.NaN()
	case x == 0:
		return 1
	case math.IsInf(x, 1):
		return 0
	case x < a+1:
		return 1 - gammaSeries(a, x)
	default:
		return gammaContinuedFraction(a, x)
	}
}

// gammaSeries is P(a, x) by its power series, which converges quickly for x < a + 1:
// P(a, x) = e^{−x} x^a / Γ(a+1) · Σ_{n≥0} x^n / ((a+1)…(a+n)).
func gammaSeries(a, x float64) float64 {
	lg, _ := math.Lgamma(a)
	ap := a
	term := 1 / a
	sum := term
	for range maxIter {
		ap++
		term *= x / ap
		sum += term
		if math.Abs(term) < math.Abs(sum)*eps {
			break
		}
	}
	return sum * math.Exp(-x+a*math.Log(x)-lg)
}

// gammaContinuedFraction is Q(a, x) by its continued fraction, evaluated with the modified Lentz
// method; it converges quickly for x ≥ a + 1.
func gammaContinuedFraction(a, x float64) float64 {
	lg, _ := math.Lgamma(a)
	b := x + 1 - a
	c := 1 / tiny
	d := 1 / b
	h := d
	for i := 1; i <= maxIter; i++ {
		an := -float64(i) * (float64(i) - a)
		b += 2
		d = an*d + b
		if math.Abs(d) < tiny {
			d = tiny
		}
		c = b + an/c
		if math.Abs(c) < tiny {
			c = tiny
		}
		d = 1 / d
		delta := d * c
		h *= delta
		if math.Abs(delta-1) < eps {
			break
		}
	}
	return math.Exp(-x+a*math.Log(x)-lg) * h
}

// RegularizedBeta is the regularized incomplete beta function I_x(a, b) for a, b > 0 and
// 0 ≤ x ≤ 1. NaN otherwise.
//
// The continued fraction converges for x < (a+1)/(a+b+2); above that the symmetry
// I_x(a, b) = 1 − I_{1−x}(b, a) is used instead.
func RegularizedBeta(x, a, b float64) float64 {
	switch {
	case math.IsNaN(x) || math.IsNaN(a) || math.IsNaN(b) || a <= 0 || b <= 0 || x < 0 || x > 1:
		return math.NaN()
	case x == 0:
		return 0
	case x == 1:
		return 1
	}
	lga, _ := math.Lgamma(a)
	lgb, _ := math.Lgamma(b)
	lgab, _ := math.Lgamma(a + b)
	front := math.Exp(lgab - lga - lgb + a*math.Log(x) + b*math.Log1p(-x))
	if x < (a+1)/(a+b+2) {
		return front * betaContinuedFraction(x, a, b) / a
	}
	return 1 - front*betaContinuedFraction(1-x, b, a)/b
}

// betaContinuedFraction is the continued fraction of the incomplete beta function, evaluated
// with the modified Lentz method.
func betaContinuedFraction(x, a, b float64) float64 {
	qab := a + b
	qap := a + 1
	qam := a - 1
	c := 1.0
	d := 1 - qab*x/qap
	if math.Abs(d) < tiny {
		d = tiny
	}
	d = 1 / d
	h := d
	for m := 1; m <= maxIter; m++ {
		fm := float64(m)
		m2 := 2 * fm
		// The even step.
		aa := fm * (b - fm) * x / ((qam + m2) * (a + m2))
		d = 1 + aa*d
		if math.Abs(d) < tiny {
			d = tiny
		}
		c = 1 + aa/c
		if math.Abs(c) < tiny {
			c = tiny
		}
		d = 1 / d
		h *= d * c
		// The odd step.
		aa = -(a + fm) * (qab + fm) * x / ((a + m2) * (qap + m2))
		d = 1 + aa*d
		if math.Abs(d) < tiny {
			d = tiny
		}
		c = 1 + aa/c
		if math.Abs(c) < tiny {
			c = tiny
		}
		d = 1 / d
		delta := d * c
		h *= delta
		if math.Abs(delta-1) < eps {
			break
		}
	}
	return h
}

// StudentTCDF is the distribution function of Student's t with df > 0 degrees of freedom (df
// need not be an integer: Welch's test produces fractional ones). NaN for df ≤ 0.
//
// It uses P(|T| > |t|) = I_{df/(df+t²)}(df/2, 1/2).
func StudentTCDF(t, df float64) float64 {
	if math.IsNaN(t) || math.IsNaN(df) || df <= 0 {
		return math.NaN()
	}
	if math.IsInf(t, 0) {
		if t > 0 {
			return 1
		}
		return 0
	}
	tail := 0.5 * RegularizedBeta(df/(df+t*t), df/2, 0.5)
	if t > 0 {
		return 1 - tail
	}
	return tail
}

// StudentTSF is 1 − StudentTCDF(t, df), computed without cancellation in the upper tail.
func StudentTSF(t, df float64) float64 {
	return StudentTCDF(-t, df)
}

// StudentTQuantile is the t with StudentTCDF(t, df) = p. It solves by bisection on the
// distribution function, which is monotone, so it cannot fail to converge; it returns ±Inf at
// p = 0 or 1 and NaN for p outside [0, 1] or df ≤ 0.
func StudentTQuantile(p, df float64) float64 {
	switch {
	case math.IsNaN(p) || math.IsNaN(df) || p < 0 || p > 1 || df <= 0:
		return math.NaN()
	case p == 0:
		return math.Inf(-1)
	case p == 1:
		return math.Inf(1)
	case p == 0.5:
		return 0
	}
	if p < 0.5 {
		return -StudentTQuantile(1-p, df)
	}
	// Upper half: the root is positive. Grow the bracket until it holds the root; t with one
	// degree of freedom has the heaviest tail, and even its 1 − 1e-12 quantile is below 1e12.
	lo, hi := 0.0, 1.0
	for StudentTCDF(hi, df) < p && hi < 1e300 {
		lo, hi = hi, hi*2
	}
	for range 200 {
		mid := lo + (hi-lo)/2
		if mid == lo || mid == hi {
			break
		}
		if StudentTCDF(mid, df) < p {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo + (hi-lo)/2
}

// ChiSquareSF is the survival function P(X > x) of the chi-square distribution with k > 0
// degrees of freedom: Q(k/2, x/2). It is what a goodness-of-fit p-value is.
func ChiSquareSF(x, k float64) float64 {
	if x <= 0 {
		if math.IsNaN(x) || math.IsNaN(k) || k <= 0 {
			return math.NaN()
		}
		return 1
	}
	return RegularizedGammaQ(k/2, x/2)
}

// ChiSquareCDF is P(X ≤ x) of the chi-square distribution with k > 0 degrees of freedom.
func ChiSquareCDF(x, k float64) float64 {
	if x <= 0 {
		if math.IsNaN(x) || math.IsNaN(k) || k <= 0 {
			return math.NaN()
		}
		return 0
	}
	return RegularizedGammaP(k/2, x/2)
}
