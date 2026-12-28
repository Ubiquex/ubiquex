package cli

import (
	"os"
	"path/filepath"
	"testing"
)

const unshippedV1Intent = `{
  "schema_version": 1,
  "kind": "ubx:intent/v1",
  "stack": "payments",
  "intent": {"summary": "v1"},
  "resources": [
    {"type": "fake_widget", "name": "q", "op": "create", "config": {"name": "widget-v1"}}
  ]
}`

const unshippedV2Intent = `{
  "schema_version": 1,
  "kind": "ubx:intent/v1",
  "stack": "payments",
  "intent": {"summary": "v2"},
  "resources": [
    {"type": "fake_widget", "name": "q", "op": "modify", "config": {"name": "widget-v2"}}
  ]
}`

// TestRestore_NothingWhenTheChangeNeverShipped pins the distinction
// between the two ways a restore can propose nothing.
//
// A restore that silently does nothing is the worst failure this feature
// can have, so "it proposed nothing" must be traceable to a reason rather
// than trusted. There are two reasons and only one is a bug:
//
//   - the change it would undo never shipped, so the ledger still holds
//     the target head's own shape and there is genuinely nothing to move
//   - the change DID ship and restore failed to notice, which would be
//     the bug
//
// This covers the first. TestRestore_ExactState_CreateModifyDestroy_
// RealFakeProvider covers the second by asserting a real modify when the
// change did ship, so the pair distinguishes them.
//
// The mechanism is FoldState's own shipped gating: an accepted but never
// shipped kind:change modify does not fold into current state, so restore
// compares the target head against a present that never moved.
func TestRestore_NothingWhenTheChangeNeverShipped(t *testing.T) {
	requireHermeticSandbox(t)
	dir := t.TempDir()
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	targetHead := resolveAcceptShip(t, dir, ledgerDir, env, unshippedV1Intent, "v1")

	// Resolve and ACCEPT the v2 change, but never ship it. The proposal
	// is in the ledger; its effect is not.
	intentPath := filepath.Join(dir, "v2.json")
	if err := os.WriteFile(intentPath, []byte(unshippedV2Intent), 0o644); err != nil {
		t.Fatal(err)
	}
	resolvedPath := filepath.Join(dir, "v2-resolved.json")
	if out, err := runUbx(t, env, "resolve", intentPath, "--provider", fakeProviderBinary,
		"--ledger-dir", ledgerDir, "--out", resolvedPath, "--timeout", "60s"); err != nil {
		t.Fatalf("resolve v2: %v\n%s", err, out)
	}
	acceptOut, err := runUbx(t, env, "accept", resolvedPath, "--ledger-dir", ledgerDir)
	if err != nil {
		t.Fatalf("accept v2: %v\n%s", err, acceptOut)
	}

	// An unshipped change left nothing to restore.
	nothingToRestoreOf(t, ledgerDir, targetHead)

	// And the same restore against a SHIPPED v2 does propose the change
	// back, which is what makes the answer above meaningful rather
	// than a restore that never proposes anything.
	changeID := mustExtractID(t, acceptOut)
	if shipOut, err := runUbx(t, env, "ship", changeID, "--provider", fakeProviderBinary, "--ledger-dir", ledgerDir); err != nil {
		t.Fatalf("ship v2: %v\n%s", err, shipOut)
	}
	_, doc := parseRestorePlan(t, ledgerDir, planRestoreOf(t, ledgerDir, targetHead))
	if len(doc.Delta.Modifies) != 1 {
		t.Fatalf("once the change shipped, restore must propose moving it back, got: %+v", doc.Delta)
	}
	if got := string(doc.Delta.Modifies[0].After["name"]); got != `"widget-v1"` {
		t.Errorf("the restore does not move the resource back to the target head's value: %s", got)
	}
}
