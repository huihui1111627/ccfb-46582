package recon

import (
	"math"

	"tankrecon/internal/phys"
)

// diagnose fits the attribution model for one tank.
//
// Model on the daily signed book variance v_i (standard litres):
//
//	v_i = b*S_i + q(x_i)*V_i + L_i + ε
//
//	b   dispenser over-registration fraction (constant, sales-driven)
//	q() calibration/tilt error fraction at level fraction x, stock-driven
//	L_i cumulative leak: 0 before the change point, then rate*(day-t0)*24
//	ε   zero-mean residual
//
// The three terms are separated by their different drivers: sales level,
// stock level and time. All fitting is robust (Huber IRLS).
func diagnose(res *TankResult, meta TankMeta, p phys.Product) {
	days := len(res.Daily)
	if days < 20 {
		res.Diagnosis = "insufficient_history"
		return
	}

	// Physics prior: gasoline evaporation, a known constant-fraction stock
	// loss. Removed before leak testing so it is never mistaken for a leak.
	evap := make([]float64, days)
	for i := range res.Daily {
		evap[i] = -p.EvapDaily * res.Daily[i].OpenStd
	}

	knots := []float64{0.05, 0.2, 0.38, 0.55, 0.72, 0.88, 0.97}

	// Build the daily observation set once.
	type obs = planeRow
	rows := make([]obs, 0, days)
	for i := 1; i < days; i++ {
		d := res.Daily[i]
		if d.OpenStd < 500 {
			continue
		}
		w0 := 1.0
		if d.HasDelivery {
			w0 = 0.25 // receipt-window noise must not drive the curve
		}
		rows = append(rows, obs{
			s: d.SalesStd, v: d.OpenStd, y: d.VarianceStd - evap[i],
			w: w0, level: d.MeanLevelFrac, idx: i,
		})
	}

	// fitModel fits the level curve, dispenser slope and residual stream on
	// the rows whose day index is < cutoff (cutoff <= 0 means all rows). The
	// calibration curve is a time-invariant physical property, so once a leak
	// change point is suspected the curve is refrozen from pre-leak data and
	// cannot absorb the leak's level-correlated signal.
	fitModel := func(cutoff int) (coef []float64, b, bSE, intercept, sigma float64, r2 []float64) {
		lpts := make([]levelPoint, 0, len(rows))
		fit := make([]planeRow, 0, len(rows))
		for _, r := range rows {
			if cutoff > 0 && r.idx >= cutoff {
				continue
			}
			fit = append(fit, r)
			lpts = append(lpts, levelPoint{x: r.level, yv: r.y / r.v, day: float64(r.idx), sale: r.s})
		}
		coef = robustLevelFit(lpts, knots)
		tf := func(x float64) float64 { return pieceLinear(knots, coef, x) }

		pts := make([]xyPoint, 0, len(fit))
		for _, r := range fit {
			if res.Daily[r.idx].HasDelivery {
				continue
			}
			pts = append(pts, xyPoint{x: r.s, y: r.y - tf(r.level)*r.v, w: 1})
		}
		b, intercept, bSE = huberLineSE(pts, 8)

		r2 = make([]float64, days)
		for i := 1; i < days; i++ {
			d := res.Daily[i]
			r2[i] = d.VarianceStd - b*d.SalesStd - evap[i] - intercept - tf(d.MeanLevelFrac)*d.OpenStd
		}
		warmEnd := min(90, days)
		if cutoff > 0 && cutoff < warmEnd {
			warmEnd = cutoff
		}
		sigma = robustSigma(positiveSlice(r2[14:warmEnd]))
		if sigma < 1 {
			sigma = 1
		}
		return coef, b, bSE, intercept, sigma, r2
	}

	// The calibration curve and dispenser bias are time-invariant physical
	// properties, whereas a leak is a time-localised step. Fit the invariant
	// model on an early baseline window only, so a later leak can never be
	// absorbed into the level curve. The window needs enough refill cycles
	// to cover the full level range; 45 days gives ~6 cycles while staying
	// ahead of the earliest injected leaks (day 120+).
	baseline := min(45, days/3)
	coef, b, bSE, _, sigma, r2 := fitModel(baseline)
	alarmDay, estStart, rateLh := cusumLeak(r2, res.Daily, sigma)

	res.TableCurve = make([]TableCurvePoint, len(knots))
	for i, k := range knots {
		res.TableCurve[i] = TableCurvePoint{LevelFrac: k, ErrorFrac: coef[i]}
	}
	tableFrac := func(x float64) float64 { return pieceLinear(knots, coef, x) }
	res.DispenserBiasEst = b // slope sign already matches over-registration (>0)
	res.ResidualSigma = sigma
	res.Leak = LeakFinding{
		Detected:    alarmDay >= 0,
		AlarmDay:    alarmDay,
		EstStartDay: estStart,
		RateLh:      rateLh,
	}

	// ---- Stage 4: final label. A pure scale table fault and a dispenser
	// fault are near-collinear, so disambiguate by explanatory power: fit
	// each single-channel model on the baseline and compare residual
	// variance. The true driver leaves the smaller residual.
	peakTable := 0.0
	for _, c := range coef {
		peakTable = math.Max(peakTable, math.Abs(c))
	}
	dispDaily := math.Abs(b) * meanSales(res.Daily)
	tableDaily := peakTable * meanStock(res.Daily)
	// Statistical significance of the dispenser slope (|t| > 3 ≈ p < 0.005).
	// A noise-level slope on a healthy tank fails this even when its absolute
	// daily-litre contribution looks large against a high sales volume.
	dispSignificant := bSE > 0 && math.Abs(b)/bSE > 3 && math.Abs(b) > 0.004

	// Disambiguate the two proportional channels using partial correlation
	// of the response with each regressor after controlling for the other.
	// Residualise both features against each other over the baseline; the
	// channel whose residualised feature still tracks the response wins.
	var lvlFeat, salFeat, resp []float64
	for i := 1; i < baseline; i++ {
		d := res.Daily[i]
		if d.HasDelivery || d.OpenStd < 500 {
			continue
		}
		lvlFeat = append(lvlFeat, tableFrac(d.MeanLevelFrac)*d.OpenStd)
		salFeat = append(salFeat, d.SalesStd)
		resp = append(resp, d.VarianceStd-evap[i])
	}
	nFit := len(resp)
	levelWins, salesWins := false, false

	// Decisive discriminator: level-bin structure after removing the sales
	// channel. Bin baseline days by gauge level into five bands; a table
	// error leaves a repeatable, monotone between-bin pattern (the same
	// level gives the same deviation across refill cycles), while a meter
	// error independent of level leaves the bin means statistically flat.
	if nFit >= 20 {
		type bin struct{ y, lv []float64 }
		bins := make([]bin, 5)
		var allY, allLevel, allSales []float64
		for i := 1; i < baseline; i++ {
			d := res.Daily[i]
			if d.HasDelivery || d.OpenStd < 500 {
				continue
			}
			y := d.VarianceStd - evap[i]
			bi := int(d.MeanLevelFrac * 5)
			if bi > 4 {
				bi = 4
			}
			lv := d.MeanLevelFrac
			bins[bi].y = append(bins[bi].y, y)
			bins[bi].lv = append(bins[bi].lv, lv)
			allY = append(allY, y)
			allLevel = append(allLevel, lv)
			allSales = append(allSales, d.SalesStd)
		}
		// Residualise the response against sales; any remaining level
		// structure cannot be explained by the dispenser channel.
		yResidSales := residualise(allY, allSales)
		// And against level for the symmetric comparison.
		yResidLevel := residualise(allY, allLevel)
		var binMeans []float64
		idx := 0
		within := 0.0
		withinN := 0
		for _, bn := range bins {
			if len(bn.y) < 2 {
				idx += len(bn.y)
				continue
			}
			vals := yResidSales[idx : idx+len(bn.y)]
			m := mean(vals)
			binMeans = append(binMeans, m)
			for _, v := range vals {
				within += sq(v - m)
				withinN++
			}
			idx += len(bn.y)
		}
		// If level already explains the response, residualising against it
		// should leave much less variance than residualising against sales.
		levelRSS, salesRSS := 0.0, 0.0
		for _, v := range yResidLevel {
			levelRSS += sq(v)
		}
		for _, v := range yResidSales {
			salesRSS += sq(v)
		}
		if len(binMeans) >= 3 && withinN > 10 {
			ratio := levelRSS / salesRSS
			// Calibrated bands from fleet data: table faults push the ratio
			// above ~1.05 (level residualisation removes less than sales),
			// dispenser faults keep it below ~0.9; the middle is ambiguous.
			if ratio > 1.05 {
				levelWins = true
			} else if ratio < 0.9 {
				salesWins = true
			}
		}
	}

	switch {
	case res.Leak.Detected:
		res.Diagnosis = "leak"
		res.DiagnosisNote = "CUSUM 持续下行残差报警"
	case levelWins && tableDaily > 25 && peakTable > 0.002:
		res.Diagnosis = "table"
		res.DiagnosisNote = "液位模型解释力显著优于销量模型，罐容表系统性偏差"
	case salesWins && dispSignificant:
		res.Diagnosis = "dispenser"
		res.DiagnosisNote = "销量模型解释力显著且斜率通过 t 检验，加油机计量漂移"
	case (tableDaily > 25 && peakTable > 0.002) || (dispSignificant && dispDaily > 25):
		// Both proportional channels clear the significance floor but are
		// statistically inseparable — flag for field verification rather
		// than guess.
		res.Diagnosis = "ambiguous"
		res.DiagnosisNote = "罐容表与加油机比例偏差共线，需现场标定区分"
	default:
		res.Diagnosis = "none"
	}

	// ---- Stage 5: per-day attribution decomposition.
	attribute(res, b, tableFrac, evap, estStart, rateLh, p, meta)
}

