package recon

import (
	"math"

	"tankrecon/internal/phys"
	"tankrecon/internal/store"
)

const (
	ticksPerDay = 288
	tickMin     = 5
	// Reading window: 6 samples (30 min) around midnight for stable open/close.
	stableWindow = 3
)

// ReconcileTank runs the full daily reconciliation and fault diagnosis for
// one tank from production data alone.
func ReconcileTank(meta TankMeta, gauges []store.GaugeRecord,
	sales []store.SalesRecord, deliveries []store.DeliveryEvent, days int) *TankResult {

	p := phys.Products[meta.ProductCode]
	res := &TankResult{
		TankID:      meta.TankID,
		StationID:   meta.StationID,
		ProductCode: meta.ProductCode,
		CapacityL:   meta.CapacityL,
		TiltRad:     meta.SurveyTilt,
	}

	// Hourly sales indexed by hour index for fast daily aggregation.
	hourSales := map[uint32]store.SalesRecord{}
	for _, s := range sales {
		hourSales[s.Minute] = s
	}
	// Deliveries grouped by day.
	delivByDay := map[int][]store.DeliveryEvent{}
	for _, d := range deliveries {
		day := int(d.StartMinute) / (ticksPerDay * tickMin)
		delivByDay[day] = append(delivByDay[day], d)
	}

	for day := 0; day < days; day++ {
		dayStart := uint32(day * ticksPerDay * tickMin)
		dayEnd := uint32((day + 1) * ticksPerDay * tickMin)

		// Open: samples strictly inside the new day (forward-looking window)
		// so the previous day's last sample can never leak in. Close: the
		// last samples of the day (backward-looking window). Both use the
		// median and reject slosh outliers.
		openG := stableGauge(gauges, dayStart, stableWindow)
		closeG := stableGaugeBefore(gauges, dayEnd, stableWindow)

		openActual, openStd, _ := stdVolume(float64(openG.Height), float64(openG.Temp), meta, p)
		closeActual, closeStd, _ := stdVolume(float64(closeG.Height), float64(closeG.Temp), meta, p)
		openNaive := meta.Table.Volume(float64(openG.Height))
		closeNaive := meta.Table.Volume(float64(closeG.Height))

		// Aggregate the day's sales.
		var daySalesStd, daySalesActual float64
		for h := dayStart; h < dayEnd; h += 60 {
			if s, ok := hourSales[h]; ok {
				daySalesStd += float64(s.Std)
				daySalesActual += float64(s.Actual)
			}
		}

		// Deliveries inside the day: BOL std litres and concurrent sales.
		var delivStd, concurrentStd, delivBOLStd, delivActual float64
		var hasDeliv bool
		var delivGaugeStd float64
		for _, ev := range delivByDay[day] {
			hasDeliv = true
			delivBOLStd += ev.BOLStdL
			delivActual += ev.BOLActualL
			concurrentStd += ev.ConcurrentStdL
			// Gauge-derived receipt: post minus pre stable readings in
			// standard litres, with concurrent dispenser sales added back.
			preG := stableGauge(gauges, ev.PreStableMin, stableWindow)
			postG := stableGauge(gauges, ev.PostStableMin, stableWindow)
			_, preStd, _ := stdVolume(float64(preG.Height), float64(preG.Temp), meta, p)
			_, postStd, _ := stdVolume(float64(postG.Height), float64(postG.Temp), meta, p)
			delivGaugeStd += postStd - preStd + ev.ConcurrentStdL
		}
		delivStd = delivBOLStd

		// Signed variance with the loss-is-negative convention used
		// throughout the engine: actual close minus book-expected close
		// (open + receipts − sales). A leak or over-registering meter makes
		// the physical stock smaller than the book → negative variance.
		variance := closeStd - (openStd + delivStd - daySalesStd)
		// Naive field baseline: table litres only — no VCF, no tilt
		// correction; BOL in truck actual litres, sales in nozzle actuals.
		naive := closeNaive - (openNaive + delivActualNaive(delivByDay[day]) -
			daySalesActual)

		// Midday mean level fraction for table-error modelling.
		noon := dayStart + 12*60
		mid := stableGauge(gauges, noon, 12)
		levelFrac := float64(mid.Height) / (2 * meta.NominalGeom.R)

		d := DailyResult{
			TankID:             meta.TankID,
			Day:                day,
			OpenHeightMM:       float64(openG.Height),
			CloseHeightMM:      float64(closeG.Height),
			OpenTempC:          float64(openG.Temp),
			CloseTempC:         float64(closeG.Temp),
			MeanLevelFrac:      clampF(levelFrac, 0.02, 0.98),
			OpenStd:            openStd,
			CloseStd:           closeStd,
			SalesStd:           daySalesStd,
			DeliveredStd:       delivStd,
			OpenActual:         openActual,
			CloseActual:        closeActual,
			SalesActual:        daySalesActual,
			DeliveredActual:    delivActual,
			VarianceStd:        variance,
			VarianceNaive:      naive,
			HasDelivery:        hasDeliv,
			DeliveryBOLStd:     delivBOLStd,
			DeliveryGaugeStd:   delivGaugeStd,
			DeliveryVariance:   delivBOLStd - delivGaugeStd,
			ConcurrentSalesStd: concurrentStd,
		}
		res.Daily = append(res.Daily, d)
	}

	diagnose(res, meta, p)
	return res
}

func evs(ev []store.DeliveryEvent) []store.DeliveryEvent { return ev }

func delivActualNaive(evs []store.DeliveryEvent) float64 {
	s := 0.0
	for _, e := range evs {
		s += e.BOLActualL
	}
	return s
}

func clampF(x, lo, hi float64) float64 {
	return math.Max(lo, math.Min(hi, x))
}
