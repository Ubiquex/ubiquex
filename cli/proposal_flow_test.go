package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// TestAcceptThenWhy exercises the whole Slice 2 loop through the CLI
// surface: a hand-written proposal JSON file, `ubx accept` (local approval +
// ledger append), then the why tool reading it back.
func TestAcceptThenWhy(t *testing.T) {
	ledgerDir := t.TempDir()
	proposalPath := filepath.Join(t.TempDir(), "proposal.json")

	writeFile(t, proposalPath, nextIn(t, ledgerDir, "payments", `{
		"schema_version": 1,
		"stack": "payments",
		"parent": "",
		"kind": "change",
		"intent": {
			"summary": "postgres for payments, modeled on staging",
			"sources": [
				{"kind": "dialogue", "ref": "d-99f2", "content_hash": "sha256:abc123"}
			]
		},
		"delta": {
			"creates": [
				{"stack": "payments", "type": "aws_db_instance", "name": "payments-db", "provider": {"source": "hashicorp/aws", "version": "6.60.0"}}
			]
		},
		"resolution": {"resolved_at": "2026-07-10T00:00:00Z"},
		"cost_delta": {"monthly_usd": 59},
		"blast_radius": {"creates": 1, "modifies": 0, "destroys": 0},
		"status": "draft"
	}`))

	acceptOut := &bytes.Buffer{}
	acceptCmd := NewRootCmd()
	acceptCmd.SetOut(acceptOut)
	acceptCmd.SetErr(acceptOut)
	acceptCmd.SetArgs([]string{"accept", proposalPath, "--ledger", ledgerDir})
	if err := acceptCmd.Execute(); err != nil {
		t.Fatalf("ubx accept: %v\noutput: %s", err, acceptOut.String())
	}

	matches := regexp.MustCompile(`accepted ([0-9a-f]{64})`).FindStringSubmatch(acceptOut.String())
	if matches == nil {
		t.Fatalf("could not find accepted proposal ID in output: %s", acceptOut.String())
	}
	id := matches[1]

	why, got := whyOf(t, ledgerDir, id)
	rec := why.Records[0]
	if !strings.Contains(rec.Summary, "postgres for payments") {
		t.Fatalf("why output missing intent summary: %s", got)
	}
	if len(rec.Sources) != 1 || rec.Sources[0].Ref != "d-99f2" {
		t.Fatalf("why output missing intent source: %s", got)
	}
	if rec.Acceptance.Method != "local" {
		t.Fatalf("why output missing acceptance method: %s", got)
	}

	// Also verify directly against core.Ledger that the on-disk record is
	// exactly what accept reported.
	ledger := core.Open(ledgerDir)
	p, err := ledger.Read(id)
	if err != nil {
		t.Fatalf("core.Ledger.Read: %v", err)
	}
	if p.Status != core.StatusAccepted {
		t.Fatalf("status = %q, want %q", p.Status, core.StatusAccepted)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