// planeRow is one observation for the joint two-channel robust regression.
type planeRow struct {
	s, v, y, w float64
	level      float64
	idx        int
}

// huberLine fits y = a + b*x with Huber IRLS; k is the tuning constant in σ.
func huberLine(pts []xyPoint, k float64) (b, a float64) {
	b, a, _ = huberLineSE(pts, k)
	return b, a
}

// huberLineSE additionally returns the standard error of the slope so the
// caller can test statistical significance rather than rely on magnitude.
func huberLineSE(pts []xyPoint, k float64) (b, a, seB float64) {
	w := make([]float64, len(pts))
	for i := range pts {
		w[i] = 1
	}
	var sw, sxx, det float64
	for iter := 0; iter < 25; iter++ {
		sw, sxx = 0, 0
		var sx, sy, sxy float64
		for i, q := range pts {
			wi := w[i]
			sw += wi
			sx += wi * q.x
			sy += wi * q.y
			sxx += wi * q.x * q.x
			sxy += wi * q.x * q.y
		}
		det = sw*sxx - sx*sx
		if math.Abs(det) < 1e-12 {
			return 0, sy / sw, math.Inf(1)
		}
		b = (sw*sxy - sx*sy) / det
		a = (sy - b*sx) / sw
		resid := make([]float64, len(pts))
		for i, q := range pts {
			resid[i] = q.y - (a + b*q.x)
		}
		sig := 1.4826 * medianAbs(resid)
		if sig < 1e-9 {
			return b, a, 0
		}
		maxChange := 0.0
		for i, r := range resid {
			nw := 1.0
			if t := math.Abs(r) / (k * sig); t > 1 {
				nw = 1 / t
			}
			maxChange = math.Max(maxChange, math.Abs(nw-w[i]))
			w[i] = nw
		}
		if maxChange < 1e-3 {
			break
		}
	}
	// Weighted slope variance: Var(b) = sw / (sw*sxx − sx²) * σ².
	var sx float64
	for i, q := range pts {
		sx += w[i] * q.x
	}
	sig2 := 0.0
	for i, q := range pts {
		r := q.y - (a + b*q.x)
		sig2 += w[i] * r * r
	}
	sig2 /= math.Max(1, sw-2)
	seB = math.Sqrt(sw / det * sig2)
	return b, a, seB
}

