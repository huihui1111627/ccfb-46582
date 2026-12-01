package sim

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"tankrecon/internal/phys"
	"tankrecon/internal/store"
)

// RunFleet simulates every tank and writes production data under dataDir and
// hidden ground truth under truthDir.
func RunFleet(fleet *Fleet, days int, dataDir, truthDir string) error {
	if err := os.MkdirAll(filepath.Join(dataDir, "gauges"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "sales"), 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(truthDir, 0o755); err != nil {
		return err
	}

	// Fleet-level metadata visible to the platform.
	type tankMeta struct {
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
	metas := make([]tankMeta, 0, len(fleet.Tanks))
	for _, t := range fleet.Tanks {
		metas = append(metas, tankMeta{
			TankID:      t.TankID,
			StationID:   t.StationID,
			ProductCode: t.Product.Code,
			CapacityL:   t.Geom.FullCapacity(),
			SurveyTilt:  t.TiltRad,
			NominalR:    t.Geom.R,
			NominalL:    t.Geom.L,
			NominalD:    t.Geom.D,
			Table:       t.Table,
			NozzleCount: t.NozzleCount,
		})
	}
	meta := map[string]any{
		"stations": fleet.Stations,
		"tanks":    metas,
		"days":     days,
		"tick_min": TickMin,
	}
	if b, err := json.MarshalIndent(meta, "", "  "); err != nil {
		return err
	} else if err := os.WriteFile(filepath.Join(dataDir, "fleet.json"), b, 0o644); err != nil {
		return err
	}

	workers := runtime.NumCPU()
	if workers > 8 {
		workers = 8
	}
	jobs := make(chan *TankSpec)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for spec := range jobs {
				res := RunTank(spec, days)
				if err := persistTank(res, dataDir, truthDir); err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
				}
			}
		}()
	}
	for _, t := range fleet.Tanks {
		jobs <- t
	}
	close(jobs)
	wg.Wait()
	return firstErr
}

func persistTank(res *TankResult, dataDir, truthDir string) error {
	id := res.Spec.TankID
	if err := store.WriteGaugeFile(filepath.Join(dataDir, "gauges"), id, res.Gauges); err != nil {
		return err
	}
	if err := store.WriteSalesFile(filepath.Join(dataDir, "sales"), id, res.Sales); err != nil {
		return err
	}
	delivPath := filepath.Join(dataDir, "deliveries.jsonl")
	for i := range res.Delivs {
		if err := store.AppendJSONL(delivPath, res.Delivs[i]); err != nil {
			return err
		}
	}
	truthPath := filepath.Join(truthDir, "daily.jsonl")
	for i := range res.Truth {
		if err := store.AppendJSONL(truthPath, res.Truth[i]); err != nil {
			return err
		}
	}
	tt := store.TankTruth{
		TankID:         id,
		StationID:      res.Spec.StationID,
		ProductCode:    res.Spec.Product.Code,
		TrueR:          res.Spec.Geom.R,
		TrueL:          res.Spec.Geom.L,
		TrueD:          res.Spec.Geom.D,
		TrueTiltRad:    res.Spec.TiltRad,
		CapacityL:      res.Spec.Geom.FullCapacity(),
		Fault:          res.Spec.Fault,
		TableFaultMode: res.Spec.TableFault.Mode,
		TableFaultP1:   res.Spec.TableFault.Frac + res.Spec.TableFault.Slope,
		TableFaultP2:   res.Spec.TableFault.BandAmp,
		TableFaultP3:   res.Spec.TableFault.BandLo + res.Spec.TableFault.BandHi,
		DispenserBias:  res.Spec.DispenserBias,
		LeakRateLh:     res.Spec.LeakRateLh,
		LeakStartDay:   res.Spec.LeakStartDay,
		ClimateOffset:  res.Spec.ClimateOffset,
		DailyStdSales:  res.Spec.DailyStdSales,
		NozzleCount:    res.Spec.NozzleCount,
	}
	return store.AppendJSONL(filepath.Join(truthDir, "tanks.jsonl"), tt)
}
