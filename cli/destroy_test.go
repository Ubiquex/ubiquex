package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
	"github.com/ubiquex/ubiquex/core/executor"
)

// TestDestroy_HappyPath_ShipsAndTombstones is UBI-49 finding #7's own
// acceptance test: a tracked address is destroyed by an intent file that
// has nothing but the address, given to `ubx plan`, then shipped through the
// standard double consent (--confirm-destroys at ship time, exactly like any
// other destroy-carrying plan) into a real tombstone. Mirrors
// TestWhy_RendersDestroyedResource's own adopt-then-destroy setup, but
// without a separate `ubx resolve`/`ubx accept`.
func TestDestroy_HappyPath_ShipsAndTombstones(t *testing.T) {
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	addr := "payments.fake_widget.old-widget"

	adoptOut, err := runUbx(t, env, "scan",
		"--provider", fakeProviderBinary,
		"--stack", "payments", "--type", "fake_widget", "--name", "old-widget",
		"--lookup", `{"id":"old-widget"}`,
		"--ledger-dir", ledgerDir,
		"--out", filepath.Join(ledgerDir, "adopt.json"),
	)
	if exitCode(err) != 1 {
		t.Fatalf("ubx scan (adopt): %v\noutput: %s", err, adoptOut)
	}
	if _, err := runUbx(t, env, "accept", filepath.Join(ledgerDir, "adopt.json"), "--ledger-dir", ledgerDir); err != nil {
		t.Fatalf("ubx accept (adopt): %v", err)
	}

	termOut, err := planDestroy(t, env, ledgerDir, addr, "--provider", fakeProviderBinary)
	if err != nil {
		t.Fatalf("plan the destroy: %v\noutput: %s", err, termOut)
	}
	if !strings.Contains(termOut, "delta: +0 ~0 -1") {
		t.Fatalf("expected a 1-destroy receipt, got: %s", termOut)
	}
	hash := mustExtractPlanHash(t, ledgerDir, termOut)

	shipOut, err := runUbx(t, env, "ship", hash, "--provider", fakeProviderBinary, "--ledger-dir", ledgerDir, "--confirm-destroys", "--yes")
	if err != nil {
		t.Fatalf("ubx ship --confirm-destroys: %v\noutput: %s", err, shipOut)
	}
	// The proposal's own ID IS its content hash (ubiquex-knowledge/docs/engine/schema.md) -- ship's
	// inline accept never changes it, so the plan's own full hash (already
	// known from mustExtractPlanHash, above) is reused directly rather
	// than re-extracting it from ship's own "accepted <hash>" line, which
	// only ever prints the short form now (UBI-49 polish).
	why, text := whyOf(t, ledgerDir, hash)
	if c := why.Records[0].Changes; len(c) != 1 || c[0].Address != addr || c[0].Op != "destroy" || c[0].Outcome != outcomeApplied {
		t.Fatalf("expected the destroy of %s as applied, got: %s", addr, text)
	}
	if steps := why.Records[0].Applied.Steps; len(steps) != 1 || !slices.ContainsFunc(steps[0].ReadBacks, func(r core.ReconciliationAttempt) bool { return r.Outcome == executor.OutcomeDestroyed }) {
		t.Fatalf("expected a read-back that says %s, got: %s", executor.OutcomeDestroyed, text)
	}
}

// TestDestroy_MissingTarget_Refused proves `ubx plan` surfaces
// core/resolver/destroys.go's own ErrDestroyTargetMissing for an address
// the ledger has never heard of -- no new validation, the same check a
// hand-written destroys[] intent file already gets via resolver.Resolve.
func TestDestroy_MissingTarget_Refused(t *testing.T) {
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	out, err := planDestroy(t, env, ledgerDir, "payments.fake_widget.never-existed", "--provider", fakeProviderBinary)
	requireExitCode(t, err, 2, out)
	if !strings.Contains(err.Error(), "never recorded") {
		t.Fatalf("expected a missing-destroy-target error, got: %v", err)
	}
}

