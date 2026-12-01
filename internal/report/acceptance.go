package report

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"

	"tankrecon/internal/recon"
	"tankrecon/internal/store"
)

// TankAcceptance is the verdict for one tank.
type TankAcceptance struct {
	TankID       string `json:"tank_id"`
	StationID    string `json:"station_id"`
	ProductCode  string `json:"product_code"`
	TrueFault    string `json:"true_fault"`
	DiagnosedAs  string `json:"diagnosed_as"`
	LabelCorrect bool   `json:"label_correct"`

	// Leak timing (zero for non-leak tanks).
	LeakTrueStartDay int     `json:"leak_true_start_day,omitempty"`
	LeakAlarmDay     int     `json:"leak_alarm_day,omitempty"`
	LeakDetectionLag int     `json:"leak_detection_lag_days,omitempty"`
	LeakTrueRateLh   float64 `json:"leak_true_rate_lh,omitempty"`
	LeakEstRateLh    float64 `json:"leak_est_rate_lh,omitempty"`
	LeakRateRelError float64 `json:"leak_rate_rel_error,omitempty"`

	// Daily-attribution quality (standard litres).
	RMSVarianceStd   float64 `json:"rms_variance_std_l"`
	RMSVarianceNaive float64 `json:"rms_variance_naive_l"`
	RMSEImprovement  float64 `json:"rms_improvement_pct"`
	MeanUnexplained  float64 `json:"mean_abs_unexplained_l"`

	// Physical-loss accounting: cumulative true loss vs attributed leak.
	TrueCumulativeLossL float64 `json:"true_cumulative_loss_l"`
	AttrCumulativeLeakL float64 `json:"attributed_cumulative_leak_l"`
}

// FleetAcceptance is the overall report.
type FleetAcceptance struct {
	Stations        int                       `json:"stations"`
	TankCount       int                       `json:"tank_count"`
	Days            int                       `json:"days"`
	ConfusionMatrix map[string]map[string]int `json:"confusion_matrix"`
	LabelAccuracy   float64                   `json:"label_accuracy"`
	LeakDetection   LeakStats                 `json:"leak_detection"`
	NaiveComparison NaiveStats                `json:"naive_comparison"`
	TankVerdicts    []TankAcceptance          `json:"tanks"`
	ByProduct       map[string]ProductStats   `json:"by_product"`
}

type LeakStats struct {
	TrueLeaks        int     `json:"true_leaks"`
	Detected         int     `json:"detected"`
	FalseAlarms      int     `json:"false_alarms"`
	MeanLagDays      float64 `json:"mean_lag_days"`
	MaxLagDays       int     `json:"max_lag_days"`
	MeanRateRelError float64 `json:"mean_rate_rel_error"`
}

type NaiveStats struct {
	MeanRMSRecon float64 `json:"mean_rms_recon_l"`
	MeanRMSNaive float64 `json:"mean_rms_naive_l"`
	// How much the temperature-corrected standard method reduces the RMS
	// unexplained variance relative to the naive actual-litre method.
	MeanImprovementPct float64 `json:"mean_improvement_pct"`
	// Seasonal split showing the winter/summer dependence of the naive gap.
	WinterImprovementPct float64 `json:"winter_improvement_pct"`
	SummerImprovementPct float64 `json:"summer_improvement_pct"`
}

type ProductStats struct {
	Tanks              int     `json:"tanks"`
	LabelAccuracy      float64 `json:"label_accuracy"`
	MeanRMSRecon       float64 `json:"mean_rms_recon_l"`
	MeanRMSNaive       float64 `json:"mean_rms_naive_l"`
	MeanImprovementPct float64 `json:"mean_improvement_pct"`
}

