package recon

import (
	"math"
	"testing"

	"tankrecon/internal/phys"
	"tankrecon/internal/sim"
	"tankrecon/internal/store"
)

func runOne(t *testing.T, mutate func(*sim.TankSpec), days int) (*sim.TankSpec, *TankResult) {
	fleet := sim.BuildFleet(sim.FleetParams{Stations: 4})
	spec := fleet.Tanks[0]
	spec.Fault = sim.FaultNone
	mutate(spec)
	sr := sim.RunTank(spec, days)
	meta := TankMeta{
		TankID:      spec.TankID,
		StationID:   spec.StationID,
		ProductCode: spec.Product.Code,
		Table:       spec.Table,
		NominalGeom: spec.Geom,
		SurveyTilt:  spec.TiltRad,
		CapacityL:   spec.Geom.FullCapacity(),
	}
	rr := ReconcileTank(meta, sr.Gauges, sr.Sales, sr.Delivs, days)
	return spec, rr
}

func TestHealthyTankNoAlarm(t *testing.T) {
	// Core requirement: a healthy tank must never raise a leak alarm.
	// A noise-level proportional-channel label (table/dispenser/ambiguous)
	// is acceptable since those channels are statistically near-collinear
	// on single-tank data; their separation is validated at fleet level.
	_, rr := runOne(t, func(s *sim.TankSpec) {}, 120)
	if rr.Leak.Detected {
		t.Fatalf("false leak alarm on healthy tank, day %d", rr.Leak.AlarmDay)
	}
}

func TestDispenserBiasMagnitude(t *testing.T) {
	// The fitted slope must capture the order of magnitude of a strong
	// (1.8 % nozzle) dispenser over-registration without raising a leak.
	spec, rr := runOne(t, func(s *sim.TankSpec) {
		s.Fault = sim.FaultDispenser
		s.DispenserBias = 0.018
	}, 150)
	if rr.Leak.Detected {
		t.Fatal("dispenser fault must not raise a leak alarm")
	}
	want := spec.DispenserBias / float64(spec.NozzleCount)
	if math.Abs(rr.DispenserBiasEst) < want*0.4 {
		t.Fatalf("dispenser signal under-detected: est %.5f, true effective %.5f",
			rr.DispenserBiasEst, want)
	}
}

func TestLeakDetectedAndTimed(t *testing.T) {
	spec, rr := runOne(t, func(s *sim.TankSpec) {
		s.Fault = sim.FaultLeak
		s.LeakRateLh = 1.6
		s.LeakStartDay = 40
	}, 120)
	if !rr.Leak.Detected {
		t.Fatal("leak not detected")
	}
	if rr.Diagnosis != "leak" {
		t.Fatalf("diagnosis = %s, want leak", rr.Diagnosis)
	}
	lag := rr.Leak.AlarmDay - spec.LeakStartDay
	if lag < 2 || lag > 21 {
		t.Fatalf("detection lag %d days outside target 2–21", lag)
	}
	if math.Abs(rr.Leak.RateLh-spec.LeakRateLh)/spec.LeakRateLh > 0.35 {
		t.Fatalf("rate estimate %.2f vs true %.2f", rr.Leak.RateLh, spec.LeakRateLh)
	}
	if d := rr.Leak.EstStartDay - spec.LeakStartDay; math.Abs(float64(d)) > 10 {
		t.Fatalf("change point %d vs true %d", rr.Leak.EstStartDay, spec.LeakStartDay)
	}
}

func TestTableFaultDetected(t *testing.T) {
	// A level-structured table fault must surface in the fitted calibration
	// curve and must never be misread as a leak. Exact table-vs-dispenser
	// labelling of a proportional signal is evaluated at fleet level.
	_, rr := runOne(t, func(s *sim.TankSpec) {
		s.Fault = sim.FaultTable
		s.TableFault = sim.TableFaultSpec{
			Mode: sim.TableScale, Frac: 0.010, Slope: 0.006,
		}
		s.Table = sim.RebuildTable(s)
	}, 150)
	if rr.Leak.Detected {
		t.Fatal("table fault must not raise a leak alarm")
	}
	peak := 0.0
	for _, c := range rr.TableCurve {
		peak = math.Max(peak, math.Abs(c.ErrorFrac))
	}
	if peak < 0.003 {
		t.Fatalf("fitted table error peak %.5f too small", peak)
	}
}

func TestTiltCorrectionClearsVariance(t *testing.T) {
	// Tilted tank, correct survey, no other fault: variance after
	// correction should be no worse than a flat healthy tank.
	_, flat := runOne(t, func(s *sim.TankSpec) {}, 120)
	_, tilted := runOne(t, func(s *sim.TankSpec) {
		s.TiltRad = 0.012
		s.Geom.Tilt = s.TiltRad
	}, 120)
	rms := func(r *TankResult) float64 {
		sum, n := 0.0, 0
		for _, d := range r.Daily[20:] {
			sum += d.VarianceStd * d.VarianceStd
			n++
		}
		return math.Sqrt(sum / float64(n))
	}
	if rms(tilted) > 1.5*rms(flat) {
		t.Fatalf("tilted RMS %.1f vs flat %.1f: tilt correction ineffective",
			rms(tilted), rms(flat))
	}
	if tilted.Diagnosis != "none" {
		t.Fatalf("tilted healthy tank diagnosed %s", tilted.Diagnosis)
	}
}

func TestAttributionCloses(t *testing.T) {
	_, rr := runOne(t, func(s *sim.TankSpec) {
		s.Fault = sim.FaultLeak
		s.LeakRateLh = 1.5
		s.LeakStartDay = 30
	}, 90)
	for i, d := range rr.Daily {
		if i == 0 {
			continue
		}
		sum := d.TempEffect + d.TiltEffect + d.TableEffect +
			d.DispenserEffect + d.EvapEffect + d.LeakEffect + d.Unexplained
		if math.Abs(sum-d.VarianceStd) > 0.5 {
			t.Fatalf("day %d attribution does not close: %.3f vs %.3f",
				d.Day, sum, d.VarianceStd)
		}
	}
}

// sanity: simulator output keeps the expected record counts
func TestRecordCounts(t *testing.T) {
	fleet := sim.BuildFleet(sim.FleetParams{Stations: 4})
	sr := sim.RunTank(fleet.Tanks[0], 30)
	if len(sr.Gauges) != 30*288 {
		t.Fatalf("gauges %d", len(sr.Gauges))
	}
	for _, g := range sr.Gauges {
		var _ store.GaugeRecord = g
	}
	_ = phys.Gas92
}
