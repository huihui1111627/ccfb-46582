// Package recon is the reconciliation and fault-attribution engine. It sees
// only production-facing data (gauges, dispenser totals, delivery documents,
// the station's own calibration table and surveyed tilt) — never the
// simulator's hidden ground truth.
package recon

import (
	"math"
	"sort"

	"tankrecon/internal/phys"
	"tankrecon/internal/store"
)

// DailyResult is one tank-day reconciliation.
// All volumes are standard litres (20 °C) unless suffixed Naive/Actual.
type DailyResult struct {
	TankID string `json:"tank_id"`
	Day    int    `json:"day"`

	OpenHeightMM  float64 `json:"open_height_mm"`
	CloseHeightMM float64 `json:"close_height_mm"`
	OpenTempC     float64 `json:"open_temp_c"`
	CloseTempC    float64 `json:"close_temp_c"`
	MeanLevelFrac float64 `json:"mean_level_frac"`

	OpenStd      float64 `json:"open_std"`
	CloseStd     float64 `json:"close_std"`
	SalesStd     float64 `json:"sales_std"`
	DeliveredStd float64 `json:"delivered_std"`

	// Actual-litre counterparts (at the measured temperatures), used to
	// quantify the temperature correction contribution.
	OpenActual      float64 `json:"open_actual"`
	CloseActual     float64 `json:"close_actual"`
	SalesActual     float64 `json:"sales_actual"`
	DeliveredActual float64 `json:"delivered_actual"`

	// Signed book variance: positive = apparent gain, negative = loss.
	VarianceStd   float64 `json:"variance_std"`
	VarianceNaive float64 `json:"variance_naive"`

	// Attribution of VarianceStd, summing to VarianceStd (L).
	TempEffect      float64 `json:"temp_effect"`
	TiltEffect      float64 `json:"tilt_effect"`
	TableEffect     float64 `json:"table_effect"`
	DispenserEffect float64 `json:"dispenser_effect"`
	EvapEffect      float64 `json:"evap_effect"`
	LeakEffect      float64 `json:"leak_effect"`
	Unexplained     float64 `json:"unexplained"`

	HasDelivery        bool    `json:"has_delivery"`
	DeliveryBOLStd     float64 `json:"delivery_bol_std"`
	DeliveryGaugeStd   float64 `json:"delivery_gauge_std"`
	DeliveryVariance   float64 `json:"delivery_variance"`
	ConcurrentSalesStd float64 `json:"concurrent_sales_std"`
}

// TableCurvePoint is one node of the fitted calibration error curve:
// error fraction of table volume at a given level fraction.
type TableCurvePoint struct {
	LevelFrac float64 `json:"level_frac"`
	ErrorFrac float64 `json:"error_frac"`
}

// LeakFinding describes a detected slow leak.
type LeakFinding struct {
	Detected        bool    `json:"detected"`
	AlarmDay        int     `json:"alarm_day"`
	EstStartDay     int     `json:"est_start_day"`
	RateLh          float64 `json:"rate_lh"`
	CumulativeLossL float64 `json:"cumulative_loss_l"`
	DetectionLag    int     `json:"detection_lag"`
}

// TankResult is the full diagnosis of one tank.
type TankResult struct {
	TankID      string  `json:"tank_id"`
	StationID   string  `json:"station_id"`
	ProductCode string  `json:"product_code"`
	CapacityL   float64 `json:"capacity_l"`
	TiltRad     float64 `json:"tilt_rad"`

	Daily []DailyResult `json:"daily"`

	// Fitted model.
	DispenserBiasEst float64           `json:"dispenser_bias_est"`
	TableCurve       []TableCurvePoint `json:"table_curve"`
	Leak             LeakFinding       `json:"leak"`
	ResidualSigma    float64           `json:"residual_sigma"`

	// Final label: none | table | dispenser | leak | ambiguous.
	Diagnosis     string `json:"diagnosis"`
	DiagnosisNote string `json:"diagnosis_note"`
}

// TankMeta is the platform-visible metadata for a tank (no hidden truth).
type TankMeta struct {
	TankID      string
	StationID   string
	ProductCode string
	Table       phys.CalibTable
	NominalGeom phys.TankGeom
	SurveyTilt  float64 // installation survey, radians
	CapacityL   float64
}

// xyPoint is a weighted (x, y) observation for robust line fitting.
type xyPoint struct{ x, y, w float64 }

// levelPoint is one observation for the calibration-error curve fit.
type levelPoint struct {
	x, yv, day, sale float64
}

// stableGauge returns the stable reading built from the w samples at or
// after targetMinute (forward-looking), so a day-open reading never contains
// the previous day's samples. Slosh outliers are rejected by median + 4 mm.
func stableGauge(gauges []store.GaugeRecord, targetMinute uint32, w int) store.GaugeRecord {
	idx := sort.Search(len(gauges), func(i int) bool { return gauges[i].Minute >= targetMinute })
	if idx >= len(gauges) {
		idx = len(gauges) - 1
	}
	hi := idx + w
	if hi > len(gauges) {
		hi = len(gauges)
	}
	return medianRecord(gauges[idx:hi], targetMinute)
}

// stableGaugeBefore returns the stable reading from the w samples strictly
// before targetMinute (used for day-close so the next day's open window can
// never overlap it).
func stableGaugeBefore(gauges []store.GaugeRecord, targetMinute uint32, w int) store.GaugeRecord {
	idx := sort.Search(len(gauges), func(i int) bool { return gauges[i].Minute >= targetMinute })
	lo := idx - w
	if lo < 0 {
		lo = 0
	}
	if lo >= idx {
		lo = idx - 1
	}
	return medianRecord(gauges[lo:idx], targetMinute)
}

func medianRecord(window []store.GaugeRecord, targetMinute uint32) store.GaugeRecord {
	heights := make([]float64, len(window))
	temps := make([]float64, len(window))
	for i, g := range window {
		heights[i] = float64(g.Height)
		temps[i] = float64(g.Temp)
	}
	medH := median(heights)
	// Drop slosh/noise outliers (> 4 mm from the median), then re-median.
	// Allocate fresh slices: reusing heights[:0] would overwrite the source
	// array in place and corrupt the parallel temps slice as well.
	var keptH, keptT []float64
	for i, h := range heights {
		if math.Abs(h-medH) <= 4 {
			keptH = append(keptH, h)
			keptT = append(keptT, temps[i])
		}
	}
	if len(keptH) == 0 {
		keptH, keptT = heights, temps
	}
	return store.GaugeRecord{
		Minute: targetMinute,
		Height: float32(median(keptH)),
		Temp:   float32(median(keptT)),
	}
}

func median(xs []float64) float64 {
	cp := append([]float64(nil), xs...)
	sort.Float64s(cp)
	n := len(cp)
	if n == 0 {
		return 0
	}
	if n%2 == 1 {
		return cp[n/2]
	}
	return 0.5 * (cp[n/2-1] + cp[n/2])
}

// stdVolume converts a gauge reading into standard litres using the station
// table, the surveyed tilt correction and the fuel VCF.
func stdVolume(h, tempC float64, meta TankMeta, p phys.Product) (actual, std, tiltFactor float64) {
	tabV := meta.Table.Volume(h)
	tf := meta.NominalGeom.TiltCorrection(h) // geometry carries the surveyed tilt
	actual = tabV * tf
	std = phys.ToStd(actual, p.Alpha, tempC)
	return actual, std, tf
}
