// Package store defines the on-disk record formats. Production-facing data
// (what a real data platform would hold: gauges, sales, deliveries, tank
// metadata) lives separately from hidden ground truth, so the reconciliation
// engine has no accidental access to simulated internals.
package store

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
)

// Epoch is the simulated time origin: 2026-01-01 00:00 local. All timestamps
// are stored as uint32 minutes since this origin (covers > 8000 years).
const EpochMinutes = 0

// GaugeRecord is one ATG (automatic tank gauge) sample.
// Binary layout, little-endian, 16 bytes:
//
//	u32 minute | f32 gaugeHeightMM | f32 actualVolumeL | f32 tempC
type GaugeRecord struct {
	Minute uint32
	Height float32
	Volume float32 // actual (temperature-dependent) litres, table-based
	Temp   float32
}

// SalesRecord is one hour of dispenser totals per tank.
// Binary layout, little-endian, 16 bytes:
//
//	u32 minute (start of hour) | f32 actualL | f32 stdL | f32 nozzleTempC
type SalesRecord struct {
	Minute uint32
	Actual float32
	Std    float32
	Temp   float32
}

// DeliveryEvent is one truck unload, serialised as JSON lines.
type DeliveryEvent struct {
	TankID         string  `json:"tank_id"`
	StartMinute    uint32  `json:"start_minute"`
	EndMinute      uint32  `json:"end_minute"`
	BOLActualL     float64 `json:"bol_actual_l"` // bill of lading, truck temperature
	BOLStdL        float64 `json:"bol_std_l"`
	TruckTempC     float64 `json:"truck_temp_c"`
	PreStableMin   uint32  `json:"pre_stable_min"` // stable gauge chosen by platform
	PostStableMin  uint32  `json:"post_stable_min"`
	PreHeightMM    float64 `json:"pre_height_mm"`
	PostHeightMM   float64 `json:"post_height_mm"`
	ConcurrentStdL float64 `json:"concurrent_std_l"` // sales during the window
}

// TruthDay is the hidden daily ground truth for one tank.
type TruthDay struct {
	TankID       string  `json:"tank_id"`
	Day          int     `json:"day"`
	OpenMassKg   float64 `json:"open_mass_kg"`
	CloseMassKg  float64 `json:"close_mass_kg"`
	OpenStdL     float64 `json:"open_std_l"`
	CloseStdL    float64 `json:"close_std_l"`
	SalesStdL    float64 `json:"sales_std_l"`     // truly delivered std volume
	DeliveredStd float64 `json:"delivered_std_l"` // truly unloaded std volume
	LeakStdL     float64 `json:"leak_std_l"`
	EvapStdL     float64 `json:"evap_std_l"`
	LeakActive   bool    `json:"leak_active"`
	PhysicalLoss float64 `json:"physical_loss_std_l"` // leak + evap, positive
}

// TankTruth is the immutable hidden configuration of a simulated tank.
type TankTruth struct {
	TankID         string  `json:"tank_id"`
	StationID      string  `json:"station_id"`
	ProductCode    string  `json:"product_code"`
	TrueR          float64 `json:"true_r_mm"`
	TrueL          float64 `json:"true_l_mm"`
	TrueD          float64 `json:"true_d_mm"`
	TrueTiltRad    float64 `json:"true_tilt_rad"`
	CapacityL      float64 `json:"capacity_l"`
	Fault          string  `json:"fault"`
	TableFaultMode string  `json:"table_fault_mode,omitempty"`
	TableFaultP1   float64 `json:"table_fault_p1,omitempty"`
	TableFaultP2   float64 `json:"table_fault_p2,omitempty"`
	TableFaultP3   float64 `json:"table_fault_p3,omitempty"`
	DispenserBias  float64 `json:"dispenser_bias"`
	LeakRateLh     float64 `json:"leak_rate_lh"`
	LeakStartDay   int     `json:"leak_start_day"`
	ClimateOffset  float64 `json:"climate_offset"`
	DailyStdSales  float64 `json:"daily_std_sales"`
	NozzleCount    int     `json:"nozzle_count"`
}