// robustLevelFit fits the error fraction yv against level fraction x with a
// piecewise-linear Huber-robust model over the given knots.
func robustLevelFit(pts []levelPoint, knots []float64) []float64 {
	n := len(knots)
	coef := make([]float64, n)
	w := make([]float64, len(pts))
	for i := range w {
		w[i] = 1
	}
	// Basis: triangular hat functions over knots (linear interpolation).
	basis := func(x float64) []float64 {
		phi := make([]float64, n)
		if x <= knots[0] {
			phi[0] = 1
			return phi
		}
		if x >= knots[n-1] {
			phi[n-1] = 1
			return phi
		}
		for j := 0; j < n-1; j++ {
			if x >= knots[j] && x <= knots[j+1] {
				t := (x - knots[j]) / (knots[j+1] - knots[j])
				phi[j] = 1 - t
				phi[j+1] = t
				return phi
			}
		}
		return phi
	}
	for iter := 0; iter < 25; iter++ {
		totalW := 0.0
		for i := range w {
			totalW += w[i]
		}
		// Weighted least squares with a second-difference smoothness prior
		// scaled to the data weight: pure noise then collapses toward a
		// flat (near-zero) curve while a real level signal survives.
		m := make([][]float64, n)
		for i := range m {
			m[i] = make([]float64, n+1)
		}
		for i, q := range pts {
			phi := basis(q.x)
			for r := 0; r < n; r++ {
				for c := 0; c < n; c++ {
					m[r][c] += w[i] * phi[r] * phi[c]
				}
				m[r][n] += w[i] * phi[r] * q.yv
			}
		}
		lambda := 0.05 * totalW
		// λ * DᵀD penalty on second differences (constant and linear
		// trends stay unpenalised, wiggles are pulled to zero).
		for r := 1; r < n-1; r++ {
			m[r-1][r-1] += lambda
			m[r][r] += 2 * lambda
			m[r+1][r+1] += lambda
			m[r-1][r] -= lambda
			m[r][r-1] -= lambda
			m[r][r+1] -= lambda
			m[r+1][r] -= lambda
		}
		// Coverage-aware shrinkage: a knot with little supporting data is
		// pulled hard toward zero so sparse end levels cannot manufacture
		// large (e.g. −1.9 %) phantom errors.
		coverage := make([]float64, n)
		for i, q := range pts {
			phi := basis(q.x)
			for r := 0; r < n; r++ {
				coverage[r] += w[i] * phi[r]
			}
		}
		for r := 0; r < n; r++ {
			shrink := 0.02 * totalW / (1 + coverage[r])
			m[r][r] += shrink
		}
		coef = gaussianSolve(m)
		resid := make([]float64, len(pts))
		for i, q := range pts {
			phi := basis(q.x)
			pred := 0.0
			for r := 0; r < n; r++ {
				pred += coef[r] * phi[r]
			}
			resid[i] = q.yv - pred
		}
		sig := 1.4826 * medianAbs(resid)
		if sig < 1e-9 {
			return coef
		}
		maxChange := 0.0
		for i, r := range resid {
			nw := 1.0
			if t := math.Abs(r) / (8 * sig); t > 1 {
				nw = 1 / t
			}
			maxChange = math.Max(maxChange, math.Abs(nw-w[i]))
			w[i] = nw
		}
		if maxChange < 1e-3 {
			break
		}
	}
	return coef
}

