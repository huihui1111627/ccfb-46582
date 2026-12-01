// Package report orchestrates the end-to-end pipeline (simulation,
// reconciliation, acceptance scoring) and persists machine-readable results.
package report

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"tankrecon/internal/phys"
	"tankrecon/internal/recon"
	"tankrecon/internal/sim"
	"tankrecon/internal/store"
)

// fleetFile mirrors the platform-visible metadata written by the simulator.
type fleetFile struct {
	Stations []sim.StationSpec `json:"stations"`
	Tanks    []tankMetaJSON    `json:"tanks"`
	Days     int               `json:"days"`
	TickMin  int               `json:"tick_min"`
}

type tankMetaJSON struct {
	TankID      string          `json:"tank_id"`
	StationID   string          `json:"station_id"`
	ProductCode string          `json:"product_code"`
	CapacityL   float64         `json:"capacity_l"`
	SurveyTilt  float64         `json:"survey_tilt_rad"`
	NominalR    float64         `json:"nominal_r_mm"`
	NominalL    float64         `json:"nominal_l_mm"`
	NominalD    float64         `json:"nominal_d_mm"`
	Table       phys.CalibTable `json:"calibration_table"`
	NozzleCount int             `json:"nozzle_count"`
}

func loadFleet(dataDir string) (*fleetFile, error) {
	b, err := os.ReadFile(filepath.Join(dataDir, "fleet.json"))
	if err != nil {
		return nil, err
	}
	var f fleetFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

// RunSimulation generates the synthetic fleet data.
func RunSimulation(stations, days int, dataDir, truthDir string) error {
	params := sim.DefaultFleetParams()
	params.Stations = stations
	params.TanksPerStation = 3
	// Keep fault counts proportional when shrinking the fleet for quick runs.
	if stations < 108 {
		scale := float64(stations*3) / float64(108*3)
		params.TableFaults = max(1, int(8*scale+0.5))
		params.DispenserFaults = max(1, int(10*scale+0.5))
		params.LeakFaults = max(1, int(6*scale+0.5))
		params.TiltTanks = max(2, int(64*scale+0.5))
	}
	fleet := sim.BuildFleet(params)
	fmt.Fprintf(os.Stderr, "simulating %d stations, %d tanks, %d days ...\n",
		stations, len(fleet.Tanks), days)
	if err := sim.RunFleet(fleet, days, dataDir, truthDir); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "  production data -> %s\n  hidden truth    -> %s\n",
		dataDir, truthDir)
	return nil
}

// RunReconciliation runs the diagnosis on every tank and writes one JSON
// file per tank plus a fleet summary into outDir.
func RunReconciliation(dataDir, outDir string) error {
	fleet, err := loadFleet(dataDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(outDir, "tanks"), 0o755); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "reconciling %d tanks ...\n", len(fleet.Tanks))

	workers := runtime.NumCPU()
	if workers > 8 {
		workers = 8
	}
	jobs := make(chan tankMetaJSON)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for m := range jobs {
				if err := reconcileOne(dataDir, outDir, fleet.Days, m); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
				}
			}
		}()
	}
	for _, m := range fleet.Tanks {
		jobs <- m
	}
	close(jobs)
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	fmt.Fprintf(os.Stderr, "  reconciliation -> %s\n", outDir)
	return nil
}

func reconcileOne(dataDir, outDir string, days int, m tankMetaJSON) error {
	gauges, err := store.ReadGaugeFile(filepath.Join(dataDir, "gauges"), m.TankID)
	if err != nil {
		return err
	}
	sales, err := store.ReadSalesFile(filepath.Join(dataDir, "sales"), m.TankID)
	if err != nil {
		return err
	}
	delivs, err := store.ReadAllDeliveries(filepath.Join(dataDir, "deliveries.jsonl"))
	if err != nil {
		return err
	}
	tankDelivs := make([]store.DeliveryEvent, 0)
	for _, d := range delivs {
		if d.TankID == m.TankID {
			tankDelivs = append(tankDelivs, d)
		}
	}
	geom := phys.TankGeom{R: m.NominalR, L: m.NominalL, D: m.NominalD, Tilt: m.SurveyTilt}
	meta := recon.TankMeta{
		TankID:      m.TankID,
		StationID:   m.StationID,
		ProductCode: m.ProductCode,
		Table:       m.Table,
		NominalGeom: geom,
		SurveyTilt:  m.SurveyTilt,
		CapacityL:   m.CapacityL,
	}
	res := recon.ReconcileTank(meta, gauges, sales, tankDelivs, days)
	b, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(outDir, "tanks", m.TankID+".json"), b, 0o644)
}
