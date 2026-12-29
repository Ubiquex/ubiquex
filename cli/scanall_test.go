package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

func writeState(t *testing.T, resourcesJSON string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "onboard.tfstate")
	writeFile(t, path, `{"version": 4, "resources": [`+resourcesJSON+`]}`)
	return path
}

func TestScanAll_Basic(t *testing.T) {
	statePath := writeState(t, `
		{"mode": "managed", "type": "fake_widget", "name": "api", "instances": [{"attributes": {"id": "api"}}]},
		{"mode": "managed", "type": "fake_widget", "name": "worker", "instances": [
			{"index_key": 0, "attributes": {"id": "worker-0"}},
			{"index_key": 1, "attributes": {"id": "worker-1"}}
		]},
		{"mode": "data", "type": "aws_ami", "name": "ignored", "instances": [{"attributes": {"id": "ami-1"}}]}
	`)
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	withSettings(t, ledgerDir, "payments")
	out, err := runUbx(t, env, "scan", "--all", "--tfstate", statePath,
		"--ledger", ledgerDir)
	if err != nil {
		t.Fatalf("ubx scan --all: %v\noutput: %s", err, out)
	}

	const stack = "payments" // what the ledger is of, and not what the file is called
	if !strings.Contains(out, stack+".fake_widget.api") {
		t.Fatalf("expected the api resource adopted (stack %q), got: %s", stack, out)
	}
	if !strings.Contains(out, stack+".fake_widget.worker[0]") || !strings.Contains(out, stack+".fake_widget.worker[1]") {
		t.Fatalf("expected both count instances adopted, got: %s", out)
	}
	if strings.Contains(out, "aws_ami") {
		t.Fatalf("data source must be ignored entirely, got: %s", out)
	}
	if !strings.Contains(out, "3 adopted, 0 skipped") {
		t.Fatalf("expected a 3-adopted summary, got: %s", out)
	}
}

// TestScanAll_OneProposalAdoptsAll: what --all finds is in one proposal, which is
// accepted once, and then the ledger has each resource with its state and lookup.
func TestScanAll_OneProposalAdoptsAll(t *testing.T) {
	statePath := writeState(t, `
		{"mode": "managed", "type": "fake_widget", "name": "a", "instances": [{"attributes": {"id": "a"}}]},
		{"mode": "managed", "type": "fake_widget", "name": "b", "instances": [{"attributes": {"id": "b"}}]},
		{"mode": "managed", "type": "fake_widget", "name": "c", "instances": [{"attributes": {"id": "c"}}]}
	`)
	ledgerDir := t.TempDir()
	file := filepath.Join(t.TempDir(), "adopt.json")
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	withSettings(t, ledgerDir, "payments")

	out, err := runUbx(t, env, "scan", "--all", "--tfstate", statePath, "--ledger", ledgerDir, "--out", file)
	if err != nil || !strings.Contains(out, "3 adopted, 0 skipped") || !strings.Contains(out, "ubx accept "+file) {
		t.Fatalf("ubx scan --all: %v\n%s", err, out)
	}
	if out, err := runUbx(t, env, "accept", file, "--ledger", ledgerDir); err != nil {
		t.Fatalf("ubx accept: %v\n%s", err, out)
	}
	l := core.Open(ledgerDir)
	chain, err := l.Chain()
	if err != nil || len(chain) != 2 || chain[1].Kind != core.KindAdoption {
		t.Fatalf("the ledger has %d entries (%v)", len(chain), err)
	}
	for _, name := range []string{"a", "b", "c"} {
		addr := core.Address{Stack: "payments", Type: "fake_widget", Name: name}
		if _, found, err := l.FoldState(addr); err != nil || !found {
			t.Errorf("%s has no state: %v", addr, err)
		}
		if lookup, _, err := l.LastLookup(addr); err != nil || !core.SameLookup(lookup, json.RawMessage(`{"id":"`+name+`"}`)) {
			t.Errorf("%s has the lookup %s: %v", addr, lookup, err)
		}
	}
}

// TestScanAll_OneResourceTwiceIsSkipped: two entries of the state file, or one of it
// and one of the ledger, with one lookup are one resource. ubx accept refuses the
// second, and that would be all of the proposal.
func TestScanAll_OneResourceTwiceIsSkipped(t *testing.T) {
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	withSettings(t, ledgerDir, "payments")
	entry := func(name, id string) string {
		return `{"mode": "managed", "type": "fake_widget", "name": "` + name + `", "instances": [{"attributes": {"id": "` + id + `"}}]}`
	}
	for i, state := range []string{entry("a", "one") + "," + entry("again", "one"), entry("renamed", "one") + "," + entry("b", "two")} {
		file := filepath.Join(t.TempDir(), "adopt.json")
		out, err := runUbx(t, env, "scan", "--all", "--tfstate", writeState(t, state), "--ledger", ledgerDir, "--out", file)
		if exitCode(err) != 1 || !strings.Contains(out, "it has the lookup of payments.fake_widget.a") || !strings.Contains(out, "1 adopted, 1 skipped") {
			t.Fatalf("scan %d: %v\n%s", i, err, out)
		}
		if out, err := runUbx(t, env, "accept", file, "--ledger", ledgerDir); err != nil {
			t.Fatalf("accept %d: %v\n%s", i, err, out)
		}
	}
}

