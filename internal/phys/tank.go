// Package phys holds the physical models shared by the simulator and the
// reconciliation engine: horizontal-tank geometry, tank calibration tables
// with interpolation/tilt correction, and fuel temperature-volume conversion.
package phys

import (
	"math"
	"sort"
	"sync"
)

// TankGeom describes a horizontal cylindrical tank with two semi-ellipsoidal
// ("2:1 dished") heads. All lengths are in millimetres, volumes in litres.
type TankGeom struct {
	R float64 // inner cylinder radius [mm]
	L float64 // barrel length between head junctions [mm]
	D float64 // head depth (ellipsoid semi-axis along the tank axis) [mm]
	// Tilt is the slope of the tank axis in radians, positive when the far
	// end (positive x) is higher than the gauge end.
	Tilt float64
}

// FullCapacity returns the geometric total capacity in litres.
func (g TankGeom) FullCapacity() float64 {
	barrel := math.Pi * g.R * g.R * g.L
	heads := 4.0 / 3.0 * math.Pi * g.R * g.R * g.D // two half-ellipsoids
	return (barrel + heads) / 1e6
}

// xExtent returns the axial integration bounds [xmin, xmax]. The gauge probe
// is at x = 0 (middle of the barrel); x runs along the tank axis.
func (g TankGeom) xExtent() (float64, float64) {
	return -g.L/2 - g.D, g.L/2 + g.D
}

// radiusAt returns the cross-section radius of the tank at axial position x.
func (g TankGeom) radiusAt(x float64) float64 {
	ax := math.Abs(x)
	if ax <= g.L/2 {
		return g.R
	}
	u := (ax - g.L/2) / g.D // 0..1 inside the head
	if u >= 1 {
		return 0
	}
	return g.R * math.Sqrt(math.Max(0, 1-u*u))
}

// wetArea is the wetted cross-sectional area [mm^2] of a circle of radius r
// for a free surface at signed elevation a relative to the circle centre.
func wetArea(r, a float64) float64 {
	if a <= -r {
		return 0
	}
	if a >= r {
		return math.Pi * r * r
	}
	return r*r*math.Acos(-a/r) - a*math.Sqrt(r*r-a*a)
}

// VolumeAtGauge returns the true liquid volume [L] in a possibly tilted tank
// given the gauge height h [mm] measured by a probe at the tank centre.
// The free surface at axial position x has elevation a(x) = h - x*sin(tilt).
func (g TankGeom) VolumeAtGauge(h float64) float64 {
	xmin, xmax := g.xExtent()
	// 400 sub-intervals (~30 mm on a 12 m tank). This runs only while a
	// geometry's lookup/tilt cache is being built, never per simulation tick.
	const n = 400
	dx := (xmax - xmin) / n
	s := g.sliceArea(h, xmin) + g.sliceArea(h, xmax)
	for i := 1; i < n; i++ {
		w := 4.0
		if i%2 == 0 {
			w = 2.0
		}
		s += w * g.sliceArea(h, xmin+dx*float64(i))
	}
	return s * dx / 3.0 / 1e6
}

func (g TankGeom) sliceArea(h, x float64) float64 {
	r := g.radiusAt(x)
	if r <= 0 {
		return 0
	}
	// Gauge height is measured from the barrel bottom; the free-surface
	// elevation relative to the tank axis is h - R (barrel radius), the
	// same datum for every slice since all slice centres sit on the axis.
	a := h - g.R - x*math.Sin(g.Tilt)
	return wetArea(r, a)
}

// GaugeAtVolume inverts VolumeAtGauge using a cached monotone lookup table
// built at 1 mm spacing; linear interpolation between rows is well below
// ATG resolution (~1–2 mm noise), so no per-call integration is needed.
func (g TankGeom) GaugeAtVolume(v float64) float64 {
	lu := g.lookup()
	if v <= 0 {
		return 0
	}
	last := len(lu.vols) - 1
	if v >= lu.vols[last] {
		return 2 * g.R
	}
	lo0 := sort.Search(len(lu.vols), func(k int) bool { return lu.vols[k] > 0 })
	if lo0 == len(lu.vols) {
		return 2 * g.R
	}
	if v <= lu.vols[lo0] {
		return float64(lo0) * lu.stepMM
	}
	i := lo0 + sort.Search(len(lu.vols)-1-lo0, func(k int) bool { return lu.vols[lo0+k+1] >= v })
	v0, v1 := lu.vols[i], lu.vols[i+1]
	x := (v - v0) / (v1 - v0)
	return (float64(i) + x) * lu.stepMM
}

// geomLookup is a cached height→volume table for one geometry. Heights are
// spaced 1 mm; volume rows are computed once via the exact axial integral.
type geomLookup struct {
	stepMM float64
	vols   []float64
}

var geomCache sync.Map // TankGeom (value) -> *geomLookup

func (g TankGeom) lookup() *geomLookup {
	if v, ok := geomCache.Load(g); ok {
		return v.(*geomLookup)
	}
	hMax := 2 * g.R
	const step = 1.0
	n := int(math.Round(hMax/step)) + 1
	lu := &geomLookup{stepMM: step, vols: make([]float64, n)}
	for i := 0; i < n; i++ {
		h := math.Min(hMax, float64(i)*step)
		lu.vols[i] = g.VolumeAtGauge(h)
	}
	actual, _ := geomCache.LoadOrStore(g, lu)
	return actual.(*geomLookup)
}