func writeAll(path string, bytes []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, bytes, 0o644)
}

// WriteGaugeFile stores a tank's gauge series as a compact binary blob.
func WriteGaugeFile(dir, tankID string, recs []GaugeRecord) error {
	buf := make([]byte, 0, len(recs)*16)
	for _, r := range recs {
		buf = binary.LittleEndian.AppendUint32(buf, r.Minute)
		buf = appendFloat32(buf, r.Height)
		buf = appendFloat32(buf, r.Volume)
		buf = appendFloat32(buf, r.Temp)
	}
	return writeAll(filepath.Join(dir, tankID+".gauge.bin"), buf)
}

// WriteSalesFile stores hourly dispenser totals.
func WriteSalesFile(dir, tankID string, recs []SalesRecord) error {
	buf := make([]byte, 0, len(recs)*16)
	for _, r := range recs {
		buf = binary.LittleEndian.AppendUint32(buf, r.Minute)
		buf = appendFloat32(buf, r.Actual)
		buf = appendFloat32(buf, r.Std)
		buf = appendFloat32(buf, r.Temp)
	}
	return writeAll(filepath.Join(dir, tankID+".sales.bin"), buf)
}

func appendFloat32(b []byte, f float32) []byte {
	return binary.LittleEndian.AppendUint32(b, math.Float32bits(f))
}

// ReadGaugeFile loads a gauge series.
func ReadGaugeFile(dir, tankID string) ([]GaugeRecord, error) {
	b, err := os.ReadFile(filepath.Join(dir, tankID+".gauge.bin"))
	if err != nil {
		return nil, err
	}
	n := len(b) / 16
	recs := make([]GaugeRecord, n)
	for i := range recs {
		o := i * 16
		recs[i] = GaugeRecord{
			Minute: binary.LittleEndian.Uint32(b[o:]),
			Height: math.Float32frombits(binary.LittleEndian.Uint32(b[o+4:])),
			Volume: math.Float32frombits(binary.LittleEndian.Uint32(b[o+8:])),
			Temp:   math.Float32frombits(binary.LittleEndian.Uint32(b[o+12:])),
		}
	}
	return recs, nil
}

// ReadSalesFile loads hourly sales records.
func ReadSalesFile(dir, tankID string) ([]SalesRecord, error) {
	b, err := os.ReadFile(filepath.Join(dir, tankID+".sales.bin"))
	if err != nil {
		return nil, err
	}
	n := len(b) / 16
	recs := make([]SalesRecord, n)
	for i := range recs {
		o := i * 16
		recs[i] = SalesRecord{
			Minute: binary.LittleEndian.Uint32(b[o:]),
			Actual: math.Float32frombits(binary.LittleEndian.Uint32(b[o+4:])),
			Std:    math.Float32frombits(binary.LittleEndian.Uint32(b[o+8:])),
			Temp:   math.Float32frombits(binary.LittleEndian.Uint32(b[o+12:])),
		}
	}
	return recs, nil
}

// AppendJSONL appends one JSON line to a file.
func AppendJSONL(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	if err := enc.Encode(v); err != nil {
		return err
	}
	return w.Flush()
}

// ReadJSONL reads all JSON lines into the given slice pointer.
func ReadJSONL(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return json.NewDecoder(f).Decode(v)
}

// ReadAllDeliveries loads every delivery event.
func ReadAllDeliveries(path string) ([]DeliveryEvent, error) {
	var out []DeliveryEvent
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	for dec.More() {
		var e DeliveryEvent
		if err := dec.Decode(&e); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// ReadAllTruthDays loads hidden daily ground truth.
func ReadAllTruthDays(path string) ([]TruthDay, error) {
	var out []TruthDay
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	for dec.More() {
		var t TruthDay
		if err := dec.Decode(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}
