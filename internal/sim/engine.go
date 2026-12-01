package sim

import (
	"math"
	"math/rand/v2"

	"tankrecon/internal/phys"
	"tankrecon/internal/store"
)

const (
	// TickMin is the simulation step: 5 minutes.
	TickMin      = 5
	TicksPerHour = 12
	TicksPerDay  = 288
	// GaugeSensorMM is the ATG height sensor 1σ noise.
	GaugeSensorMM = 1.2
	// TempSensorC is the temperature probe 1σ noise.
	TempSensorC = 0.15
)

// TankResult bundles everything one tank's simulation produced.
type TankResult struct {
	Spec   *TankSpec
	Gauges []store.GaugeRecord
	Sales  []store.SalesRecord
	Delivs []store.DeliveryEvent
	Truth  []store.TruthDay
}

// RunTank simulates days days (starting 2026-01-01) for one tank.
func RunTank(spec *TankSpec, days int) *TankResult {
	rng := rand.New(rand.NewPCG(spec.Seed, spec.Seed^0x9e3779b97f4a7c15))
	g := spec.Geom
	p := spec.Product
	capL := g.FullCapacity()

	res := &TankResult{Spec: spec}

	// Initial stock: 70–90 % of capacity (realistic opening inventory).
	initFrac := 0.70 + 0.20*rng.Float64()
	initTemp := groundTemp(spec, 0, 0) + 1
	mass := initFrac * capL * phys.DensityAt(p, initTemp) // kg
	tankTemp := initTemp

	// Slosh state following a delivery: damped oscillation added to height.
	sloshAmp := 0.0
	sloshPhase := 0.0
	const sloshTauMin = 35.0
	const sloshPeriodMin = 11.0

	// Pending delivery, set when the day-start check decides to unload.
	type pending struct {
		startTick int
		bollStd   float64
		truckTemp float64
	}
	var pend *pending

	// Hourly sales accumulators.
	var hourActualMeter, hourActualTrue, hourStdMeter, hourStdTrue float64
	hourNozzleTemp := 0.0

	// Daily accumulators (ground truth).
	dayOpenMass, dayOpenStd := mass, mass/p.Rho20
	var daySalesTrueStd, dayDelivStd, dayLeakStd, dayEvapStd float64
	dayLeakActive := false

	// Pre/post delivery bookkeeping for the platform event record.
	var ev *store.DeliveryEvent
	var preStableHeight float64
	var concurrentStd float64
	evSalesStart := -1

	totalTicks := days * TicksPerDay
	for tick := 0; tick < totalTicks; tick++ {
		day := tick / TicksPerDay
		hod := float64(tick%TicksPerDay) * TickMin / 60.0 // hour of day
		minute := uint32(tick * TickMin)

		// ---- schedule today's delivery at the first tick of the day ----
		if tick%TicksPerDay == 0 && day > 0 {
			stdStock := mass / p.Rho20
			// Refill when below either 35 % capacity or 3.5 days of expected
			// sales, whichever is larger — high-turnover diesel tanks need
			// the sales-based floor to avoid running dry before the truck.
			reorderLevel := math.Max(0.35*capL, 3.5*spec.DailyStdSales)
			if stdStock < reorderLevel {
				target := 0.85 * capL
				boll := target - stdStock
				if maxIn := 0.96*capL - stdStock; boll > maxIn {
					boll = maxIn
				}
				// Unload between 04:00 and 06:00 (low-traffic window).
				startTick := tick + (48 + rng.IntN(24))
				pend = &pending{
					startTick: startTick,
					bollStd:   boll,
					truckTemp: truckTemp(spec, day),
				}
			}
		}

		// ---- emergency intra-day delivery if the tank is about to run dry ----
		if pend == nil && day > 0 {
			stdStock := mass / p.Rho20
			// Less than ~0.6 days of sales left: truck arrives within 2–4 h.
			if stdStock < 0.6*spec.DailyStdSales {
				delay := 24 + rng.IntN(24)
				if tick+delay < totalTicks {
					pend = &pending{
						startTick: tick + delay,
						bollStd:   0.85*capL - stdStock,
						truckTemp: truckTemp(spec, day),
					}
				}
			}
		}

		// ---- temperature dynamics (relax toward ground temperature) ----
		gt := groundTemp(spec, day, hod)
		tankTemp = phys.RelaxTemp(tankTemp, gt, TickMin, 36*60)

		// ---- delivery event ----
		if pend != nil && tick == pend.startTick {
			// Stable pre-delivery reading: last quiet gauge before slosh.
			preH := g.GaugeAtVolume(mass / phys.DensityAt(p, tankTemp))
			preStableHeight = preH
			evSalesStart = tick

			inMass := pend.bollStd * p.Rho20
			tankTemp = phys.MixTemp(mass, tankTemp, inMass, pend.truckTemp)
			mass += inMass
			dayDelivStd += pend.bollStd

			ev = &store.DeliveryEvent{
				TankID:       spec.TankID,
				StartMinute:  minute,
				EndMinute:    minute + 25,
				BOLActualL:   phys.ToActual(pend.bollStd, p.Alpha, pend.truckTemp),
				BOLStdL:      pend.bollStd,
				TruckTempC:   pend.truckTemp,
				PreStableMin: minute,
				PreHeightMM:  preStableHeight,
			}
			sloshAmp = 14 + 4*rng.Float64() // mm, peak surface swing
			sloshPhase = 0
			pend = nil
		}
		if sloshAmp > 0.01 {
			sloshAmp *= math.Exp(-float64(TickMin) / sloshTauMin)
			sloshPhase += 2 * math.Pi * TickMin / sloshPeriodMin
		}

		// ---- leak (physical mass leaving the tank) ----
		if spec.Fault == FaultLeak && day >= spec.LeakStartDay {
			dayLeakActive = true
			leakActual := spec.LeakRateLh * TickMin / 60.0
			mass -= leakActual * phys.DensityAt(p, tankTemp)
			dayLeakStd += phys.ToStd(leakActual, p.Alpha, tankTemp)
		}

		// ---- dispenser sales ----
		salesShape := hourlyShape(hod)
		dayScale := weekdayScale(day, rng)
		stdFlow := spec.DailyStdSales * dayScale * salesShape / 60.0 // std L per minute
		stdTrue := stdFlow * TickMin
		// Physical guard: a tank cannot dispense more than it holds. Clamp
		// the tick's actual volume to 99.5 % of available mass so the tank
		// can never go physically negative (which would corrupt the gauge).
		availActual := mass / p.Rho20 // approx std available; refined below
		if stdTrue > 0 && phys.ToActual(stdTrue, p.Alpha, nozzleTemp(spec, day, hod)) > availActual*0.995 {
			stdTrue = phys.ToStd(availActual*0.995, p.Alpha, nozzleTemp(spec, day, hod))
		}
		if stdTrue > 0 {
			nzlTemp := nozzleTemp(spec, day, hod)
			actualTrue := phys.ToActual(stdTrue, p.Alpha, nzlTemp)
			// Final mass-balance clamp.
			if maxActual := mass / phys.DensityAt(p, nzlTemp) * 0.995; actualTrue > maxActual {
				actualTrue = maxActual
				stdTrue = phys.ToStd(actualTrue, p.Alpha, nzlTemp)
			}

			// One biased nozzle among NozzleCount; the rest are exact.
			biasEff := spec.DispenserBias / float64(spec.NozzleCount)
			actualMeter := actualTrue * (1 + biasEff)
			stdMeter := phys.ToStd(actualMeter, p.Alpha, nzlTemp)

			mass -= actualTrue * phys.DensityAt(p, nzlTemp)
			hourActualTrue += actualTrue
			hourStdTrue += stdTrue
			hourActualMeter += actualMeter
			hourStdMeter += stdMeter
			hourNozzleTemp = nzlTemp

			if ev != nil && tick >= evSalesStart {
				concurrentStd += stdMeter
			}
		}

		// ---- evaporative loss (gasoline only, mass out) ----
		// Charged against the day's average stock (mean of opening and
		// closing) so it does not correlate spuriously with the close level.
		if tick%TicksPerDay == TicksPerDay-1 && p.EvapDaily > 0 {
			avgStd := (dayOpenStd + mass/p.Rho20) / 2
			evap := p.EvapDaily * avgStd
			mass -= evap * p.Rho20
			dayEvapStd += evap
		}

		// ---- gauge reading every tick (platform polls every 5 min) ----
		// The reading reflects the state AFTER this tick's flows, so it is
		// stamped at the end of the tick interval.
		trueH := g.GaugeAtVolume(mass / phys.DensityAt(p, tankTemp))
		hReading := trueH + sloshAmp*math.Sin(sloshPhase) + rng.NormFloat64()*GaugeSensorMM
		hReading = clamp(hReading, 0, 2*g.R)
		// Platform converts with the station's own table — faults included.
		vActual := spec.Table.Volume(hReading)
		res.Gauges = append(res.Gauges, store.GaugeRecord{
			Minute: minute + TickMin,
			Height: float32(hReading),
			Volume: float32(vActual),
			Temp:   float32(tankTemp + rng.NormFloat64()*TempSensorC),
		})

		// ---- finalise delivery event once the surface settles ----
		if ev != nil && sloshAmp < 1.0 && tick > int(ev.StartMinute/TickMin)+4 {
			postH := g.GaugeAtVolume(mass / phys.DensityAt(p, tankTemp))
			ev.PostStableMin = minute
			ev.PostHeightMM = postH
			ev.ConcurrentStdL = concurrentStd
			res.Delivs = append(res.Delivs, *ev)
			ev = nil
			concurrentStd = 0
			evSalesStart = -1
		}

		// ---- hourly sales record ----
		if (tick+1)%TicksPerHour == 0 {
			if hourStdMeter > 0 {
				res.Sales = append(res.Sales, store.SalesRecord{
					Minute: uint32((tick + 1 - TicksPerHour) * TickMin),
					Actual: float32(hourActualMeter),
					Std:    float32(hourStdMeter),
					Temp:   float32(hourNozzleTemp),
				})
			}
			daySalesTrueStd += hourStdTrue
			hourActualMeter, hourActualTrue = 0, 0
			hourStdMeter, hourStdTrue = 0, 0
		}

		// ---- day boundary: ground-truth row ----
		if tick%TicksPerDay == TicksPerDay-1 {
			closeStd := mass / p.Rho20
			res.Truth = append(res.Truth, store.TruthDay{
				TankID:       spec.TankID,
				Day:          day,
				OpenMassKg:   dayOpenMass,
				CloseMassKg:  mass,
				OpenStdL:     dayOpenStd,
				CloseStdL:    closeStd,
				SalesStdL:    daySalesTrueStd,
				DeliveredStd: dayDelivStd,
				LeakStdL:     dayLeakStd,
				EvapStdL:     dayEvapStd,
				LeakActive:   dayLeakActive,
				PhysicalLoss: dayLeakStd + dayEvapStd,
			})
			dayOpenMass, dayOpenStd = mass, closeStd
			daySalesTrueStd, dayDelivStd, dayLeakStd, dayEvapStd = 0, 0, 0, 0
			dayLeakActive = false
		}
		if mass < 0 {
			mass = 0 // guard; deliveries should prevent stockouts
		}
	}
	return res
}

