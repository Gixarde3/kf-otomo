package stats

import (
	"errors"
	"math"
	"testing"
)

// Reference values: Newcombe's hybrid score interval and the pooled two-proportion z test as a
// standard statistics package computes them (see dist_test.go).
func TestTwoProportions(t *testing.T) {
	for _, c := range []struct {
		xB, nB, xA, nA     int64
		diff, lo, hi, z, p float64
	}{
		{350, 1000, 300, 1000, 0.05, 0.008944354538839565, 0.09082289395369861, 2.3870495801314426, 0.01698420058213061},
		{56, 70, 48, 80, 0.2, 0.05243147240236498, 0.33387265403690614, 2.6501719512585336, 0.00804508136819656},
		{9, 10, 3, 10, 0.6, 0.1705227239345029, 0.809017973535488, 2.738612787525831, 0.006169899320544151},
		// A zero count: the Wald interval would have zero width on that side; Wilson's does not.
		{0, 25, 2, 30, -0.06666666666666667, -0.21323458362616926, 0.07497519646238397, -1.3151272746117286, 0.18846713151001493},
		{1520, 5000, 1490, 5000, 0.006, -0.01197837791572455, 0.02397308918320224, 0.6540326345573315, 0.513090780624121},
		{130, 400, 100, 400, 0.075, 0.012261169465297553, 0.1369529971198027, 2.3434997005935214, 0.019103777578212508},
	} {
		r, err := TwoProportions(c.xA, c.nA, c.xB, c.nB, 0.05)
		if err != nil {
			t.Fatal(err)
		}
		near(t, "difference", r.Difference, c.diff, 1e-12)
		near(t, "interval low", r.Interval.Low, c.lo, 1e-9)
		near(t, "interval high", r.Interval.High, c.hi, 1e-9)
		near(t, "z", r.Z, c.z, 1e-12)
		near(t, "p", r.PValue, c.p, 1e-10)
		if !r.Interval.Contains(r.Difference) {
			t.Errorf("interval %v does not contain the estimate %v", r.Interval, r.Difference)
		}
	}
}

func TestTwoProportionsEdges(t *testing.T) {
	r, err := TwoProportions(10, 10, 20, 20, 0.05)
	if err != nil || r.PValue != 1 || r.Difference != 0 {
		t.Errorf("all successes: %+v %v", r, err)
	}
	if r.Interval.Low < -1 || r.Interval.High > 1 {
		t.Errorf("interval %v leaves [-1, 1]", r.Interval)
	}
	for _, bad := range [][5]float64{{-1, 10, 1, 10, 0.05}, {11, 10, 1, 10, 0.05}, {1, 0, 1, 10, 0.05}, {1, 10, 1, 10, 0}, {1, 10, 1, 10, 1}} {
		if _, err := TwoProportions(int64(bad[0]), int64(bad[1]), int64(bad[2]), int64(bad[3]), bad[4]); !errors.Is(err, ErrInput) {
			t.Errorf("TwoProportions%v: err = %v, want ErrInput", bad, err)
		}
	}
}

// Reference values: Welch's t test from summary statistics, and its interval with the
// Welch–Satterthwaite degrees of freedom, from a standard statistics package.
func TestWelch(t *testing.T) {
	for _, c := range []struct {
		mB, sB    float64
		nB        int64
		mA, sA    float64
		nA        int64
		tv, p, df float64
		lo, hi    float64
	}{
		{3.4, 2.1, 500, 3.2, 1.9, 520, 1.593015843555714, 0.11147304359121715, 998.7588526270928, -0.04636817565760362, 0.4463681756576031},
		{10.0, 4.0, 12, 7.5, 1.5, 20, 2.0791263960147273, 0.05815774063768294, 12.881468188014141, -0.10011990558538209, 5.100119905585382},
		{100, 30, 2000, 98, 35, 1800, 1.8809794092662309, 0.06005620720312453, 3562.779048705791, -0.08469060941153517, 4.084690609411535},
		{5, 1, 3, 4, 3, 4, 0.6221710168382552, 0.568957195297568, 3.8286852589641436, -3.5423730306491645, 5.5423730306491645},
	} {
		a := Sample{N: c.nA, Mean: c.mA, Variance: c.sA * c.sA}
		b := Sample{N: c.nB, Mean: c.mB, Variance: c.sB * c.sB}
		r, err := Welch(a, b, 0.05)
		if err != nil {
			t.Fatal(err)
		}
		near(t, "t", r.T, c.tv, 1e-12)
		near(t, "p", r.PValue, c.p, 1e-10)
		near(t, "df", r.DF, c.df, 1e-12)
		near(t, "low", r.Interval.Low, c.lo, 1e-9)
		near(t, "high", r.Interval.High, c.hi, 1e-9)
	}
}

