package stats

import (
	"errors"
	"math"
	"testing"
)

func TestSampleSizeProportions(t *testing.T) {
	for _, c := range []struct {
		p1, p2, alpha, power float64
		want                 int64
	}{
		// The planning example of design/37 §7: 1373.55 rounds up to 1374 per variant.
		{0.30, 0.35, 0.05, 0.80, 1374},
		// Reference values: the same formula with quantiles from a standard statistics package.
		{0.10, 0.12, 0.05, 0.80, 3839},
		{0.50, 0.45, 0.01, 0.90, 2961},
		{0.02, 0.025, 0.05, 0.80, 13807},
	} {
		got, err := SampleSizeProportions(c.p1, c.p2, c.alpha, c.power)
		if err != nil || got != c.want {
			t.Errorf("SampleSizeProportions(%v, %v, %v, %v) = %d, %v; want %d", c.p1, c.p2, c.alpha, c.power, got, err, c.want)
		}
		// Symmetric in the two rates.
		if back, _ := SampleSizeProportions(c.p2, c.p1, c.alpha, c.power); back != got {
			t.Errorf("not symmetric: %d vs %d", back, got)
		}
	}
	raw, _ := sampleSizeProportions(0.30, 0.35, 0.05, 0.80)
	near(t, "unrounded 30% vs 35%", raw, 1373.553953511091, 1e-12)

	for _, bad := range [][4]float64{{0, 0.3, 0.05, 0.8}, {0.3, 1, 0.05, 0.8}, {0.3, 0.3, 0.05, 0.8}, {0.3, 0.4, 0, 0.8}, {0.3, 0.4, 0.05, 1}} {
		if _, err := SampleSizeProportions(bad[0], bad[1], bad[2], bad[3]); !errors.Is(err, ErrInput) {
			t.Errorf("%v: err = %v", bad, err)
		}
	}
}

func TestMinimumDetectableEffectProportions(t *testing.T) {
	// The inverse of the example: 1374 per variant detects five points over a 30% baseline (a
	// shade less, since 1374 is the rounded-up count).
	d, ok, err := MinimumDetectableEffectProportions(0.30, 1374, 0.05, 0.80)
	if err != nil || !ok {
		t.Fatalf("MDE: %v %v", ok, err)
	}
	if !(d <= 0.05 && d > 0.0499) {
		t.Errorf("MDE at 1374 = %v, want just under 0.05", d)
	}
	// Round trip: the sample size for the MDE is n again.
	for _, n := range []int64{50, 500, 1374, 20000, 1000000} {
		for _, p1 := range []float64{0.02, 0.3, 0.5, 0.9} {
			d, ok, _ := MinimumDetectableEffectProportions(p1, n, 0.05, 0.8)
			if !ok {
				continue
			}
			back, _ := SampleSizeProportions(p1, p1+d, 0.05, 0.8)
			if back != n {
				t.Errorf("p1 %v n %d: MDE %v needs %d players", p1, n, d, back)
			}
		}
	}
	// More players detect less.
	d1, _, _ := MinimumDetectableEffectProportions(0.3, 1000, 0.05, 0.8)
	d2, _, _ := MinimumDetectableEffectProportions(0.3, 4000, 0.05, 0.8)
	if !(d2 < d1) {
		t.Errorf("MDE does not fall with n: %v then %v", d1, d2)
	}
	// One player per variant cannot tell 90% from anything.
	if _, ok, _ := MinimumDetectableEffectProportions(0.9, 1, 0.05, 0.8); ok {
		t.Error("one player reported as able to detect an effect")
	}
}

func TestSampleSizeMeans(t *testing.T) {
	// 2 · (1.959964 + 0.841621)² · 2² / 0.5² = 251.16 → 252.
	n, err := SampleSizeMeans(2, 0.5, 0.05, 0.8)
	if err != nil || n != 252 {
		t.Errorf("SampleSizeMeans = %d, %v; want 252", n, err)
	}
	d, _ := MinimumDetectableEffectMeans(2, 252, 0.05, 0.8)
	if !(d < 0.5 && d > 0.499) {
		t.Errorf("MDE means = %v", d)
	}
	if _, err := SampleSizeMeans(0, 1, 0.05, 0.8); !errors.Is(err, ErrInput) {
		t.Errorf("sd 0: %v", err)
	}
	// A tiny effect saturates rather than overflowing.
	if n, _ := SampleSizeMeans(1, 1e-12, 0.05, 0.8); n != math.MaxInt64 {
		t.Errorf("tiny effect: %d", n)
	}
}