// RunAcceptance compares every reconciliation result against hidden truth.
func RunAcceptance(dataDir, truthDir, reconDir, outDir string) error {
	fleet, err := loadFleet(dataDir)
	if err != nil {
		return err
	}
	truthTanks, err := readTruthTanks(truthDir)
	if err != nil {
		return err
	}
	truthDays, err := store.ReadAllTruthDays(filepath.Join(truthDir, "daily.jsonl"))
	if err != nil {
		return err
	}
	truthByTank := map[string][]store.TruthDay{}
	for _, td := range truthDays {
		truthByTank[td.TankID] = append(truthByTank[td.TankID], td)
	}

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}

	report := FleetAcceptance{
		Stations:        len(fleet.Stations),
		TankCount:       len(fleet.Tanks),
		Days:            fleet.Days,
		ConfusionMatrix: map[string]map[string]int{},
		ByProduct:       map[string]ProductStats{},
	}
	labels := []string{"none", "table", "dispenser", "leak", "ambiguous"}
	for _, l := range labels {
		report.ConfusionMatrix[l] = map[string]int{}
		for _, l2 := range labels {
			report.ConfusionMatrix[l][l2] = 0
		}
	}

	var sumRMSRecon, sumRMSNaive, sumImprove float64
	var winterSStd, winterSNaive, summerSStd, summerSNaive float64
	var winterN, summerN int
	prodAcc := map[string]*struct {
		correct, n      int
		rmsR, rmsN, imp float64
	}{}
	var lags []int
	var rateErrs []float64

	for _, m := range fleet.Tanks {
		tt := truthTanks[m.TankID]
		rb, err := os.ReadFile(filepath.Join(reconDir, "tanks", m.TankID+".json"))
		if err != nil {
			return err
		}
		var rr recon.TankResult
		if err := json.Unmarshal(rb, &rr); err != nil {
			return err
		}
		acc := scoreTank(tt, &rr, truthByTank[m.TankID], fleet.Days)
		report.TankVerdicts = append(report.TankVerdicts, acc)

		trueL := normalizeFault(tt.Fault)
		diagL := rr.Diagnosis
		report.ConfusionMatrix[trueL][diagL]++
		if acc.LabelCorrect {
			report.LabelAccuracy++
		}

		sumRMSRecon += acc.RMSVarianceStd
		sumRMSNaive += acc.RMSVarianceNaive
		sumImprove += acc.RMSEImprovement
		if ws, wn, wn2 := seasonalRMS(&rr, true); wn2 > 0 {
			winterSStd += ws * ws * float64(wn2)
			winterSNaive += wn * wn * float64(wn2)
			winterN += wn2
		}
		if ss, sn, sn2 := seasonalRMS(&rr, false); sn2 > 0 {
			summerSStd += ss * ss * float64(sn2)
			summerSNaive += sn * sn * float64(sn2)
			summerN += sn2
		}

		pa, ok := prodAcc[m.ProductCode]
		if !ok {
			pa = &struct {
				correct, n      int
				rmsR, rmsN, imp float64
			}{}
			prodAcc[m.ProductCode] = pa
		}
		pa.n++
		if acc.LabelCorrect {
			pa.correct++
		}
		pa.rmsR += acc.RMSVarianceStd
		pa.rmsN += acc.RMSVarianceNaive
		pa.imp += acc.RMSEImprovement

		if tt.Fault == "leak" {
			report.LeakDetection.TrueLeaks++
			if rr.Leak.Detected {
				report.LeakDetection.Detected++
				lags = append(lags, acc.LeakDetectionLag)
				if acc.LeakDetectionLag > report.LeakDetection.MaxLagDays {
					report.LeakDetection.MaxLagDays = acc.LeakDetectionLag
				}
				if tt.LeakRateLh > 0 {
					rateErrs = append(rateErrs, acc.LeakRateRelError)
				}
			}
		} else if rr.Leak.Detected {
			report.LeakDetection.FalseAlarms++
		}
	}

	n := float64(report.TankCount)
	report.LabelAccuracy /= n
	report.NaiveComparison.MeanRMSRecon = sumRMSRecon / n
	report.NaiveComparison.MeanRMSNaive = sumRMSNaive / n
	report.NaiveComparison.MeanImprovementPct = sumImprove / n
	if winterN > 0 {
		wStd := math.Sqrt(winterSStd / float64(winterN))
		wNaive := math.Sqrt(winterSNaive / float64(winterN))
		report.NaiveComparison.WinterImprovementPct = improvementPct(wStd, wNaive)
	}
	if summerN > 0 {
		sStd := math.Sqrt(summerSStd / float64(summerN))
		sNaive := math.Sqrt(summerSNaive / float64(summerN))
		report.NaiveComparison.SummerImprovementPct = improvementPct(sStd, sNaive)
	}

	if len(lags) > 0 {
		report.LeakDetection.MeanLagDays = avg(float64s(lags))
	}
	report.LeakDetection.MeanRateRelError = avg(rateErrs)

	for code, pa := range prodAcc {
		report.ByProduct[code] = ProductStats{
			Tanks:              pa.n,
			LabelAccuracy:      float64(pa.correct) / float64(pa.n),
			MeanRMSRecon:       pa.rmsR / float64(pa.n),
			MeanRMSNaive:       pa.rmsN / float64(pa.n),
			MeanImprovementPct: pa.imp / float64(pa.n),
		}
	}

	sort.Slice(report.TankVerdicts, func(i, j int) bool {
		return report.TankVerdicts[i].TankID < report.TankVerdicts[j].TankID
	})

	if err := writeJSON(filepath.Join(outDir, "acceptance.json"), report); err != nil {
		return err
	}
	printSummary(report)
	return nil
}