// TestDestroy_OrphanProtection_Refused proves `ubx plan` surfaces
// ErrDestroyOrphaned for a resource another resource still depends on --
// mirroring TestResolveAcceptShip_CreateChain_RealFakeProvider's own
// primary+mirror $ref setup (mirror's config genuinely references
// primary's own name/id), then destroying primary alone without also
// destroying or updating mirror.
func TestDestroy_OrphanProtection_Refused(t *testing.T) {
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	intentPath := filepath.Join(ledgerDir, "intent.json")
	writeIntentFile(t, intentPath, map[string]interface{}{
		"schema_version": 1,
		"kind":           "ubx:intent/v1",
		"stack":          "payments",
		"intent":         map[string]interface{}{"summary": "primary + mirror create chain"},
		"resources": []map[string]interface{}{
			{
				"type": "fake_widget",
				"name": "primary",
				"op":   "create",
				"config": map[string]interface{}{
					"name": "primary-widget",
				},
			},
			{
				"type": "fake_widget",
				"name": "mirror",
				"op":   "create",
				"config": map[string]interface{}{
					"name": map[string]interface{}{
						"$ref": map[string]interface{}{"to": "payments.fake_widget.primary.name"},
					},
				},
			},
		},
	})
	planOut, err := runUbx(t, env, "plan", intentPath, "--provider", fakeProviderBinary, "--ledger-dir", ledgerDir)
	if err != nil {
		t.Fatalf("ubx plan: %v\noutput: %s", err, planOut)
	}
	hash := mustExtractPlanHash(t, ledgerDir, planOut)
	if _, err := runUbx(t, env, "ship", hash, "--provider", fakeProviderBinary, "--ledger-dir", ledgerDir, "--yes"); err != nil {
		t.Fatalf("ubx ship: %v", err)
	}

	out, err := planDestroy(t, env, ledgerDir, "payments.fake_widget.primary", "--provider", fakeProviderBinary)
	requireExitCode(t, err, 2, out)
	if !strings.Contains(err.Error(), "still referenced by") {
		t.Fatalf("expected an orphan-protection error, got: %v", err)
	}
}

// planDestroy gives `ubx plan` an intent file that destroys addr and does
// nothing else.
func planDestroy(t *testing.T, env []string, ledgerDir, addr string, flags ...string) (string, error) {
	t.Helper()
	stack, _, _ := strings.Cut(addr, ".")
	// Not t.TempDir(), which has the test's name: ubx plan prints the path.
	tmp, err := os.MkdirTemp("", "ubx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmp) })
	path := filepath.Join(tmp, "destroy.json")
	writeIntentFile(t, path, map[string]any{
		"schema_version": 1,
		"kind":           "ubx:intent/v1",
		"stack":          stack,
		"intent":         map[string]any{"summary": "remove " + addr},
		"destroys":       []string{addr},
	})
	return runUbx(t, env, append([]string{"plan", path, "--ledger-dir", ledgerDir}, flags...)...)
}

// plannedDestroy is planDestroy with the provider that the config names, where
// it has to work.
func plannedDestroy(t *testing.T, ledgerDir, addr string) string {
	t.Helper()
	out, err := planDestroy(t, nil, ledgerDir, addr)
	if err != nil {
		t.Fatalf("plan the destroy of %s: %v\n%s", addr, err, out)
	}
	return out
}

// TestDestroy_AsTheHelpSays: the intent file in the help of `ubx plan` does
// what it is there for, and the "next:" line of its plan ships it.
func TestDestroy_AsTheHelpSays(t *testing.T) {
	help := newPlanCmd().Long
	at := strings.Index(help, "  {\n")
	if at < 0 {
		t.Fatalf("no intent file in it:\n%s", help)
	}
	var intent map[string]any
	if err := json.NewDecoder(strings.NewReader(help[at:])).Decode(&intent); err != nil {
		t.Fatal(err)
	}
	if want := []any{"payments.aws_sqs_queue.old"}; !reflect.DeepEqual(intent["destroys"], want) {
		t.Fatalf("it destroys %v", intent["destroys"])
	}
	dir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	addr := seedShippedWidget(t, dir, "payments", "old")
	intent["destroys"] = []string{addr}
	path := filepath.Join(dir, "remove.json")
	writeIntentFile(t, path, intent)
	planned, err := runUbx(t, env, "plan", path, "--provider", fakeProviderBinary, "--ledger-dir", dir)
	if err != nil {
		t.Fatalf("ubx plan: %v\n%s", err, planned)
	}
	_, next, _ := strings.Cut(planned, "next: ubx ")
	args := strings.Fields(next)
	if len(args) != 3 || args[2] != "--confirm-destroys" {
		t.Fatalf("next is %q:\n%s", args, planned)
	}
	if out, err := runUbx(t, env, args[0], args[1], "--yes", "--provider", fakeProviderBinary, "--ledger-dir", dir); err == nil || !strings.Contains(err.Error(), "pass --confirm-destroys") {
		t.Errorf("without the flag: %v\n%s", err, out)
	}
	out, err := runUbx(t, env, append(args, "--yes", "--provider", fakeProviderBinary, "--ledger-dir", dir)...)
	if err != nil || !strings.Contains(out, "1 shipped") {
		t.Errorf("ubx ship: %v\n%s", err, out)
	}
}