// TestScanAll_NothingToAdoptWritesNoFile: there is no proposal then.
func TestScanAll_NothingToAdoptWritesNoFile(t *testing.T) {
	ledgerDir := t.TempDir()
	file := filepath.Join(t.TempDir(), "adopt.json")
	withSettings(t, ledgerDir, "payments")
	out, err := runUbx(t, []string{"FAKEPROVIDER_MODE=ok-v6"}, "scan", "--all", "--tfstate", writeState(t, ""), "--ledger", ledgerDir, "--out", file)
	if err != nil || !strings.Contains(out, "0 adopted, 0 skipped") || strings.Contains(out, "ubx accept") {
		t.Errorf("%v\n%s", err, out)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Errorf("there is a file: %v", err)
	}
}

func TestScanAll_AlreadyKnownToLedgerSkipped(t *testing.T) {
	statePath := writeState(t, `
		{"mode": "managed", "type": "fake_widget", "name": "api", "instances": [{"attributes": {"id": "api"}}]}
	`)
	ledgerDir := t.TempDir()
	file := filepath.Join(t.TempDir(), "adopt.json")
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	withSettings(t, ledgerDir, "payments")
	out, err := runUbx(t, env, "scan", "--all", "--tfstate", statePath,
		"--ledger", ledgerDir, "--out", file)
	if err != nil {
		t.Fatalf("ubx scan --all (1st): %v\noutput: %s", err, out)
	}
	if _, err := runUbx(t, env, "accept", file, "--ledger", ledgerDir); err != nil {
		t.Fatalf("ubx accept: %v", err)
	}

	out2, err := runUbx(t, env, "scan", "--all", "--tfstate", statePath,
		"--ledger", ledgerDir)
	requireExitCode(t, err, 1, out2)
	if !strings.Contains(out2, "already known to the ledger") {
		t.Fatalf("expected the already-accepted resource skipped, got: %s", out2)
	}
	if !strings.Contains(out2, "0 adopted, 1 skipped") {
		t.Fatalf("expected a 0-adopted/1-skipped summary, got: %s", out2)
	}
}

func TestScanAll_UnknownTypeSkipped_WalkContinues(t *testing.T) {
	statePath := writeState(t, `
		{"mode": "managed", "type": "aws_totally_made_up", "name": "bad", "instances": [{"attributes": {"id": "x"}}]},
		{"mode": "managed", "type": "fake_widget", "name": "good", "instances": [{"attributes": {"id": "good"}}]}
	`)
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	withSettings(t, ledgerDir, "payments")
	out, err := runUbx(t, env, "scan", "--all", "--tfstate", statePath,
		"--ledger", ledgerDir)
	requireExitCode(t, err, 1, out)
	if !strings.Contains(out, "provider schema has no such type") {
		t.Fatalf("expected the bad-type resource skipped with a reason, got: %s", out)
	}
	if !strings.Contains(out, ".fake_widget.good") {
		t.Fatalf("expected the good resource still adopted -- the walk must continue, got: %s", out)
	}
	if !strings.Contains(out, "1 adopted, 1 skipped") {
		t.Fatalf("expected a 1-adopted/1-skipped summary, got: %s", out)
	}
}

func TestScanAll_MissingIdentitySkipped(t *testing.T) {
	statePath := writeState(t, `
		{"mode": "managed", "type": "fake_widget", "name": "no-id", "instances": [{"attributes": {"name": "no-id"}}]}
	`)
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	withSettings(t, ledgerDir, "payments")
	out, err := runUbx(t, env, "scan", "--all", "--tfstate", statePath,
		"--ledger", ledgerDir)
	requireExitCode(t, err, 1, out)
	if !strings.Contains(out, "no id attribute") {
		t.Fatalf("expected a missing-identity skip reason, got: %s", out)
	}
	if !strings.Contains(out, "0 adopted, 1 skipped") {
		t.Fatalf("expected a 0-adopted/1-skipped summary, got: %s", out)
	}
}

