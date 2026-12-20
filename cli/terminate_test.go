package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestTerminate_HappyPath_ShipsAndTombstones is UBI-49 finding #7's own
// acceptance test: a tracked address is terminated with no authoring
// document at all -- the address is the whole spec -- saved to the plan
// store like `ubx plan`, then shipped through the standard double
// consent (--confirm-destroys at ship time, exactly like any other
// destroy-carrying plan) into a real tombstone. Mirrors
// TestWhy_RendersDestroyedResource's own adopt-then-destroy setup, but
// through `ubx terminate` instead of a hand-written destroys[] intent
// file + separate `ubx resolve`/`ubx accept`.
func TestTerminate_HappyPath_ShipsAndTombstones(t *testing.T) {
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

	termOut, err := runUbx(t, env, "terminate", addr, "--provider", fakeProviderBinary, "--ledger-dir", ledgerDir)
	if err != nil {
		t.Fatalf("ubx terminate: %v\noutput: %s", err, termOut)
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
	whyOut, err := runUbx(t, env, "why", hash, "--ledger-dir", ledgerDir)
	if err != nil {
		t.Fatalf("ubx why %s: %v\noutput: %s", hash, err, whyOut)
	}
	if !strings.Contains(whyOut, addr+" destroy") {
		t.Fatalf("expected a \"%s destroy\" line, got: %s", addr, whyOut)
	}
	if !strings.Contains(whyOut, "(destroyed)") {
		t.Fatalf("expected the terminal transition annotated \"(destroyed)\", got: %s", whyOut)
	}
}

// TestTerminate_MissingTarget_Refused proves terminate surfaces
// core/resolver/destroys.go's own ErrDestroyTargetMissing for an address
// the ledger has never heard of -- no new validation, the same check a
// hand-written destroys[] intent file already gets via resolver.Resolve.
func TestTerminate_MissingTarget_Refused(t *testing.T) {
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	out, err := runUbx(t, env, "terminate", "payments.fake_widget.never-existed", "--provider", fakeProviderBinary, "--ledger-dir", ledgerDir)
	requireExitCode(t, err, 2, out)
	if !strings.Contains(err.Error(), "never recorded") {
		t.Fatalf("expected a missing-destroy-target error, got: %v", err)
	}
}

// TestTerminate_OrphanProtection_Refused proves terminate surfaces
// ErrDestroyOrphaned for a resource another resource still depends on --
// mirroring TestResolveAcceptShip_CreateChain_RealFakeProvider's own
// primary+mirror $ref setup (mirror's config genuinely references
// primary's own name/id), then terminating primary alone without also
// destroying or updating mirror.
func TestTerminate_OrphanProtection_Refused(t *testing.T) {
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

	out, err := runUbx(t, env, "terminate", "payments.fake_widget.primary", "--provider", fakeProviderBinary, "--ledger-dir", ledgerDir)
	requireExitCode(t, err, 2, out)
	if !strings.Contains(err.Error(), "still referenced by") {
		t.Fatalf("expected an orphan-protection error, got: %v", err)
	}
}

// TestTerminate_AddressesFromDifferentStacks_Refused is terminate's own
// new validation (not a resolver.Resolve behavior) -- a proposal is
// always single-stack, so mixed-stack addresses are refused before ever
// touching a ledger.
func TestTerminate_AddressesFromDifferentStacks_Refused(t *testing.T) {
	out, err := runUbx(t, nil, "terminate", "payments.fake_widget.a", "staging.fake_widget.b", "--ledger-dir", t.TempDir())
	requireExitCode(t, err, 2, out)
	if !strings.Contains(err.Error(), "different stacks") {
		t.Fatalf("expected a mixed-stack error, got: %v", err)
	}
}

// TestDestroy_TeachesTowardTerminate proves "ubx destroy" is never a
// silent alias -- the founder's own "decide at build" note on finding #7,
// resolved toward a teaching error (ubiquex-knowledge/records/retired/cli-output-spec.md principle 6).
func TestDestroy_TeachesTowardTerminate(t *testing.T) {
	out, err := runUbx(t, nil, "destroy", "payments.fake_widget.old-widget")
	requireExitCode(t, err, 2, out)
	if !strings.Contains(err.Error(), "ubx terminate") {
		t.Fatalf("expected the error to name ubx terminate, got: %v", err)
	}
}
