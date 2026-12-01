// Package sim generates the synthetic but physically consistent station
// data: tank gauges, dispenser sales and truck deliveries, plus hidden
// ground-truth fault parameters used later for acceptance testing.
package sim

import (
	"fmt"
	"math"
	"math/rand/v2"

	"tankrecon/internal/phys"
)

// Fault kinds encoded in the ground truth.
const (
	FaultNone      = "none"
	FaultTable     = "table"     // wrong calibration table
	FaultDispenser = "dispenser" // a nozzle meters systematically wrong
	FaultLeak      = "leak"      // slow physical leak starting mid-run
)

// TableFault sub-modes.
const (
	TableScale = "scale" // whole table off by a fixed fraction
	TableBulge = "bulge" // local middle-band distortion
	TableDrift = "drift" // linear-in-height offset
)

// TableFaultSpec describes how the station's (incorrect) calibration table
// was derived from the true geometry.
type TableFaultSpec struct {
	Mode    string  // scale | bulge | drift
	Frac    float64 // scale: constant fraction
	BandLo  float64 // bulge: lower height fraction
	BandHi  float64 // bulge: upper height fraction
	BandAmp float64 // bulge: peak fraction of volume
	Slope   float64 // drift: fraction per full height
}

// TankSpec is the full hidden configuration of one tank.
type TankSpec struct {
	TankID     string
	StationID  string
	Product    phys.Product
	Geom       phys.TankGeom   // true geometry
	TiltRad    float64         // true physical tilt
	Table      phys.CalibTable // table the station actually uses (may be wrong)
	TableFault TableFaultSpec
	Fault      string
	// Dispenser bias: nozzle meter reads (1+bias) times actual dispensed
	// volume. Positive = meter over-registers (customer charged for more).
	DispenserBias float64
	LeakRateLh    float64 // leak litres per hour (at tank temperature)
	LeakStartDay  int     // simulation day on which the leak begins
	ClimateOffset float64 // station annual mean temperature offset [°C]
	DailyStdSales float64 // average daily standard-litre sales
	NozzleCount   int
	Seed          uint64
}

// StationSpec groups the tanks at one site.
type StationSpec struct {
	ID      string
	Name    string
	TankIDs []string
}

// Fleet is the generated fleet: ordered tank specs plus station index.
type Fleet struct {
	Stations []StationSpec
	Tanks    []*TankSpec
	ByID     map[string]*TankSpec
}

// FleetParams controls fleet generation so tests can build smaller fleets.
type FleetParams struct {
	Stations        int
	TanksPerStation int
	// Fixed fault counts; zero values use the production defaults.
	TableFaults, DispenserFaults, LeakFaults, TiltTanks int
}

// DefaultFleetParams returns the production fleet sizing: 108 stations,
// three tanks each, with the designed number of injected faults.
func DefaultFleetParams() FleetParams {
	return FleetParams{
		Stations:        108,
		TanksPerStation: 3,
		TableFaults:     8,
		DispenserFaults: 10,
		LeakFaults:      6,
		TiltTanks:       64,
	}
}

