package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// testdata/ledger_removed_commands was written by the last ubx that had
// `ubx restore`, `ubx alias` and `ubx terminate` (UBI-319), with the fake
// provider. First a and b are created, then a is changed and c is created. An
// alias names the first of those, and `ubx restore` with that alias made the
// third. The fourth is a destroy of b, by `ubx terminate`. All are applied.

const (
	removedCreate    = "93b521328a62e0fe7f1616d495cdf659874c0292368d6f7b233da6e6cc791a21"
	removedModify    = "11418af78ac97650a5c947cceff477e537e177220b67d3accbc3c77a11db0097"
	removedRestore   = "8e6f3a234e067b272b07bf8e818418d6b8f7839eba5c67ecec07d3b05a585707"
	removedTerminate = "9398ebb87a644a7aa50065836649d3e6b276c2c7f9b323f5746384fed545a245"
)

// removedCommandsStack is a served copy of that ledger.
func removedCommandsStack(t *testing.T) *changeHarness {
	t.Helper()
	h := vaultStack(t)
	for path, content := range snapshot(t, filepath.Join("testdata", "ledger_removed_commands")) {
		to := filepath.Join(h.root, path)
		if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
			t.Fatal(err)
		}
		writeFile(t, to, content)
	}
	withConfigSearchDir(t, h.root)
	return newChangeHarnessFor(t, h.root, vaultAddr)
}

// TestRemovedCommands_LedgersStillRead: what `ubx restore` and `ubx terminate`
// left in a ledger reads as before, over MCP and in the CLI, and verifies.
func TestRemovedCommands_LedgersStillRead(t *testing.T) {
	h := removedCommandsStack(t)
	before := snapshot(t, h.root)

	type entry struct {
		id, summary, restored string
		counts                [3]int64
	}
	var got []entry
	for _, e := range h.history(t, obj{}).Entries {
		if e.Outcome != outcomeApplied {
			t.Errorf("%s: %+v", e.ID, e)
		}
		got = append(got, entry{e.ID, e.Summary, e.Restored, [3]int64{e.Creates, e.Changes, e.Terminates}})
	}
	want := []entry{
		{removedTerminate, "terminate payments.fake_vault.b", "", [3]int64{0, 0, 1}},
		{removedRestore, "restore payments to ledger head 93b521328a62…", removedCreate, [3]int64{0, 1, 1}},
		{removedModify, "change a, add c", "", [3]int64{1, 1, 0}},
		{removedCreate, "add a and b", "", [3]int64{2, 0, 0}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("history:\n%+v, want\n%+v", got, want)
	}

	why := func(subject string) (rec whyServedRecord, changes map[string]string) {
		t.Helper()
		rec = h.why(t, obj{"subject": subject}).Records[0]
		changes = map[string]string{}
		for _, c := range rec.Changes {
			changes[c.Address] = c.Op + " " + c.Outcome
		}
		return rec, changes
	}
	rec, changes := why(removedRestore)
	if len(rec.Sources) != 1 || rec.Sources[0].Kind != "restore" || rec.Sources[0].Ref != removedCreate ||
		!reflect.DeepEqual(changes, map[string]string{"payments.fake_vault.a": "modify applied", "payments.fake_vault.c": "destroy applied"}) {
		t.Errorf("why of the restore: %+v %v", rec.Sources, changes)
	}
	for _, subject := range []string{removedTerminate, removedTerminate[:12], vaultAddr} {
		rec, changes = why(subject)
		if rec.Proposal != removedTerminate || !reflect.DeepEqual(changes, map[string]string{vaultAddr: "destroy applied"}) {
			t.Errorf("why of the destroy by %s: %s %v", subject, rec.Proposal, changes)
		}
	}
	if rec, _ = why("payments.fake_vault.a"); rec.Proposal != removedRestore {
		t.Errorf("why of a: %s", rec.Proposal)
	}

	var verified verifyJSON
	if err := json.Unmarshal([]byte(ubx(t, "verify", "--json", "--ledger-dir", h.root)), &verified); err != nil {
		t.Fatal(err)
	}
	saysAll(t, "ubx verify", ubx(t, "verify", "--ledger-dir", h.root), []string{"4 proposal(s) checked", "chain: intact"})
	if len(verified.Acceptance.Checks) != 4 {
		t.Errorf("ubx verify --json: %+v", verified)
	}
	saysAll(t, "ubx history", ubx(t, "history", "--ledger-dir", h.root), []string{"4 proposals", "restore payments to ledger head", "terminate payments.fake_vault.b"})
	saysAll(t, "ubx why of the restore", ubx(t, "why", removedRestore[:12], "--ledger-dir", h.root), []string{"source: restored ledger head 93b521328a62", "~ payments.fake_vault.a", "- payments.fake_vault.c destroy"})
	saysAll(t, "ubx why of b", ubx(t, "why", vaultAddr, "--ledger-dir", h.root), []string{"2 proposal(s)", "terminate payments.fake_vault.b", "(destroyed)"})

	if diff := changed(before, snapshot(t, h.root)); len(diff) > 0 {
		t.Errorf("reading it changed %q", diff)
	}
}

// TestRemovedCommands_AliasesAreLeftAlone: an .ubx/aliases.json is not read,
// so a name in it means nothing and one that is no JSON is no problem, and it
// stays where it is.
func TestRemovedCommands_AliasesAreLeftAlone(t *testing.T) {
	h := removedCommandsStack(t)
	path := filepath.Join(h.root, ".ubx", "aliases.json")
	held, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(held), `"before-c"`) {
		t.Fatalf("the ledger has no alias: %v\n%s", err, held)
	}
	for _, content := range []string{string(held), "not JSON"} {
		writeFile(t, path, content)
		out, err := runUbx(t, nil, "why", "before-c", "--stack", "payments", "--ledger-dir", h.root)
		requireExitCode(t, err, 2, out)
		if want := "\"before-c\" is not a proposal hash or a prefix of one, or a resource address (<stack>.<type>.<name>) -- `ubx history` lists real candidates"; err.Error() != want {
			t.Errorf("ubx why: %v", err)
		}
		saysAll(t, "plan", h.restoreError(t, "before-c"), []string{"stack payments has no proposal before-c"})
		// The rest works, a restore to what the alias meant and a change too.
		ubx(t, "why", removedCreate[:12], "--ledger-dir", h.root)
		ubx(t, "verify", "--ledger-dir", h.root)
		if p := h.planRestore(t, removedCreate); radius(p) != [3]int64{1, 0, 0} {
			t.Errorf("%s", p.Render)
		}
		if now, err := os.ReadFile(path); err != nil || string(now) != content {
			t.Errorf("the file has changed: %v\n%s", err, now)
		}
	}
}
