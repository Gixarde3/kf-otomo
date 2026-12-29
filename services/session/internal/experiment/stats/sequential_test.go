package stats

import (
	"errors"
	"math"
	"math/rand/v2"
	"testing"
)

// simulate runs reps experiments in which control players convert at pA and treatment players
// at pB, looking after every batch players per variant, up to looks looks. It returns the share
// of experiments the mSPRT ever rejected in, and the share a fixed-sample two-proportion z test
// read at every look ever rejected in (the mistake the mSPRT exists to prevent).
func simulate(t *testing.T, seed uint64, reps, looks, batch int, pA, pB, alpha, tau float64) (msprt, peeking float64) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	var rejected, peeked int
	for range reps {
		s, err := NewSequentialProportions(alpha, tau)
		if err != nil {
			t.Fatal(err)
		}
		var xA, xB, n int64
		sawM, sawP := false, false
		for range looks {
			for range batch {
				if rng.Float64() < pA {
					xA++
				}
				if rng.Float64() < pB {
					xB++
				}
			}
			n += int64(batch)
			look, err := s.Observe(xA, n, xB, n)
			if err != nil {
				t.Fatal(err)
			}
			sawM = sawM || look.Reject
			if fixed, err := TwoProportions(xA, n, xB, n, alpha); err == nil && fixed.PValue < alpha {
				sawP = true
			}
		}
		if sawM {
			rejected++
		}
		if sawP {
			peeked++
		}
	}
	return float64(rejected) / float64(reps), float64(peeked) / float64(reps)
}

// TestSequentialTypeIError is the property the test is used for: in A/A experiments (both
// variants the same) watched a hundred times each, the mSPRT rejects in at most about alpha of
// them, where reading a fixed-sample test at every look rejects in several times alpha. The seed
// is fixed, so the numbers are the same on every run; the bounds leave three standard errors of
// the simulation's own noise.
func TestSequentialTypeIError(t *testing.T) {
	const reps, alpha = 2000, 0.05
	se := math.Sqrt(alpha * (1 - alpha) / reps)
	for _, c := range []struct {
		name string
		p    float64
		tau  float64
	}{
		{"30% retention, planned for five points", 0.30, 0.05},
		{"8% conversion, planned for one point", 0.08, 0.01},
	} {
		t.Run(c.name, func(t *testing.T) {
			msprt, peeking := simulate(t, 20261124, reps, 100, 50, c.p, c.p, alpha, c.tau)
			t.Logf("false positives over 100 looks: mSPRT %.4f, fixed test at every look %.4f", msprt, peeking)
			if msprt > alpha+3*se {
				t.Errorf("mSPRT type-I error %.4f exceeds alpha %.2f + 3 SE", msprt, alpha)
			}
			if peeking < 3*alpha {
				t.Errorf("fixed test read at every look rejected in %.4f, want the well-known inflation (> %.2f)", peeking, 3*alpha)
			}
		})
	}
}

// TestSequentialPower: a real five-point lift over 30% (the planning example, which needs 1374
// players per variant at a single look) is found by 5000 players per variant in nearly every
// experiment, and with a positive sign.
func TestSequentialPower(t *testing.T) {
	msprt, _ := simulate(t, 7, 500, 100, 50, 0.30, 0.35, 0.05, 0.05)
	t.Logf("mSPRT power at 5000 per variant: %.3f", msprt)
	if msprt < 0.9 {
		t.Errorf("power %.3f, want at least 0.9", msprt)
	}
}

func TestSequentialPValueIsMonotone(t *testing.T) {
	s, _ := NewSequentialProportions(0.05, 0.05)
	rng := rand.New(rand.NewPCG(1, 2))
	var xA, xB, n int64
	prev := 1.0
	for range 200 {
		for range 20 {
			if rng.Float64() < 0.3 {
				xA++
			}
			if rng.Float64() < 0.33 {
				xB++
			}
		}
		n += 20
		look, err := s.Observe(xA, n, xB, n)
		if err != nil {
			t.Fatal(err)
		}
		if look.PValue > prev || look.PValue > 1 || look.PValue < 0 {
			t.Fatalf("p-value went from %v to %v", prev, look.PValue)
		}
		// The interval excludes 0 exactly when this look's Λ is past 1/α.
		if excl := !look.Interval.Contains(0); excl != (look.Lambda >= 1/0.05) {
			t.Fatalf("interval %v vs Λ %v disagree", look.Interval, look.Lambda)
		}
		prev = look.PValue
	}
	if s.Looks() != 200 {
		t.Errorf("Looks = %d", s.Looks())
	}
}

func TestSequentialEdges(t *testing.T) {
	if _, err := NewSequentialProportions(0, 0.05); !errors.Is(err, ErrInput) {
		t.Error("alpha 0 accepted")
	}
	if _, err := NewSequentialProportions(0.05, 0); !errors.Is(err, ErrInput) {
		t.Error("tau 0 accepted")
	}
	s, _ := NewSequentialProportions(0.05, 0.05)
	look, err := s.Observe(0, 0, 0, 0)
	if err != nil || look.Lambda != 1 || look.PValue != 1 || look.Reject {
		t.Errorf("empty look: %+v %v", look, err)
	}
	look, _ = s.Observe(10, 10, 10, 10)
	if look.Lambda != 1 || look.PValue != 1 {
		t.Errorf("no variance: %+v", look)
	}
	if _, err := s.Observe(11, 10, 0, 10); !errors.Is(err, ErrInput) {
		t.Error("count above total accepted")
	}
}