// ambientTemp models air temperature: annual sine + daily sine + noise,
// shifted by the station's climate offset. °C.
func ambientTemp(spec *TankSpec, day int, hour float64) float64 {
	annual := 15.0 + 13.0*math.Sin(2*math.Pi*(float64(day)-105)/365.0)
	daily := 4.5 * math.Sin(2*math.Pi*(hour-9)/24.0)
	return annual + daily + spec.ClimateOffset
}

// groundTemp is the effective temperature the buried tank relaxes toward:
// the air wave damped, phase-shifted and with the daily swing attenuated.
func groundTemp(spec *TankSpec, day int, hour float64) float64 {
	annual := 15.0 + 11.0*math.Sin(2*math.Pi*(float64(day)-120)/365.0)
	daily := 0.8 * math.Sin(2*math.Pi*(hour-12)/24.0)
	return annual + daily + spec.ClimateOffset*0.85
}

// truckTemp is the fuel temperature on a delivery truck: follows air
// temperature with a small lag, colder in winter deliveries.
func truckTemp(spec *TankSpec, day int) float64 {
	annual := 15.0 + 12.0*math.Sin(2*math.Pi*(float64(day)-110)/365.0)
	return annual + spec.ClimateOffset
}

// nozzleTemp is fuel at the dispenser nozzle: tank fuel warmed slightly
// toward ambient in the product line.
func nozzleTemp(spec *TankSpec, day int, hour float64) float64 {
	gt := groundTemp(spec, day, hour)
	air := ambientTemp(spec, day, hour)
	return gt + 0.25*(air-gt)
}

