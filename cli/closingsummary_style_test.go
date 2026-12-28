package cli

import (
	"strings"
	"testing"
)

// TestScanFleet_TTY_ClosingSummary_StyledByOutcome: `ubx scan --stack`'s
// closing summary has a blank line before it and is bold throughout, the
// whole line green when the run is clean, yellow and red per count otherwise
// (UBI-76).
func TestScanFleet_TTY_ClosingSummary_StyledByOutcome(t *testing.T) {
	adoptEnv := []string{"FAKEPROVIDER_MODE=ok-v6"}

	cleanDir := t.TempDir()
	adoptViaCLI(t, cleanDir, "payments", "fake_widget", "widget-fleet-clean", `{"name":"widget-fleet-clean","tags":{"env":"prod"}}`, adoptEnv)
	cleanOut, err := runUbxTTY(t, "", []string{"FAKEPROVIDER_MODE=ok-v6", "NO_COLOR="}, "scan", "--ledger-dir", cleanDir, "--stack", "payments", "--provider", fakeProviderBinary, "--no-attribution")
	if err != nil {
		t.Fatalf("ubx scan --stack (clean): %v\noutput: %s", err, cleanOut)
	}
	wantCleanSummary := ansiBold + ansiGreen + "no drift: all 1 resource(s) in stack payments match the ledger" + ansiReset
	if !strings.HasPrefix(cleanOut, "\n"+wantCleanSummary) {
		t.Fatalf("expected a leading blank line then the bold-green closing summary %q, got: %q", wantCleanSummary, cleanOut)
	}

	driftDir := t.TempDir()
	adoptViaCLI(t, driftDir, "payments", "fake_widget", "widget-fleet-drifted", `{"name":"widget-fleet-drifted","tags":{"env":"prod"}}`, adoptEnv)
	driftOut, err := runUbxTTY(t, "", []string{"FAKEPROVIDER_MODE=ok-v6", "FAKEPROVIDER_EXTRA_TAG=mutated=yes", "NO_COLOR="}, "scan", "--ledger-dir", driftDir, "--stack", "payments", "--provider", fakeProviderBinary, "--no-attribution")
	if err == nil {
		t.Fatal("expected a non-zero exit for a drifted fleet scan")
	}
	if !strings.Contains(driftOut, "\n\n"+ansiBold+"1 resource(s) scanned, "+ansiYellow+"1 drifted"+ansiReset+ansiBold) {
		t.Fatalf("expected a blank line then the bold+yellow closing summary, got: %q", driftOut)
	}
}
