package stats

import (
	"math"
	"testing"
)

// The reference values in this package's tests were computed with a standard statistics
// package (the normal, t and chi-square distributions and the incomplete gamma and beta
// functions of a widely used scientific library, in double precision) and are hard-coded here.
// The tolerances are relative unless a test says otherwise.

func near(t *testing.T, what string, got, want, tol float64) {
	t.Helper()
	if math.IsNaN(got) {
		t.Errorf("%s = NaN, want %v", what, want)
		return
	}
	scale := math.Max(math.Abs(want), 1e-300)
	if math.Abs(got-want)/scale > tol {
		t.Errorf("%s = %.17g, want %.17g (relative error %.3g > %.1g)", what, got, want, math.Abs(got-want)/scale, tol)
	}
}

func TestNormalCDF(t *testing.T) {
	for _, c := range []struct{ x, want float64 }{
		{-6, 9.865876450376946e-10},
		{-3.5, 0.00023262907903552502},
		{-1.959963984540054, 0.025},
		{-1, 0.15865525393145707},
		{0, 0.5},
		{0.5, 0.6914624612740131},
		{1.644853626951472, 0.95},
		{2.5, 0.9937903346742238},
		{5, 0.9999997133484281},
	} {
		near(t, "NormalCDF", NormalCDF(c.x), c.want, 1e-13)
		near(t, "NormalSF", NormalSF(-c.x), c.want, 1e-13)
	}
}

func TestNormalQuantile(t *testing.T) {
	for _, c := range []struct{ p, want float64 }{
		{1e-10, -6.361340902404056},
		{0.001, -3.090232306167813},
		{0.025, -1.9599639845400545},
		{0.2, -0.8416212335729142},
		{0.8, 0.8416212335729143},
		{0.975, 1.959963984540054},
		{0.999, 3.090232306167813},
		{1 - 1e-9, 5.997807019601637},
	} {
		near(t, "NormalQuantile", NormalQuantile(c.p), c.want, 1e-12)
	}
	if NormalQuantile(0.5) != 0 {
		t.Errorf("NormalQuantile(0.5) = %v", NormalQuantile(0.5))
	}
	if !math.IsInf(NormalQuantile(0), -1) || !math.IsInf(NormalQuantile(1), 1) || !math.IsNaN(NormalQuantile(1.5)) {
		t.Error("NormalQuantile edges wrong")
	}
}

func TestRegularizedGamma(t *testing.T) {
	for _, c := range []struct{ a, x, want float64 }{
		{0.5, 0.2, 0.47291074313446196},
		{1, 1, 0.6321205588285577},
		{3, 2.5, 0.45618688411667035},
		{10, 12, 0.7576078383294875},
		{50, 40, 0.07033506665939494},
		{2.5, 0.001, 9.50853459860793e-09},
	} {
		near(t, "P", RegularizedGammaP(c.a, c.x), c.want, 1e-12)
		near(t, "Q", RegularizedGammaQ(c.a, c.x), 1-c.want, 1e-11)
	}
	if !math.IsNaN(RegularizedGammaP(0, 1)) || !math.IsNaN(RegularizedGammaP(1, -1)) {
		t.Error("RegularizedGammaP accepts a ≤ 0 or x < 0")
	}
}

func TestRegularizedBeta(t *testing.T) {
	for _, c := range []struct{ a, b, x, want float64 }{
		{0.5, 0.5, 0.3, 0.36901011956554536},
		{2, 3, 0.4, 0.5248},
		{10, 0.5, 0.9, 0.15164090963470994},
		{1.5, 20, 0.05, 0.44342120168569027},
		{50, 60, 0.45, 0.4642352914306031},
		{5, 5, 0.5, 0.5},
	} {
		near(t, "I", RegularizedBeta(c.x, c.a, c.b), c.want, 1e-12)
	}
	if RegularizedBeta(0, 2, 3) != 0 || RegularizedBeta(1, 2, 3) != 1 || !math.IsNaN(RegularizedBeta(0.5, -1, 3)) {
		t.Error("RegularizedBeta edges wrong")
	}
}

func TestStudentT(t *testing.T) {
	for _, c := range []struct{ t, df, want float64 }{
		{-2.5, 3, 0.04385332350403278},
		{0.7, 1, 0.6944001122142147},
		{1.5, 2.5, 0.8760817734568519},
		{2.0, 10, 0.9633059826146299},
		{-1.2, 30.7, 0.11965906468106648},
		{3.3, 120, 0.9993633500061743},
		{0, 7, 0.5},
		{10, 4, 0.999718998188642},
	} {
		near(t, "StudentTCDF", StudentTCDF(c.t, c.df), c.want, 1e-12)
	}
	for _, c := range []struct{ p, df, want float64 }{
		{0.975, 1, 12.706204736174694},
		{0.975, 5, 2.5705818356363146},
		{0.995, 12.3, 3.0410295709435236},
		{0.95, 60, 1.6706488649046363},
		{0.025, 8, -2.3060041352041662},
		{0.975, 1000, 1.9623390808264083},
	} {
		near(t, "StudentTQuantile", StudentTQuantile(c.p, c.df), c.want, 1e-10)
	}
	// Large df tends to the normal.
	near(t, "t(1e7) vs normal", StudentTQuantile(0.975, 1e7), NormalQuantile(0.975), 1e-6)
}

func TestChiSquare(t *testing.T) {
	for _, c := range []struct{ x, k, want float64 }{
		{0.5, 1, 0.47950012218695337},
		{3.841458820694124, 1, 0.05},
		{10.83, 1, 0.0009986863791802592},
		{5.99, 2, 0.05003662708658629},
		{15, 4, 0.004701217146256585},
		{40, 30, 0.10486428110798468},
		{100, 80, 0.064570368921133},
		{0.01, 3, 0.9997348349413444},
		{200, 150, 0.003973185970821635},
	} {
		near(t, "ChiSquareSF", ChiSquareSF(c.x, c.k), c.want, 1e-11)
		near(t, "ChiSquareCDF", ChiSquareCDF(c.x, c.k), 1-c.want, 1e-11)
	}
	if ChiSquareSF(0, 3) != 1 || ChiSquareCDF(0, 3) != 0 {
		t.Error("chi-square at 0 wrong")
	}
}
