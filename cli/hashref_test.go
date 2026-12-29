package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ubiquex/ubiquex/core"
)

// The commands that rejected a short hash, all resolving it now.
//
// Every receipt prints a 12-character
// truncated hash, and six commands then refused it. Three said so (`why`
// and two that are gone since); three reported "proposal not found in
// ledger" (`promote`, `revert-plan`, `writeback`), which is worse
// because the proposal does exist. `ship` alone accepted a prefix, so
// this was an inconsistency inside the tool rather than a rule.
//
// The founder found three by accident. The other three came from
// actually enumerating every command whose Use line takes a hash.
func TestShortHash_EverySurfaceResolvesAPrefix(t *testing.T) {
	ledgerDir := t.TempDir()
	env := []string{"FAKEPROVIDER_MODE=ok-v6"}
	adoptViaCLI(t, ledgerDir, "payments", "fake_widget", "w1", `{"name":"w1"}`, env)

	full := headOf(t, ledgerDir)
	short := full[:12]

	for _, verb := range []string{"revert-plan", "writeback"} {
		t.Run(verb, func(t *testing.T) {
			_, err := runUbx(t, env, verb, short, "--ledger", ledgerDir)
			// The command may still refuse for its own reasons (a
			// revert-plan wants a drift_revert), but it must never claim
			// the proposal does not exist, and must never call a real
			// hash invalid.
			if err != nil {
				msg := err.Error()
				for _, bad := range []string{"not found in ledger", "is not a proposal hash"} {
					if strings.Contains(msg, bad) {
						t.Fatalf("%s rejected a real short hash: %v", verb, err)
					}
				}
			}
		})
	}
}

// Ambiguity refuses and names the candidates, rather than taking the
// first match. The fixture is two real proposals whose ids happen to
// share four hex characters, found by searching summaries once; see
// writeTwoProposalsSharingAPrefix.
func TestShortHash_AmbiguousPrefixNamesCandidates(t *testing.T) {
	dir := t.TempDir()
	writeTwoProposalsSharingAPrefix(t, dir)

	_, err := resolveProposalPrefix(core.Open(dir), "521c")
	if err == nil {
		t.Fatal("expected an ambiguous prefix to refuse")
	}
	if !errors.Is(err, ErrRefAmbiguous) {
		t.Fatalf("expected ErrRefAmbiguous, got: %v", err)
	}
	if !strings.Contains(err.Error(), "matches 2 proposals") {
		t.Errorf("expected the count named, got: %v", err)
	}
	// Both candidates must appear, or the reader cannot act on it.
	for _, want := range []string{"521cb", "521c3"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("expected candidate %s named, got: %v", want, err)
		}
	}
}

// A prefix long enough to be unique resolves, in the same ledger where a
// shorter one is ambiguous.
func TestShortHash_LongerPrefixDisambiguates(t *testing.T) {
	dir := t.TempDir()
	writeTwoProposalsSharingAPrefix(t, dir)

	got, err := resolveProposalPrefix(core.Open(dir), "521cb")
	if err != nil {
		t.Fatalf("a unique prefix should resolve: %v", err)
	}
	if !strings.HasPrefix(got, "521cb") {
		t.Errorf("resolved to %s, which does not carry the prefix", got)
	}
}

// Below the floor is its own error, with its own advice. Reporting
// "no such proposal" for a two-character prefix would send the reader
// looking for a missing proposal when the fix is to type more.
func TestShortHash_BelowFloorSaysSoRatherThanNotFound(t *testing.T) {
	dir := t.TempDir()
	writeTwoProposalsSharingAPrefix(t, dir)

	_, err := resolveProposalPrefix(core.Open(dir), "ab")
	if !errors.Is(err, ErrRefTooShort) {
		t.Fatalf("expected ErrRefTooShort, got: %v", err)
	}
	if errors.Is(err, ErrRefNotFound) {
		t.Error("a short prefix must not be reported as a missing proposal")
	}
	if !strings.Contains(err.Error(), "give at least 4") {
		t.Errorf("expected the floor named, got: %v", err)
	}
}

// Anything with a character in it that is not hex is no reference.
func TestIsHexRef(t *testing.T) {
	for _, ok := range []string{"abcd", "0123456789abcdef", "ABCD"} {
		if !isHexRef(ok) {
			t.Errorf("%q should read as a hex reference", ok)
		}
	}
	for _, no := range []string{"", "v1", "prod-head", "abcz", "abc.def"} {
		if isHexRef(no) {
			t.Errorf("%q should not read as a hex reference", no)
		}
	}
}

func writeTwoProposalsSharingAPrefix(t *testing.T, dir string) {
	t.Helper()
	// Two proposals whose ids share "521c" and diverge at the fifth
	// character, after the settings that begin the ledger. The ids are real, or
	// Ledger.Read refuses them (ADR 0009 part 1). The second summary, "second
	// 138620", is the first in a search over "second N" whose id shares four
	// characters with the first proposal's.
	const (
		s = "c38200bc922f0cf85869d047d8223fb396b1069dd35aa47ca259cafb31aa6fe8"
		a = "521cb97eb4d3e90347e890bcadb0d24cbdb9d72b495ca1c04af97d1c36a7b803"
		b = "521c37a5a65884fbbd71bbbf576d72d4886a49aeca669321b4e23699e3938813"

		// All three have the same approval, and the hash of it.
		approval     = `"acceptance":{"method":"local","approvers":["someone"],"accepted_at":"2026-08-01T00:00:00Z"}`
		approvalHash = "fe5bc258339e726ffdf60bd1ad24268f8f2c1d01e2c64149848ec1ceb6a61155"
	)
	entries := map[string]string{
		s: `{"schema_version":1,"id":"` + s + `","stack":"payments","kind":"settings","parent":"","intent":{"summary":"what payments is"},"settings":{"after":{}},"status":"accepted",` + approval + `}`,
		a: `{"schema_version":1,"id":"` + a + `","stack":"payments","kind":"adoption","parent":"` + s + `","parent_acceptance":"` + approvalHash + `","intent":{"summary":"first"},"status":"accepted",` + approval + `}`,
		b: `{"schema_version":1,"id":"` + b + `","stack":"payments","kind":"adoption","parent":"` + a + `","parent_acceptance":"` + approvalHash + `","intent":{"summary":"second 138620"},"status":"accepted",` + approval + `}`,
	}
	props := filepath.Join(dir, "ledger", "proposals")
	if err := os.MkdirAll(props, 0o755); err != nil {
		t.Fatal(err)
	}
	for id, entry := range entries {
		var p core.Proposal
		if err := json.Unmarshal([]byte(entry), &p); err != nil {
			t.Fatal(err)
		}
		if got, err := core.Hash(&p); err != nil || got != id {
			t.Fatalf("fixture %s hashes to %s (%v): the fixture no longer matches its id", id, got, err)
		}
		writeFile(t, filepath.Join(props, id+".prop.json"), entry)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".ubx"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, ".ubx", "ledger.lock"), b)
}

func headOf(t *testing.T, ledgerDir string) string {
	t.Helper()
	var out historyJSON
	readLedger(t, ledgerDir, "history", nil, &out)
	return out.Entries[0].ID
}
