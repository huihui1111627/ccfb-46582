package phys

import (
	"math"
	"testing"
)

func approx(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestFlatTankFullAndHalf(t *testing.T) {
	// R=1400 mm, L=9000 mm barrel, D=700 mm heads.
	g := TankGeom{R: 1400, L: 9000, D: 700}
	full := g.FullCapacity()
	got := g.VolumeAtGauge(2 * g.R)
	if !approx(got, full, full*1e-6) {
		t.Fatalf("full volume: got %.3f want %.3f", got, full)
	}
	// At h = R the wet area of every slice is half the circle, so the
	// volume must be exactly half capacity regardless of head shape.
	half := g.VolumeAtGauge(g.R)
	if !approx(half, full/2, full*1e-6) {
		t.Fatalf("half volume: got %.3f want %.3f", half, full/2)
	}
	// Empty.
	if v := g.VolumeAtGauge(0); !approx(v, 0, 1e-6) {
		t.Fatalf("empty volume = %.4f", v)
	}
}

func TestFlatTankAnalyticBarrel(t *testing.T) {
	// Pure cylinder (no heads): volume at height h has a closed form.
	g := TankGeom{R: 1000, L: 5000, D: 1} // effectively a pure cylinder
	for _, h := range []float64{250, 500, 900, 1200, 1750} {
		want := wetArea(g.R, h-g.R) * g.L / 1e6
		got := g.VolumeAtGauge(h)
		if !approx(got, want, math.Max(0.01, want*2e-3)) {
			t.Errorf("h=%d got %.2f want %.2f", int(h), got, want)
		}
	}
}

func TestTiltHalfVolumeAndInversion(t *testing.T) {
	flat := TankGeom{R: 1400, L: 9000, D: 700}
	tilt := flat
	tilt.Tilt = 0.01 // ~0.57°
	// Central symmetry: at h = R the free surface passes through the origin,
	// and pairing slices at ±x gives exactly half the capacity.
	if v := tilt.VolumeAtGauge(tilt.R); !approx(v, flat.FullCapacity()/2, flat.FullCapacity()*2e-4) {
		t.Errorf("tilted half = %.2f want %.2f", v, flat.FullCapacity()/2)
	}
	// Inversion uses a 10 mm lookup with linear interpolation; tolerance
	// 0.05 % is an order of magnitude below the ATG sensor noise floor.
	for _, v := range []float64{5000, 15000, 30000, 45000, 55000} {
		h := tilt.GaugeAtVolume(v)
		back := tilt.VolumeAtGauge(h)
		if !approx(back, v, math.Max(5, v*5e-4)) {
			t.Errorf("inversion at v=%.0f: got %.2f", v, back)
		}
	}
}

func TestTiltCorrectionRecoversTrueVolume(t *testing.T) {
	flat := TankGeom{R: 1400, L: 9000, D: 700}
	tilt := flat
	tilt.Tilt = 0.012
	tab := NewCalibTable(flat) // station's table was strapped flat
	for h := 100.0; h < 2*flat.R-100; h += 137 {
		trueV := tilt.VolumeAtGauge(h)
		corrected := tab.Volume(h) * tilt.TiltCorrection(h)
		if !approx(corrected, trueV, trueV*2e-3) {
			t.Errorf("h=%.0f corrected %.1f vs true %.1f", h, corrected, trueV)
		}
	}
	if c := tilt.TiltCorrection(400); math.Abs(c-1) < 1e-4 {
		t.Error("tilt correction should be non-trivial at low level")
	}
}

func TestTableInterpolationError(t *testing.T) {
	g := TankGeom{R: 1400, L: 9000, D: 700}
	tab := NewCalibTable(g)
	maxRel := 0.0
	// PCHIP on a smooth 10 mm table; check the operating band (the bottom
	// 10 mm is a physical dead band the tank never operates in).
	for h := 20.0; h < 2*g.R-20; h += 3.7 {
		truth := g.VolumeAtGauge(h)
		got := tab.Volume(h)
		rel := math.Abs(got-truth) / truth
		if rel > maxRel {
			maxRel = rel
		}
	}
	// PCHIP on a 10 mm table with 0.1 L quantisation: well under 0.2 %,
	// and orders of magnitude better than linear interpolation of the same
	// table near the curved head sections.
	if maxRel > 2e-3 {
		t.Fatalf("max interpolation relative error %.5f", maxRel)
	}
}

func TestTableMonotone(t *testing.T) {
	g := TankGeom{R: 1200, L: 8000, D: 600}
	tab := NewCalibTable(g)
	prev := -1.0
	for h := 10.0; h <= 2*g.R; h += 1 {
		v := tab.Volume(h)
		if v < prev-1e-3 { // tolerance 1 mL; drops smaller than that are float noise on plateaus
			t.Fatalf("non-monotone table at h=%.0f: %.6f < %.6f", h, v, prev)
		}
		prev = v
	}
}

func TestVCFRoundTrip(t *testing.T) {
	p := Gas92
	v20 := 10000.0
	for _, T := range []float64{-20, -5, 8, 20, 35, 42} {
		va := ToActual(v20, p.Alpha, T)
		back := ToStd(va, p.Alpha, T)
		if !approx(back, v20, 1e-9) {
			t.Errorf("round trip at T=%.0f: %.6f", T, back)
		}
		mass1 := v20 * p.Rho20
		mass2 := va * DensityAt(p, T)
		if !approx(mass1, mass2, 1e-9) {
			t.Errorf("mass not conserved at T=%.0f", T)
		}
	}
	if VCF(p.Alpha, 20) != 1.0 {
		t.Error("VCF at 20 °C must be 1")
	}
}
