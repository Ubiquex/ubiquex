package cli

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// TestScan_JSON_New: --json's stable payload for a never-seen resource --
// the whole point of --json is that it's the ONLY thing on stdout, so
// unmarshaling the raw, untrimmed output must succeed (any stray human-text
// line before or after the JSON document would break this).
func TestScan_JSON_New(t *testing.T) {
	ledgerDir := t.TempDir()
	out, err := runUbx(t, []string{"FAKEPROVIDER_MODE=ok-v6"}, "scan",
		"--provider", fakeProviderBinary,
		"--stack", "payments",
		"--type", "fake_widget",
		"--name", "widget-json-new",
		"--lookup", `{"name":"widget-json-new"}`,
		"--ledger-dir", ledgerDir,
		"--json",
	)
	requireExitCode(t, err, 1, out)

	var payload scanJSON
	if jsonErr := json.Unmarshal([]byte(out), &payload); jsonErr != nil {
		t.Fatalf("stdout must be exactly one JSON document, got parse error %v for: %s", jsonErr, out)
	}
	if payload.Format != jsonFormatVersion {
		t.Errorf("format = %d, want %d", payload.Format, jsonFormatVersion)
	}
	if payload.Outcome != "new" {
		t.Errorf("outcome = %q, want \"new\"", payload.Outcome)
	}
	if payload.Address != (addressJSON{Stack: "payments", Type: "fake_widget", Name: "widget-json-new"}) {
		t.Errorf("address = %+v, want the scanned address", payload.Address)
	}
	if len(payload.Proposals) != 1 || payload.Proposals[0].Kind != "adoption" {
		t.Errorf("expected exactly one adoption proposal, got: %+v", payload.Proposals)
	}
}

// TestScan_JSON_Unchanged: the "no drift" outcome, exit 0, empty proposals.
func TestScan_JSON_Unchanged(t *testing.T) {
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	adoptPath := filepath.Join(t.TempDir(), "adopt.json")
	if _, err := runUbx(t, env, "scan",
		"--provider", fakeProviderBinary,
		"--stack", "payments",
		"--type", "fake_widget",
		"--name", "widget-json-clean",
		"--lookup", `{"name":"widget-json-clean"}`,
		"--ledger-dir", ledgerDir,
		"--out", adoptPath,
	); exitCode(err) != 1 {
		t.Fatalf("ubx scan (adopt): %v", err)
	}
	if _, err := runUbx(t, env, "accept", adoptPath, "--ledger-dir", ledgerDir); err != nil {
		t.Fatalf("ubx accept: %v", err)
	}

	out, err := runUbx(t, env, "scan",
		"--provider", fakeProviderBinary,
		"--stack", "payments",
		"--type", "fake_widget",
		"--name", "widget-json-clean",
		"--lookup", `{"name":"widget-json-clean"}`,
		"--ledger-dir", ledgerDir,
		"--propose", "adopt",
		"--json",
	)
	requireExitCode(t, err, 0, out)

	var payload scanJSON
	if jsonErr := json.Unmarshal([]byte(out), &payload); jsonErr != nil {
		t.Fatalf("stdout must be exactly one JSON document, got: %v for: %s", jsonErr, out)
	}
	if payload.Outcome != "unchanged" {
		t.Errorf("outcome = %q, want \"unchanged\"", payload.Outcome)
	}
	if len(payload.Proposals) != 0 {
		t.Errorf("expected no proposals for an unchanged scan, got: %+v", payload.Proposals)
	}
}