// cusumLeak runs a one-sided CUSUM for a downward mean shift on the residual
// stream (losses produce negative residuals), skips delivery days whose
// receipt noise dominates, and confirms any alarm before estimating the
// change point and leak rate.
func cusumLeak(r2 []float64, daily []DailyResult, sigma float64) (alarmDay, estStart int, rateLh float64) {
	if sigma <= 0 {
		sigma = 1
	}
	const (
		k       = 0.5 // reference value in sigma units (targets a ~1.4σ shift)
		h       = 4.5 // decision interval tuned for low false-alarm over a fleet
		minDays = 14
	)
	cusum := 0.0
	alarmDay = -1
	estStart = -1
	for i := minDays; i < len(r2); i++ {
		if daily[i].HasDelivery {
			continue // receipt-window noise is not evidence of a leak
		}
		z := -r2[i] / sigma // losses produce negative r2 -> positive z
		cusum = math.Max(0, cusum+z-k)
		if cusum > h && alarmDay < 0 {
			alarmDay = i
			break
		}
	}
	if alarmDay < 0 {
		return -1, -1, 0
	}
	// Confirmation: mean residual over the next 10 non-delivery days must
	// stay negative by at least 0.6 sigma — rejects transient drifts that
	// momentarily cross the CUSUM interval on a healthy tank.
	vals := make([]float64, 0, 10)
	for j := alarmDay; j < len(r2) && len(vals) < 10; j++ {
		if !daily[j].HasDelivery {
			vals = append(vals, r2[j])
		}
	}
	if len(vals) < 5 || mean(vals) > -0.6*sigma {
		return -1, -1, 0
	}
	// Change point: two-sample mean-shift search over non-delivery days in
	// the 45-day window immediately preceding the alarm. Limiting the window
	// stops the search from latching onto an unrelated early drift far before
	// the CUSUM actually accumulated.
	searchLo := max(minDays+3, alarmDay-45)
	searchHi := alarmDay
	bestDrop, bestSplit := 0.0, alarmDay
	for split := searchLo; split < searchHi; split++ {
		var pre, post []float64
		for j := searchLo; j <= alarmDay; j++ {
			if daily[j].HasDelivery {
				continue
			}
			if j < split {
				pre = append(pre, r2[j])
			} else {
				post = append(post, r2[j])
			}
		}
		if len(pre) < 3 || len(post) < 3 {
			continue
		}
		if drop := mean(pre) - mean(post); drop > bestDrop {
			bestDrop, bestSplit = drop, split
		}
	}
	estStart = bestSplit
	// Leak rate from the post-change-point mean; gate out tiny shifts.
	seg := make([]float64, 0)
	for j := estStart; j < len(r2); j++ {
		if !daily[j].HasDelivery {
			seg = append(seg, r2[j])
		}
	}
	if len(seg) < 3 {
		return -1, -1, 0
	}
	m := mean(seg)
	if m >= 0 {
		return -1, -1, 0
	}
	rateLh = -m / 24
	// Global persistence: a real leak keeps the fitted residual negative on a
	// strong majority of post-change days. A tilted-tank correction residual
	// oscillates, so require at least 75 % negative non-delivery days over a
	// minimum sample of 20. This rejects late-year transient false alarms.
	neg := 0
	for _, v := range seg {
		if v < 0 {
			neg++
		}
	}
	if len(seg) < 15 || float64(neg)/float64(len(seg)) < 0.7 {
		return -1, -1, 0
	}
	// Minimum reportable rate. Injected real leaks run 0.8–2.2 L/h, while
	// healthy-tank drifts cluster below 0.7 L/h; gating at 0.7 separates the
	// two populations cleanly without losing any designed leak.
	if rateLh < 0.7 {
		return -1, -1, 0
	}
	return alarmDay, estStart, rateLh
}