func TestScanAll_ModulePathFoldedIntoNameAndSummary(t *testing.T) {
	statePath := writeState(t, `
		{"mode": "managed", "type": "fake_widget", "name": "web", "instances": [{"attributes": {"id": "root"}}]},
		{"mode": "managed", "type": "fake_widget", "name": "web", "module": "module.network", "instances": [{"attributes": {"id": "nested"}}]}
	`)
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	withSettings(t, ledgerDir, "payments")
	out, err := runUbx(t, env, "scan", "--all", "--tfstate", statePath,
		"--ledger", ledgerDir)
	if err != nil {
		t.Fatalf("ubx scan --all: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, ".fake_widget.web\n") && !strings.Contains(out, ".fake_widget.web ") {
		t.Fatalf("expected the root resource's plain address, got: %s", out)
	}
	if !strings.Contains(out, ".fake_widget.network.web") {
		t.Fatalf("expected the module resource's disambiguated address, got: %s", out)
	}
	if !strings.Contains(out, "(from module network)") {
		t.Fatalf("expected the module hint, got: %s", out)
	}
	if !strings.Contains(out, "2 adopted, 0 skipped") {
		t.Fatalf("expected both resources adopted without collision, got: %s", out)
	}
}

func TestScanAll_DuplicateAddressSkipped(t *testing.T) {
	// Two separate resource blocks that, after module/index folding,
	// resolve to the exact same ubx address -- something a hand-edited or
	// otherwise malformed state file could produce, never a real
	// terraform-generated one.
	statePath := writeState(t, `
		{"mode": "managed", "type": "fake_widget", "name": "web", "instances": [{"attributes": {"id": "first"}}]},
		{"mode": "managed", "type": "fake_widget", "name": "web", "instances": [{"attributes": {"id": "second"}}]}
	`)
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}

	withSettings(t, ledgerDir, "payments")
	out, err := runUbx(t, env, "scan", "--all", "--tfstate", statePath,
		"--ledger", ledgerDir)
	requireExitCode(t, err, 1, out)
	if !strings.Contains(out, "duplicate address") {
		t.Fatalf("expected the second entry skipped as a duplicate address, got: %s", out)
	}
	if !strings.Contains(out, "1 adopted, 1 skipped") {
		t.Fatalf("expected exactly one adopted and one skipped, got: %s", out)
	}
}

func TestScanAll_RequiresTFStateFlag(t *testing.T) {
	_, err := runUbx(t, nil, "scan", "--all", "--ledger", stackIn(t, "payments"))
	if err == nil {
		t.Fatal("expected an error when --all is given without --tfstate")
	}
	if !strings.Contains(err.Error(), "requires --tfstate") {
		t.Fatalf("expected a clear missing-tfstate error, got: %v", err)
	}
}

func TestScanAll_RejectsSingleResourceFlags(t *testing.T) {
	statePath := writeState(t, `{"mode": "managed", "type": "fake_widget", "name": "api", "instances": [{"attributes": {"id": "api"}}]}`)
	_, err := runUbx(t, nil, "scan", "--all", "--tfstate", statePath, "--type", "fake_widget", "--ledger", stackIn(t, "payments"))
	if err == nil {
		t.Fatal("expected an error when --all is combined with --type")
	}
	if !strings.Contains(err.Error(), "aren't relevant to bulk onboarding") {
		t.Fatalf("expected a clear incompatible-flags error, got: %v", err)
	}
}

func TestScanAll_RejectsNonAdoptPropose(t *testing.T) {
	statePath := writeState(t, `{"mode": "managed", "type": "fake_widget", "name": "api", "instances": [{"attributes": {"id": "api"}}]}`)
	_, err := runUbx(t, nil, "scan", "--all", "--tfstate", statePath, "--propose", "revert", "--ledger", stackIn(t, "payments"))
	if err == nil {
		t.Fatal("expected an error when --all is combined with --propose revert")
	}
	if !strings.Contains(err.Error(), `--propose must be "adopt"`) {
		t.Fatalf("expected a clear propose-must-be-adopt error, got: %v", err)
	}
}

// TestScan_StackKnown_NeitherTypeNorNameGiven_WalksFleet_EmptyLedger:
// omitting --type/--name is no error
// -- it's the fleet-scoped walk's own trigger (cli/scanfleet_test.go
// has its own dedicated tests for a populated fleet; this just proves an
// empty one reports cleanly rather than erroring).
func TestScan_StackKnown_NeitherTypeNorNameGiven_WalksFleet_EmptyLedger(t *testing.T) {
	out, err := runUbx(t, nil, "scan", "--ledger", stackIn(t, "payments"))
	if err != nil {
		t.Fatalf("expected a fleet-scoped walk (even of an empty ledger), not an error: %v\noutput: %s", err, out)
	}
	if !strings.Contains(out, "0 resource(s) tracked for stack payments") {
		t.Fatalf("expected an empty-fleet report, got: %s", out)
	}
}

// TestScan_OnlyTypeGiven_StillErrors proves giving exactly one of
// --type/--name (as opposed to neither, the fleet-walk trigger, or both,
// the single-resource path) stays a hard, unambiguous error.
func TestScan_OnlyTypeGiven_StillErrors(t *testing.T) {
	_, err := runUbx(t, nil, "scan", "--type", "fake_widget", "--ledger", stackIn(t, "payments"))
	if err == nil {
		t.Fatal("expected an error when --type is given without --name")
	}
	if !strings.Contains(err.Error(), "pass both --type and --name") {
		t.Fatalf("expected the both-or-neither error, got: %v", err)
	}
}