// hourlyShape gives the fraction of the day's sales in each minute of an
// hour; peaks at 08–10 and 17–19, quiet overnight.
func hourlyShape(hour float64) float64 {
	morning := math.Exp(-math.Pow((hour-9)/2.2, 2))
	evening := math.Exp(-math.Pow((hour-18)/2.6, 2))
	base := 0.08
	w := base + 1.0*morning + 0.85*evening
	// Normalise so the 24 hourly weights sum to 1.
	return w / normFactor
}

// normFactor is the discrete 24-point sum of the unnormalised shape so that
// the hourly weights integrate to exactly 1.
var normFactor = func() float64 {
	sum := 0.0
	for h := 0; h < 24; h++ {
		morning := math.Exp(-math.Pow((float64(h)+0.5-9)/2.2, 2))
		evening := math.Exp(-math.Pow((float64(h)+0.5-18)/2.6, 2))
		sum += 0.08 + morning + 0.85*evening
	}
	return sum
}()

// weekdayScale adds a weekly pattern (weekends busier for gasoline) plus
// small day-to-day variability. The RNG draw happens once per day because
// the function is called at every tick but must stay constant within a day:
// callers pass a per-day random already drawn; here we use a deterministic
// hash of the day so no state is needed.
func weekdayScale(day int, rng *rand.Rand) float64 {
	// Deterministic per-day jitter derived from the day index; the RNG is
	// kept for API stability/future use.
	_ = rng
	dow := day % 7
	base := 1.0
	if dow == 5 || dow == 6 {
		base = 1.18
	}
	if dow == 2 {
		base = 0.92
	}
	h := math.Sin(float64(day)*12.9898) * 43758.5453
	jitter := (h-math.Floor(h))*0.16 - 0.08
	return base + jitter
}

func clamp(x, lo, hi float64) float64 {
	if x < lo {
		return lo
	}
	if x > hi {
		return hi
	}
	return x
}