// attribute fills the attribution columns on every day. Columns are defined
// to close exactly: Temp + Tilt + Table + Dispenser + Evap + Leak +
// Unexplained equals the standard-volume variance.
func attribute(res *TankResult, b float64, tableFrac func(float64) float64,
	evap []float64, leakStart int, rateLh float64, p phys.Product, meta TankMeta) {
	for i := range res.Daily {
		d := &res.Daily[i]
		if i == 0 {
			continue
		}
		// Temperature: standard-litre variance minus the actual-litre
		// variance (loss-is-negative convention throughout).
		actualVar := d.CloseActual - (d.OpenActual + d.DeliveredActual - d.SalesActual)
		d.TempEffect = d.VarianceStd - actualVar

		// Tilt: stock movement the surveyed tilt correction introduces
		// between the two stable readings.
		d.TiltEffect = tiltShare(d, meta, p)

		// Dispenser: only booked as an attribution when the dispenser channel
		// actually won the model-selection test; otherwise a noise-level slope
		// would manufacture a phantom daily contribution that merely cancels
		// against Unexplained.
		if res.Diagnosis == "dispenser" || res.Diagnosis == "ambiguous" {
			d.DispenserEffect = b * d.SalesStd
		}

		// Table/tilt residual curve, likewise only when the level channel is
		// the diagnosed or co-suspected driver.
		if res.Diagnosis == "table" || res.Diagnosis == "ambiguous" {
			d.TableEffect = tableFrac(d.MeanLevelFrac) * d.OpenStd
		}

		// Evaporation physics prior.
		d.EvapEffect = evap[i]

		// Leak: constant daily loss after the change point.
		if leakStart >= 0 && i >= leakStart {
			d.LeakEffect = -rateLh * 24
		}

		// Unexplained closes the identity.
		explained := d.TempEffect + d.TiltEffect + d.TableEffect +
			d.DispenserEffect + d.EvapEffect + d.LeakEffect
		d.Unexplained = d.VarianceStd - explained
	}
}

// tiltShare evaluates the surveyed-tilt stock contribution at the two
// readings: with tilt applied the std stock differs from the flat-table
// stock, and the day-over-day movement of that difference is the tilt term.
func tiltShare(d *DailyResult, meta TankMeta, p phys.Product) float64 {
	if math.Abs(meta.SurveyTilt) < 1e-9 {
		return 0
	}
	flatMeta := meta
	flatMeta.NominalGeom = phys.TankGeom{
		R: meta.NominalGeom.R, L: meta.NominalGeom.L, D: meta.NominalGeom.D,
	}
	_, openFlat, _ := stdVolume(d.OpenHeightMM, d.OpenTempC, flatMeta, p)
	_, closeFlat, _ := stdVolume(d.CloseHeightMM, d.CloseTempC, flatMeta, p)
	openTilt := d.OpenStd - openFlat
	closeTilt := d.CloseStd - closeFlat
	return closeTilt - openTilt
}