func TestWelchEdges(t *testing.T) {
	if _, err := Welch(Sample{N: 1, Mean: 1}, Sample{N: 5, Mean: 1, Variance: 1}, 0.05); !errors.Is(err, ErrInput) {
		t.Errorf("one player: err = %v", err)
	}
	r, _ := Welch(Sample{N: 3, Mean: 2}, Sample{N: 3, Mean: 2}, 0.05)
	if r.PValue != 1 {
		t.Errorf("identical constants: p = %v", r.PValue)
	}
	r, _ = Welch(Sample{N: 3, Mean: 2}, Sample{N: 3, Mean: 3}, 0.05)
	if r.PValue != 0 {
		t.Errorf("different constants: p = %v", r.PValue)
	}
}

func TestSummarize(t *testing.T) {
	s := Summarize([]float64{2, 4, 4, 4, 5, 5, 7, 9})
	if s.N != 8 || s.Mean != 5 || math.Abs(s.Variance-32.0/7) > 1e-12 {
		t.Errorf("Summarize = %+v", s)
	}
	// Large offsets keep their precision.
	s = Summarize([]float64{1e9 + 4, 1e9 + 7, 1e9 + 13, 1e9 + 16})
	if math.Abs(s.Variance-30) > 1e-6 {
		t.Errorf("variance with an offset = %v, want 30", s.Variance)
	}
}

// Reference values: the chi-square goodness-of-fit test from a standard statistics package.
func TestSampleRatioMismatch(t *testing.T) {
	for _, c := range []struct {
		counts, weights []int64
		chi2, p         float64
		mismatch        bool
	}{
		{[]int64{5000, 5000}, []int64{1, 1}, 0, 1, false},
		{[]int64{5000, 5200}, []int64{1, 1}, 3.9215686274509802, 0.0476703806561615, false},
		{[]int64{10120, 9880}, []int64{5000, 5000}, 2.88, 0.08968602177036435, false},
		{[]int64{4000, 3000, 3100}, []int64{4000, 3000, 3000}, 2.31023102310231, 0.31502114622043514, false},
		{[]int64{821, 2179}, []int64{1, 3}, 8.961777777777778, 0.002756864952602785, false},
		// About 1% more players in one arm of a hundred thousand: flagged.
		{[]int64{50100, 49000}, []int64{5000, 5000}, 12.209889001009081, 0.0004753686249460386, true},
	} {
		r, err := SampleRatioMismatch(c.counts, c.weights)
		if err != nil {
			t.Fatal(err)
		}
		if c.chi2 == 0 {
			if r.ChiSquare != 0 || r.PValue != 1 {
				t.Errorf("%v: %+v", c.counts, r)
			}
		} else {
			near(t, "chi2", r.ChiSquare, c.chi2, 1e-12)
			near(t, "p", r.PValue, c.p, 1e-10)
		}
		if r.Mismatch != c.mismatch || r.DF != len(c.counts)-1 {
			t.Errorf("%v: mismatch %v df %d", c.counts, r.Mismatch, r.DF)
		}
	}

	// A zero-weight variant with players in it is a mismatch however the rest look.
	if r, _ := SampleRatioMismatch([]int64{100, 100, 1}, []int64{1, 1, 0}); !r.Mismatch {
		t.Error("players in a zero-weight variant not flagged")
	}
	// And one with none adds no degree of freedom.
	if r, _ := SampleRatioMismatch([]int64{100, 100, 0}, []int64{1, 1, 0}); r.Mismatch || r.DF != 1 {
		t.Errorf("empty zero-weight variant: %+v", r)
	}
	for _, bad := range [][2][]int64{{{1}, {1}}, {{1, 2}, {1}}, {{-1, 2}, {1, 1}}, {{1, 2}, {0, 0}}} {
		if _, err := SampleRatioMismatch(bad[0], bad[1]); !errors.Is(err, ErrInput) {
			t.Errorf("%v: err = %v", bad, err)
		}
	}
}