// CalibTable is a tank capacity ("strapping") table: gauge heights in mm with
// corresponding volumes in litres, heights strictly increasing.
type CalibTable struct {
	Heights []float64 `json:"heights_mm"`
	Volumes []float64 `json:"volumes_l"`
}

// NewCalibTable builds a table from the untilted geometry at every 10 mm of
// gauge height, rounding volumes to 0.1 L — the resolution of real tables.
func NewCalibTable(g TankGeom) CalibTable {
	flat := TankGeom{R: g.R, L: g.L, D: g.D, Tilt: 0}
	hMax := 2 * g.R
	n := int(math.Round(hMax/10.0)) + 1
	t := CalibTable{
		Heights: make([]float64, n),
		Volumes: make([]float64, n),
	}
	for i := 0; i < n; i++ {
		h := math.Min(hMax, float64(i)*10)
		t.Heights[i] = h
		t.Volumes[i] = math.Round(flat.VolumeAtGauge(h)*10) / 10
	}
	return t
}

// Volume interpolates the table at gauge height h using monotone cubic
// (PCHIP) interpolation, falling back to linear on the short end segments.
func (t CalibTable) Volume(h float64) float64 {
	if h <= t.Heights[0] {
		return t.Volumes[0]
	}
	n := len(t.Heights)
	if h >= t.Heights[n-1] {
		return t.Volumes[n-1]
	}
	i := sort.Search(n-1, func(k int) bool { return t.Heights[k+1] >= h })
	h0, h1 := t.Heights[i], t.Heights[i+1]
	v0, v1 := t.Volumes[i], t.Volumes[i+1]
	x := (h - h0) / (h1 - h0)
	// PCHIP derivatives dV/dh at the two bracketing nodes.
	d0 := t.tangent(i)
	d1 := t.tangent(i + 1)
	x2 := x * x
	x3 := x2 * x
	h00 := 2*x3 - 3*x2 + 1
	h10 := x3 - 2*x2 + x
	h01 := -2*x3 + 3*x2
	h11 := x3 - x2
	return h00*v0 + h10*d0*(h1-h0) + h01*v1 + h11*d1*(h1-h0)
}

// tangent returns the PCHIP derivative dV/dh at table node i, including the
// Fritsch–Carlson monotonicity adjustment.
func (t CalibTable) tangent(i int) float64 {
	n := len(t.Heights)
	if i == 0 || i == n-1 {
		// At the bottom and top of a circular section the wetted-width
		// tends to zero, so dV/dh = 0 at both physical endpoints.
		return 0
	}
	sec := func(k int) float64 { // secant slope on segment k..k+1
		return (t.Volumes[k+1] - t.Volumes[k]) / (t.Heights[k+1] - t.Heights[k])
	}
	sl := sec(i - 1)
	sr := sec(i)
	if sl*sr <= 0 {
		return 0
	}
	hl := t.Heights[i] - t.Heights[i-1]
	hr := t.Heights[i+1] - t.Heights[i]
	w1, w2 := 2*hr+hl, hl+2*hr
	d := (w1*sl + w2*sr) / (3 * (hl + hr))
	// Full Fritsch–Carlson clamping guarantees monotonicity even with the
	// 0.1 L quantisation noise of a real strapped table.
	alpha := d / sl
	beta := d / sr
	h := math.Hypot(alpha, beta)
	if h > 3 {
		d = 3 * d / h
	}
	return d
}

// TiltCorrection returns the multiplicative correction c(h) = V_true(h)/V_flat(h)
// for a tilted tank, where V_flat is the untilted geometric volume at the same
// centre-probe gauge height. Reconciliation applies it on top of the table.
// Values come from a cached 10 mm lookup with linear interpolation.
func (g TankGeom) TiltCorrection(h float64) float64 {
	if math.Abs(g.Tilt) < 1e-9 {
		return 1
	}
	tc := g.tiltCache()
	if h <= tc.heights[0] {
		return tc.corr[0]
	}
	n := len(tc.heights)
	if h >= tc.heights[n-1] {
		return tc.corr[n-1]
	}
	i := sort.Search(n-1, func(k int) bool { return tc.heights[k+1] >= h })
	x := (h - tc.heights[i]) / (tc.heights[i+1] - tc.heights[i])
	return tc.corr[i] + x*(tc.corr[i+1]-tc.corr[i])
}

type tiltTable struct {
	heights []float64
	corr    []float64
}

var tiltCache sync.Map

func (g TankGeom) tiltCache() *tiltTable {
	if v, ok := tiltCache.Load(g); ok {
		return v.(*tiltTable)
	}
	flat := TankGeom{R: g.R, L: g.L, D: g.D, Tilt: 0}
	hMax := 2 * g.R
	n := int(math.Round(hMax/10.0)) + 1
	tc := &tiltTable{heights: make([]float64, n), corr: make([]float64, n)}
	for i := 0; i < n; i++ {
		h := math.Min(hMax, float64(i)*10)
		tc.heights[i] = h
		vf := flat.VolumeAtGauge(h)
		if vf < 1e-9 {
			tc.corr[i] = 1
		} else {
			tc.corr[i] = g.VolumeAtGauge(h) / vf
		}
	}
	actual, _ := tiltCache.LoadOrStore(g, tc)
	return actual.(*tiltTable)
}