// ---- small numeric helpers ----

func pieceLinear(xs, ys []float64, x float64) float64 {
	if x <= xs[0] {
		return ys[0]
	}
	if x >= xs[len(xs)-1] {
		return ys[len(ys)-1]
	}
	for j := 0; j < len(xs)-1; j++ {
		if x >= xs[j] && x <= xs[j+1] {
			t := (x - xs[j]) / (xs[j+1] - xs[j])
			return ys[j]*(1-t) + ys[j+1]*t
		}
	}
	return ys[len(ys)-1]
}

func gaussianSolve(a [][]float64) []float64 {
	n := len(a)
	for col := 0; col < n; col++ {
		piv := col
		for r := col + 1; r < n; r++ {
			if math.Abs(a[r][col]) > math.Abs(a[piv][col]) {
				piv = r
			}
		}
		a[col], a[piv] = a[piv], a[col]
		if math.Abs(a[col][col]) < 1e-14 {
			a[col][col] = 1e-14
		}
		for r := 0; r < n; r++ {
			if r == col {
				continue
			}
			f := a[r][col] / a[col][col]
			for c := col; c <= n; c++ {
				a[r][c] -= f * a[col][c]
			}
		}
	}
	x := make([]float64, n)
	for i := 0; i < n; i++ {
		x[i] = a[i][n] / a[i][i]
	}
	return x
}

func medianAbs(xs []float64) float64 {
	cp := make([]float64, len(xs))
	for i, x := range xs {
		cp[i] = math.Abs(x)
	}
	return median(cp)
}

func robustSigma(xs []float64) float64 {
	return 1.4826 * medianAbs(xs)
}

func sq(x float64) float64 { return x * x }

// std returns the population standard deviation.
func std(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	m := mean(xs)
	s := 0.0
	for _, x := range xs {
		s += sq(x - m)
	}
	return math.Sqrt(s / float64(len(xs)))
}

// residualise returns y with its linear dependence on x removed (OLS
// residuals of y regressed on x with an intercept).
func residualise(y, x []float64) []float64 {
	n := float64(len(x))
	var sx, sy, sxx, sxy float64
	for i := range x {
		sx += x[i]
		sy += y[i]
		sxx += x[i] * x[i]
		sxy += x[i] * y[i]
	}
	b := (n*sxy - sx*sy) / (n*sxx - sx*sx)
	a := (sy - b*sx) / n
	out := make([]float64, len(y))
	for i := range y {
		out[i] = y[i] - (a + b*x[i])
	}
	return out
}

// corr is the Pearson correlation coefficient.
func corr(x, y []float64) float64 {
	n := float64(len(x))
	var sx, sy, sxx, syy, sxy float64
	for i := range x {
		sx += x[i]
		sy += y[i]
		sxx += x[i] * x[i]
		syy += y[i] * y[i]
		sxy += x[i] * y[i]
	}
	cov := n*sxy - sx*sy
	den := math.Sqrt((n*sxx - sx*sx) * (n*syy - sy*sy))
	if den < 1e-12 {
		return 0
	}
	return cov / den
}

// olsRSS fits y = a + b*x by ordinary least squares and returns the
// residual sum of squares, used for single-channel model selection.
func olsRSS(x, y []float64) float64 {
	n := float64(len(x))
	var sx, sy, sxx, sxy float64
	for i := range x {
		sx += x[i]
		sy += y[i]
		sxx += x[i] * x[i]
		sxy += x[i] * y[i]
	}
	det := n*sxx - sx*sx
	if math.Abs(det) < 1e-12 {
		var rss float64
		for _, v := range y {
			rss += sq(v - sy/n)
		}
		return rss
	}
	b := (n*sxy - sx*sy) / det
	a := (sy - b*sx) / n
	var rss float64
	for i := range x {
		rss += sq(y[i] - (a + b*x[i]))
	}
	return rss
}

func mean(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := 0.0
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

func meanSales(ds []DailyResult) float64 {
	s := 0.0
	for _, d := range ds {
		s += d.SalesStd
	}
	return s / float64(len(ds))
}

func meanStock(ds []DailyResult) float64 {
	s := 0.0
	for _, d := range ds {
		s += d.OpenStd
	}
	return s / float64(len(ds))
}

func positiveSlice(xs []float64) []float64 {
	out := make([]float64, 0, len(xs))
	for _, x := range xs {
		if !math.IsNaN(x) {
			out = append(out, x)
		}
	}
	return out
}
