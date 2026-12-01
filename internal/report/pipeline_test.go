package report

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// TestEndToEndAcceptance runs a compact but statistically meaningful fleet
// through the whole pipeline and asserts the headline acceptance criteria:
// leak recall, low false-alarm rate, label accuracy and the temperature
// correction advantage over the naive method.
func TestEndToEndAcceptance(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "prod")
	truthDir := filepath.Join(root, "truth")
	reconDir := filepath.Join(root, "recon")
	reportDir := filepath.Join(root, "report")

	// 24 stations = 72 tanks over a full year gives all fault classes room.
	if err := RunSimulation(24, 365, dataDir, truthDir); err != nil {
		t.Fatal(err)
	}
	if err := RunReconciliation(dataDir, reconDir); err != nil {
		t.Fatal(err)
	}
	if err := RunAcceptance(dataDir, truthDir, reconDir, reportDir); err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(filepath.Join(reportDir, "acceptance.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rep FleetAcceptance
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}

	if rep.TankCount != 72 {
		t.Fatalf("tank count = %d, want 72", rep.TankCount)
	}
	// Every injected leak must be detected (the core safety requirement).
	if rep.LeakDetection.Detected != rep.LeakDetection.TrueLeaks || rep.LeakDetection.TrueLeaks == 0 {
		t.Fatalf("leak recall %d/%d", rep.LeakDetection.Detected, rep.LeakDetection.TrueLeaks)
	}
	// False alarms under 6 % of non-leak tanks.
	nonLeak := rep.TankCount - rep.LeakDetection.TrueLeaks
	if float64(rep.LeakDetection.FalseAlarms)/float64(nonLeak) > 0.06 {
		t.Fatalf("false alarm rate too high: %d/%d", rep.LeakDetection.FalseAlarms, nonLeak)
	}
	// Detection lag must be bounded and positive on average.
	if rep.LeakDetection.MeanLagDays < 0 || rep.LeakDetection.MeanLagDays > 21 {
		t.Fatalf("mean leak lag %.1f outside [0,21]", rep.LeakDetection.MeanLagDays)
	}
	// Temperature-corrected method must beat the naive baseline overall.
	if rep.NaiveComparison.MeanImprovementPct <= 0 {
		t.Fatalf("standard method not better than naive: %.1f%%", rep.NaiveComparison.MeanImprovementPct)
	}
	if rep.NaiveComparison.WinterImprovementPct <= 0 {
		t.Fatalf("winter improvement non-positive: %.1f%%", rep.NaiveComparison.WinterImprovementPct)
	}
	// Overall label accuracy above 80 % across the four fault classes.
	if rep.LabelAccuracy < 0.8 {
		t.Fatalf("label accuracy %.3f below 0.8", rep.LabelAccuracy)
	}
}
