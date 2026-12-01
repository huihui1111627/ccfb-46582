package sim

import (
	"math"
	"testing"

	"tankrecon/internal/phys"
)

func TestFleetFaultCounts(t *testing.T) {
	fleet := BuildFleet(FleetParams{Stations: 20, TanksPerStation: 3,
		TableFaults: 4, DispenserFaults: 5, LeakFaults: 3, TiltTanks: 10})
	if len(fleet.Tanks) != 60 {
		t.Fatalf("tanks = %d", len(fleet.Tanks))
	}
	counts := map[string]int{}
	tilts := 0
	for _, tk := range fleet.Tanks {
		counts[tk.Fault]++
		if math.Abs(tk.TiltRad) > 1e-9 {
			tilts++
		}
	}
	if counts[FaultTable] != 4 || counts[FaultDispenser] != 5 || counts[FaultLeak] != 3 {
		t.Fatalf("fault counts = %v", counts)
	}
	if tilts != 10 {
		t.Fatalf("tilted tanks = %d", tilts)
	}
	// Fault sets must be disjoint.
	seen := map[string]bool{}
	for _, tk := range fleet.Tanks {
		if tk.Fault != FaultNone {
			if seen[tk.TankID] {
				t.Fatal("overlapping faults")
			}
			seen[tk.TankID] = true
		}
	}
}

func TestMassBalance(t *testing.T) {
	// Healthy tank over 60 days: closing stock must equal opening +
	// deliveries - sales - evaporation (all expressed in mass).
	spec := BuildFleet(FleetParams{Stations: 4}).Tanks[0]
	spec.Fault = FaultNone
	spec.LeakRateLh = 0
	res := RunTank(spec, 60)
	if len(res.Truth) != 60 {
		t.Fatalf("truth rows = %d", len(res.Truth))
	}
	first, last := res.Truth[0], res.Truth[59]
	var sales, deliv, evap float64
	for _, d := range res.Truth {
		sales += d.SalesStdL
		deliv += d.DeliveredStd
		evap += d.EvapStdL
	}
	got := last.CloseMassKg - first.OpenMassKg
	want := (deliv - sales - evap) * spec.Product.Rho20
	if math.Abs(got-want) > math.Max(1, math.Abs(want)*1e-9) {
		t.Fatalf("mass balance residual %.4f kg (got %.1f want %.1f)", got-want, got, want)
	}
}

func TestLeakAccumulates(t *testing.T) {
	spec := BuildFleet(FleetParams{Stations: 4}).Tanks[0]
	spec.Fault = FaultLeak
	spec.LeakRateLh = 2.0
	spec.LeakStartDay = 10
	res := RunTank(spec, 30)
	var leakBefore, leakAfter float64
	for _, d := range res.Truth {
		if d.Day < 10 {
			leakBefore += d.LeakStdL
		} else {
			leakAfter += d.LeakStdL
		}
	}
	if leakBefore != 0 {
		t.Fatalf("leak before start = %.2f", leakBefore)
	}
	// 20 days * 48 L/day ≈ 960 L actual; std differs only slightly.
	if leakAfter < 900 || leakAfter > 1050 {
		t.Fatalf("cumulative leak = %.1f", leakAfter)
	}
}

func TestGaugeAndSalesShape(t *testing.T) {
	spec := BuildFleet(FleetParams{Stations: 4}).Tanks[0]
	res := RunTank(spec, 14)
	if len(res.Gauges) != 14*TicksPerDay {
		t.Fatalf("gauge samples = %d", len(res.Gauges))
	}
	// Heights must stay inside the physical band.
	for _, gr := range res.Gauges {
		if gr.Height < 0 || gr.Height > float32(2*spec.Geom.R)+1 {
			t.Fatalf("height out of band: %.1f", gr.Height)
		}
	}
	// Overnight sales should be much smaller than the evening peak.
	byHour := map[int]float64{}
	for _, s := range res.Sales {
		h := int(s.Minute / 60)
		byHour[h%24] += float64(s.Std)
	}
	if byHour[3] >= byHour[18] {
		t.Fatalf("night sales %.0f not below peak %.0f", byHour[3], byHour[18])
	}
}

func TestTemperatureSeasonality(t *testing.T) {
	spec := BuildFleet(FleetParams{Stations: 4}).Tanks[0]
	res := RunTank(spec, 365)
	avg := func(fromDay int) float64 {
		sum, n := 0.0, 0
		for _, g := range res.Gauges {
			d := int(g.Minute / uint32(TicksPerDay*TickMin))
			if d >= fromDay && d < fromDay+30 {
				sum += float64(g.Temp)
				n++
			}
		}
		return sum / float64(n)
	}
	winter, summer := avg(15), avg(196)
	if summer-winter < 10 {
		t.Fatalf("seasonal swing too small: winter %.1f summer %.1f", winter, summer)
	}
}

func TestTableFaultIsPlausible(t *testing.T) {
	fleet := BuildFleet(FleetParams{Stations: 30, TanksPerStation: 3, TableFaults: 8})
	for _, tk := range fleet.Tanks {
		if tk.Fault != FaultTable {
			continue
		}
		truth := phys.NewCalibTable(phys.TankGeom{R: tk.Geom.R, L: tk.Geom.L, D: tk.Geom.D})
		maxErr := 0.0
		for i, h := range tk.Table.Heights {
			rel := math.Abs(tk.Table.Volumes[i]-truth.Volumes[i]) / truth.Volumes[i]
			if rel > maxErr {
				maxErr = rel
			}
			if h > 0 && tk.Table.Volumes[i] <= 0 {
				t.Fatal("faulty table not positive")
			}
		}
		if maxErr < 0.002 || maxErr > 0.03 {
			t.Fatalf("table fault magnitude %.4f outside design band", maxErr)
		}
	}
}