func scoreTank(tt store.TankTruth, rr *recon.TankResult, days []store.TruthDay, totalDays int) TankAcceptance {
	acc := TankAcceptance{
		TankID:      tt.TankID,
		StationID:   tt.StationID,
		ProductCode: tt.ProductCode,
		TrueFault:   tt.Fault,
		DiagnosedAs: rr.Diagnosis,
	}
	trueL := normalizeFault(tt.Fault)
	acc.LabelCorrect = (rr.Diagnosis == trueL)

	// RMS of the daily variance under both methods, non-delivery days only.
	var sR, sN, sU, cnt float64
	for i := 1; i < len(rr.Daily); i++ {
		d := rr.Daily[i]
		if d.HasDelivery {
			continue
		}
		sR += d.VarianceStd * d.VarianceStd
		sN += d.VarianceNaive * d.VarianceNaive
		sU += math.Abs(d.Unexplained)
		cnt++
	}
	if cnt > 0 {
		acc.RMSVarianceStd = math.Sqrt(sR / cnt)
		acc.RMSVarianceNaive = math.Sqrt(sN / cnt)
		acc.MeanUnexplained = sU / cnt
		if acc.RMSVarianceNaive > 0 {
			acc.RMSEImprovement = (acc.RMSVarianceNaive - acc.RMSVarianceStd) /
				acc.RMSVarianceNaive * 100
		}
	}

	// Leak timing and rate.
	if tt.Fault == "leak" {
		acc.LeakTrueStartDay = tt.LeakStartDay
		acc.LeakTrueRateLh = tt.LeakRateLh
		if rr.Leak.Detected {
			acc.LeakAlarmDay = rr.Leak.AlarmDay
			acc.LeakDetectionLag = rr.Leak.AlarmDay - tt.LeakStartDay
			acc.LeakEstRateLh = rr.Leak.RateLh
			if tt.LeakRateLh > 0 {
				acc.LeakRateRelError = math.Abs(rr.Leak.RateLh-tt.LeakRateLh) / tt.LeakRateLh
			}
		} else {
			acc.LeakDetectionLag = totalDays - tt.LeakStartDay // never alarmed
		}
	}

	// Cumulative physical loss (truth) vs the engine's leak attribution.
	var trueLoss, attrLeak float64
	for _, td := range days {
		trueLoss += td.PhysicalLoss
	}
	for _, d := range rr.Daily {
		if d.LeakEffect < 0 {
			attrLeak += -d.LeakEffect
		}
	}
	acc.TrueCumulativeLossL = trueLoss
	acc.AttrCumulativeLeakL = attrLeak
	return acc
}

