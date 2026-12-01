package phys

import "math"

// Product is a fuel grade. Volumes are reconciled in "standard litres" at
// 20 °C; density is the standard density ρ20 in kg/L.
type Product struct {
	Code      string
	Name      string
	Rho20     float64 // density at 20 °C [kg/L]
	Alpha     float64 // volumetric thermal expansion coefficient [1/°C]
	EvapDaily float64 // evaporative loss as fraction of average daily std stock
}

var (
	Gas92  = Product{"G92", "92号汽油", 0.735, 0.00120, 0.00004}
	Gas95  = Product{"G95", "95号汽油", 0.745, 0.00118, 0.00004}
	Diesel = Product{"DSL", "0号柴油", 0.840, 0.00080, 0.0}
)

var Products = map[string]Product{
	Gas92.Code:  Gas92,
	Gas95.Code:  Gas95,
	Diesel.Code: Diesel,
}

// VCF (volume correction factor) converts an actual volume at temperature T
// [°C] to the equivalent standard volume at 20 °C: V20 = V_T * VCF.
// Linear expansion form V_T = V20 * (1 + α(T−20)).
func VCF(alpha, T float64) float64 {
	return 1.0 / (1.0 + alpha*(T-20.0))
}

// ToStd converts an actual volume at T into standard litres.
func ToStd(vActual, alpha, T float64) float64 {
	return vActual * VCF(alpha, T)
}

// ToActual converts standard litres back to an actual volume at T.
func ToActual(vStd, alpha, T float64) float64 {
	return vStd * (1 + alpha*(T-20.0))
}

// DensityAt returns the fuel density [kg/L] at temperature T. Mass
// conservation: ρ(T) = ρ20 / (1 + α(T−20)).
func DensityAt(p Product, T float64) float64 {
	return p.Rho20 * VCF(p.Alpha, T)
}

// MixTemp gives the equilibrium temperature after blending two liquid masses
// (specific heat approximated equal for hydrocarbon fuels).
func MixTemp(m1, t1, m2, t2 float64) float64 {
	if m1+m2 <= 0 {
		return t1
	}
	return (m1*t1 + m2*t2) / (m1 + m2)
}

// RelaxTemp moves a temperature toward an ambient target with first-order
// dynamics: fraction = 1 - exp(-dt/tau).
func RelaxTemp(current, target, dtMin, tauMin float64) float64 {
	if tauMin <= 0 {
		return target
	}
	f := 1 - math.Exp(-dtMin/tauMin)
	return current + (target-current)*f
}
