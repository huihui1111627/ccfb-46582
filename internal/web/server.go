// Package web serves the tank-reconciliation dashboard: a JSON API plus an
// embedded single-page front end (no external dependencies).
package web

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"

	"tankrecon/internal/recon"
	"tankrecon/internal/store"
)

//go:embed static
var staticFS embed.FS

type server struct {
	dataDir  string
	reconDir string
	fleet    fleetFile
}

type fleetFile struct {
	Stations []stationJSON `json:"stations"`
	Tanks    []tankJSON    `json:"tanks"`
	Days     int           `json:"days"`
	TickMin  int           `json:"tick_min"`
}

type stationJSON struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	TankIDs []string `json:"tank_ids"`
}

type tankJSON struct {
	TankID      string  `json:"tank_id"`
	StationID   string  `json:"station_id"`
	ProductCode string  `json:"product_code"`
	CapacityL   float64 `json:"capacity_l"`
	SurveyTilt  float64 `json:"survey_tilt_rad"`
	NominalR    float64 `json:"nominal_r_mm"`
	NominalL    float64 `json:"nominal_l_mm"`
	NominalD    float64 `json:"nominal_d_mm"`
	NozzleCount int     `json:"nozzle_count"`
}

// Serve starts the dashboard HTTP server.
func Serve(dataDir, reconDir, addr string) error {
	s := &server{dataDir: dataDir, reconDir: reconDir}
	if err := s.loadFleet(); err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/fleet", s.handleFleet)
	mux.HandleFunc("GET /api/tank/", s.handleTank)
	mux.HandleFunc("GET /api/acceptance", s.handleAcceptance)

	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		return err
	}
	mux.Handle("GET /", http.FileServer(http.FS(sub)))

	fmt.Fprintf(os.Stderr, "dashboard listening on http://localhost%s\n", addr)
	return http.ListenAndServe(addr, mux)
}

func (s *server) loadFleet() error {
	b, err := os.ReadFile(filepath.Join(s.dataDir, "fleet.json"))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, &s.fleet)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func (s *server) handleFleet(w http.ResponseWriter, r *http.Request) {
	type tankSummary struct {
		TankID       string  `json:"tank_id"`
		StationID    string  `json:"station_id"`
		ProductCode  string  `json:"product_code"`
		CapacityL    float64 `json:"capacity_l"`
		Diagnosis    string  `json:"diagnosis"`
		Note         string  `json:"note"`
		LeakAlarm    int     `json:"leak_alarm_day"`
		LeakDetected bool    `json:"leak_detected"`
		BiasEst      float64 `json:"dispenser_bias_est"`
	}
	out := struct {
		Days     int           `json:"days"`
		Stations []stationJSON `json:"stations"`
		Tanks    []tankSummary `json:"tanks"`
	}{Days: s.fleet.Days, Stations: s.fleet.Stations}

	for _, t := range s.fleet.Tanks {
		sum := tankSummary{
			TankID: t.TankID, StationID: t.StationID,
			ProductCode: t.ProductCode, CapacityL: t.CapacityL,
		}
		if rb, err := os.ReadFile(filepath.Join(s.reconDir, "tanks", t.TankID+".json")); err == nil {
			var rr recon.TankResult
			if json.Unmarshal(rb, &rr) == nil {
				sum.Diagnosis = rr.Diagnosis
				sum.Note = rr.DiagnosisNote
				sum.LeakDetected = rr.Leak.Detected
				sum.LeakAlarm = rr.Leak.AlarmDay
				sum.BiasEst = rr.DispenserBiasEst
			}
		}
		out.Tanks = append(out.Tanks, sum)
	}
	sort.Slice(out.Tanks, func(i, j int) bool { return out.Tanks[i].TankID < out.Tanks[j].TankID })
	writeJSON(w, out)
}

func (s *server) handleTank(w http.ResponseWriter, r *http.Request) {
	// /api/tank/{id}?from=DAY&to=DAY
	id := r.URL.Path[len("/api/tank/"):]
	if id == "" {
		http.Error(w, "tank id required", http.StatusBadRequest)
		return
	}
	from, to := 0, s.fleet.Days
	if v := r.URL.Query().Get("from"); v != "" {
		fmt.Sscanf(v, "%d", &from)
	}
	if v := r.URL.Query().Get("to"); v != "" {
		fmt.Sscanf(v, "%d", &to)
	}

	// Reconciliation result (daily attribution).
	var rr recon.TankResult
	rb, err := os.ReadFile(filepath.Join(s.reconDir, "tanks", id+".json"))
	if err != nil {
		http.Error(w, "tank not found: "+id, http.StatusNotFound)
		return
	}
	if err := json.Unmarshal(rb, &rr); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Gauge series, downsampled to hourly for transfer size.
	gauges, err := store.ReadGaugeFile(filepath.Join(s.dataDir, "gauges"), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sales, err := store.ReadSalesFile(filepath.Join(s.dataDir, "sales"), id)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	delivs, _ := store.ReadAllDeliveries(filepath.Join(s.dataDir, "deliveries.jsonl"))

	type gaugePoint struct {
		Minute uint32  `json:"minute"`
		Height float32 `json:"height_mm"`
		Volume float32 `json:"volume_l"`
		Temp   float32 `json:"temp_c"`
	}
	type salesPoint struct {
		Minute uint32  `json:"minute"`
		Std    float32 `json:"std_l"`
		Actual float32 `json:"actual_l"`
		Temp   float32 `json:"temp_c"`
	}
	const dayMin = 288 * 5
	gOut := make([]gaugePoint, 0, (to-from)*24)
	for _, g := range gauges {
		day := int(g.Minute) / dayMin
		if day < from || day >= to {
			continue
		}
		// 12 samples/hour → keep every 12th (hourly) plus slosh event detail.
		if (g.Minute/5)%12 == 0 {
			gOut = append(gOut, gaugePoint{g.Minute, g.Height, g.Volume, g.Temp})
		}
	}
	sOut := make([]salesPoint, 0)
	for _, sl := range sales {
		day := int(sl.Minute) / dayMin
		if day < from || day >= to {
			continue
		}
		sOut = append(sOut, salesPoint{sl.Minute, sl.Std, sl.Actual, sl.Temp})
	}
	dOut := make([]store.DeliveryEvent, 0)
	for _, d := range delivs {
		if d.TankID != id {
			continue
		}
		day := int(d.StartMinute) / dayMin
		if day >= from && day < to {
			dOut = append(dOut, d)
		}
	}

	daily := make([]recon.DailyResult, 0, to-from)
	for _, d := range rr.Daily {
		if d.Day >= from && d.Day < to {
			daily = append(daily, d)
		}
	}
	writeJSON(w, map[string]any{
		"tank_id":        id,
		"days":           s.fleet.Days,
		"gauges":         gOut,
		"sales":          sOut,
		"deliveries":     dOut,
		"daily":          daily,
		"diagnosis":      rr.Diagnosis,
		"note":           rr.DiagnosisNote,
		"leak":           rr.Leak,
		"table_curve":    rr.TableCurve,
		"dispenser_bias": rr.DispenserBiasEst,
		"residual_sigma": rr.ResidualSigma,
	})
}

func (s *server) handleAcceptance(w http.ResponseWriter, r *http.Request) {
	p := filepath.Join(filepath.Dir(s.reconDir), "report", "acceptance.json")
	b, err := os.ReadFile(p)
	if err != nil {
		http.Error(w, "acceptance report not found; run `tankrecon acceptance` first",
			http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(b)
}