// BuildFleet deterministically constructs the simulated fleet.
func BuildFleet(p FleetParams) *Fleet {
	if p.TanksPerStation == 0 {
		p.TanksPerStation = 3
	}
	if p.Stations == 0 {
		p.Stations = 108
	}

	fleet := &Fleet{ByID: map[string]*TankSpec{}}
	products := []phys.Product{phys.Gas92, phys.Gas95, phys.Diesel}

	nTanks := p.Stations * p.TanksPerStation
	if p.TableFaults+p.DispenserFaults+p.LeakFaults+p.TiltTanks > nTanks {
		panic("sim: fault tank counts exceed fleet size")
	}
	// One deterministic stream for structural decisions; each tank also
	// gets its own seeded stream for time-series noise.
	rng := rand.New(rand.NewPCG(20260101, 42))

	// Choose fault tanks without overlap.
	perm := rng.Perm(nTanks)
	pick := func(n int, from int) int { // consumes n indices starting at `from`
		return from + n
	}
	idxTable := perm[:p.TableFaults]
	cursor := pick(p.TableFaults, 0)
	idxDisp := perm[cursor : cursor+p.DispenserFaults]
	cursor += p.DispenserFaults
	idxLeak := perm[cursor : cursor+p.LeakFaults]
	cursor += p.LeakFaults
	idxTilt := perm[cursor : cursor+p.TiltTanks]

	isFault := map[int]string{}
	tableMode := map[int]TableFaultSpec{}
	for _, i := range idxTable {
		isFault[i] = FaultTable
	}
	for _, i := range idxDisp {
		isFault[i] = FaultDispenser
	}
	for _, i := range idxLeak {
		isFault[i] = FaultLeak
	}
	tiltSet := map[int]bool{}
	for _, i := range idxTilt {
		tiltSet[i] = true
	}

	// Table fault modes: 3 weak-scale (level-gradient, the realistic form of
	// a strapped-table bias), 3 bulge, 2 drift. Magnitudes 0.4–1.5 %. A pure
	// constant-scale error is statistically collinear with a dispenser bias,
	// so even the "scale" cases carry a mild height-dependent gradient that
	// a real strapping error exhibits but a meter fault cannot.
	for k, i := range idxTable {
		sign := 1.0
		if k%2 == 1 {
			sign = -1
		}
		switch {
		case k < 3:
			tableMode[i] = TableFaultSpec{
				Mode: TableScale, Frac: sign * (0.004 + 0.004*rng.Float64()),
				Slope: sign * (0.004 + 0.003*rng.Float64()),
			}
		case k < 6:
			tableMode[i] = TableFaultSpec{
				Mode: TableBulge, BandLo: 0.25 + 0.1*rng.Float64(),
				BandHi:  0.7 + 0.1*rng.Float64(),
				BandAmp: sign * (0.006 + 0.006*rng.Float64()),
			}
		default:
			tableMode[i] = TableFaultSpec{
				Mode: TableDrift, Slope: sign * (0.006 + 0.006*rng.Float64()),
			}
		}
	}

	for s := 0; s < p.Stations; s++ {
		st := StationSpec{
			ID:   fmt.Sprintf("ST%03d", s+1),
			Name: fmt.Sprintf("第%d加油站", s+1),
		}
		// Climate band: coastal warm, inland cold — drives the winter/summer
		// contrast; range roughly -6 °C..+5 °C around the national mean.
		climate := -6.0 + 11.0*float64(s)/float64(p.Stations-1) + rng.Float64()*1.5
		for k := 0; k < p.TanksPerStation; k++ {
			ti := s*p.TanksPerStation + k
			tankID := fmt.Sprintf("%s-T%d", st.ID, k+1)
			prod := products[k%3]

			// Typical underground horizontal tank: radius 1.35–1.55 m,
			// barrel 8–10 m, heads 0.65–0.75 m. Capacity ≈ 50–75 kL.
			R := 1350 + rng.Float64()*200
			L := 8000 + rng.Float64()*2000
			D := 650 + rng.Float64()*100
			tilt := 0.0
			if tiltSet[ti] {
				// 0.25°–0.9°, either direction.
				tilt = (0.25 + 0.65*rng.Float64()) * math.Pi / 180
				if rng.Float64() < 0.5 {
					tilt = -tilt
				}
			}
			geom := phys.TankGeom{R: R, L: L, D: D, Tilt: tilt}
			table := buildStationTable(geom, tableMode[ti], isFault[ti] == FaultTable)

			spec := &TankSpec{
				TankID:        tankID,
				StationID:     st.ID,
				Product:       prod,
				Geom:          geom,
				TiltRad:       tilt,
				Table:         table,
				TableFault:    tableMode[ti],
				Fault:         FaultNone,
				ClimateOffset: climate,
				// Cap daily throughput so a full tank covers at least six
				// days of sales — a realistic constraint that keeps the
				// reorder logic physically feasible.
				DailyStdSales: math.Min(dailySales(prod, rng), geom.FullCapacity()/6),
				NozzleCount:   2 + rng.IntN(2), // 2–3 nozzles per tank
				Seed:          1000003*uint64(ti+1) + 77,
			}
			if f, ok := isFault[ti]; ok {
				spec.Fault = f
			}
			if spec.Fault == FaultDispenser {
				// One nozzle over-registers by 0.8–2.0 %; fleet-level this
				// appears as a tank bias of bias/NozzleCount.
				spec.DispenserBias = 0.008 + 0.012*rng.Float64()
			}
			if spec.Fault == FaultLeak {
				// 0.8–2.2 L/h ≈ 19–53 L/day: invisible on any single day,
				// unmistakable over a week or two.
				spec.LeakRateLh = 0.8 + 1.4*rng.Float64()
				spec.LeakStartDay = 120 + rng.IntN(60) // starts May–Jun
			}
			fleet.Tanks = append(fleet.Tanks, spec)
			fleet.ByID[tankID] = spec
			st.TankIDs = append(st.TankIDs, tankID)
		}
		fleet.Stations = append(fleet.Stations, st)
	}
	return fleet
}

// RebuildTable regenerates the station table for a spec after its
// TableFault has been changed directly (used by focused unit tests).
func RebuildTable(spec *TankSpec) phys.CalibTable {
	return buildStationTable(spec.Geom, spec.TableFault, spec.Fault == FaultTable)
}

func dailySales(p phys.Product, rng *rand.Rand) float64 {
	base := map[string]float64{
		phys.Gas92.Code:  9000,
		phys.Gas95.Code:  6500,
		phys.Diesel.Code: 12000,
	}[p.Code]
	return base * (0.7 + 0.6*rng.Float64())
}

// buildStationTable returns the table the station reconciliation system has
// on file. Healthy tanks get the exact geometric table. Faulty tanks get a
// deliberately distorted one, still monotone and plausible-looking.
func buildStationTable(g phys.TankGeom, f TableFaultSpec, faulty bool) phys.CalibTable {
	flat := phys.TankGeom{R: g.R, L: g.L, D: g.D} // tables are always strapped flat
	tab := phys.NewCalibTable(flat)
	if !faulty {
		return tab
	}
	hMax := 2 * g.R
	for i, h := range tab.Heights {
		x := h / hMax
		delta := 0.0
		switch f.Mode {
		case TableScale:
			// Constant offset plus a mild height-dependent gradient.
			delta = f.Frac + f.Slope*x
		case TableBulge:
			if x >= f.BandLo && x <= f.BandHi {
				u := (x - f.BandLo) / (f.BandHi - f.BandLo)
				delta = f.BandAmp * 4 * u * (1 - u) // parabolic bump, zero at edges
			}
		case TableDrift:
			delta = f.Slope * x
		}
		tab.Volumes[i] = math.Max(0, tab.Volumes[i]*(1+delta))
	}
	return tab
}