// seasonalRMS returns the RMS of the standard and naive variances over the
// winter (days 0–80, 300+) or summer (days 120–240) window, non-delivery
// days only. Aggregating RMS over the season — rather than averaging noisy
// single-day ratios — gives a stable seasonal comparison.
func seasonalRMS(rr *recon.TankResult, winter bool) (rmsStd, rmsNaive float64, n int) {
	var sStd, sNaive float64
	for _, d := range rr.Daily {
		if d.HasDelivery {
			continue
		}
		inWinter := d.Day < 80 || d.Day > 300
		inSummer := d.Day >= 120 && d.Day <= 240
		if winter && !inWinter {
			continue
		}
		if !winter && !inSummer {
			continue
		}
		sStd += d.VarianceStd * d.VarianceStd
		sNaive += d.VarianceNaive * d.VarianceNaive
		n++
	}
	if n == 0 {
		return 0, 0, 0
	}
	return math.Sqrt(sStd / float64(n)), math.Sqrt(sNaive / float64(n)), n
}

func normalizeFault(f string) string {
	if f == "" {
		return "none"
	}
	return f
}

func readTruthTanks(truthDir string) (map[string]store.TankTruth, error) {
	var all []store.TankTruth
	path := filepath.Join(truthDir, "tanks.jsonl")
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	for dec.More() {
		var t store.TankTruth
		if err := dec.Decode(&t); err != nil {
			return nil, err
		}
		all = append(all, t)
	}
	m := map[string]store.TankTruth{}
	for _, t := range all {
		m[t.TankID] = t
	}
	return m, nil
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}

// improvementPct is the percentage by which the standard-method RMS beats the
// naive-method RMS (positive = standard method is better).
func improvementPct(rmsStd, rmsNaive float64) float64 {
	if rmsNaive <= 0 {
		return 0
	}
	return (rmsNaive - rmsStd) / rmsNaive * 100
}

func avg(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := 0.0
	for _, x := range xs {
		s += x
	}
	return s / float64(len(xs))
}

func float64s(xs []int) []float64 {
	out := make([]float64, len(xs))
	for i, x := range xs {
		out[i] = float64(x)
	}
	return out
}

func printSummary(r FleetAcceptance) {
	fmt.Fprintln(os.Stderr, "\n================ 验收报告 ================")
	fmt.Fprintf(os.Stderr, "罐数 %d  站点 %d  天数 %d\n", r.TankCount, r.Stations, r.Days)
	fmt.Fprintf(os.Stderr, "故障标签准确率: %.1f%%\n", 100*r.LabelAccuracy)
	fmt.Fprintln(os.Stderr, "\n混淆矩阵 (行=真实, 列=判别):")
	header := "真实\\判别"
	for _, l := range []string{"none", "table", "dispenser", "leak", "ambiguous"} {
		header += fmt.Sprintf("%11s", l)
	}
	fmt.Fprintln(os.Stderr, header)
	for _, trueL := range []string{"none", "table", "dispenser", "leak"} {
		line := fmt.Sprintf("%9s", trueL)
		for _, diagL := range []string{"none", "table", "dispenser", "leak", "ambiguous"} {
			line += fmt.Sprintf("%11d", r.ConfusionMatrix[trueL][diagL])
		}
		fmt.Fprintln(os.Stderr, line)
	}
	ld := r.LeakDetection
	fmt.Fprintf(os.Stderr, "\n渗漏: 真实 %d, 检出 %d, 误报 %d, 平均延迟 %.1f 天, 最长 %d 天, 速率平均误差 %.1f%%\n",
		ld.TrueLeaks, ld.Detected, ld.FalseAlarms, ld.MeanLagDays, ld.MaxLagDays, 100*ld.MeanRateRelError)
	nc := r.NaiveComparison
	fmt.Fprintf(os.Stderr, "\n温度折算 vs 朴素法:\n  标准法平均RMS %.1f L  朴素法平均RMS %.1f L  改善 %.1f%%\n",
		nc.MeanRMSRecon, nc.MeanRMSNaive, nc.MeanImprovementPct)
	fmt.Fprintf(os.Stderr, "  冬季改善 %.1f%%   夏季改善 %.1f%%\n",
		nc.WinterImprovementPct, nc.SummerImprovementPct)
	fmt.Fprintln(os.Stderr, "==========================================")
}
